package tui

import (
	"context"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"os/exec"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/charmbracelet/bubbles/spinner"
	"github.com/charmbracelet/bubbles/textinput"
	"github.com/charmbracelet/bubbles/viewport"
	tea "github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/lipgloss"
	"github.com/charmbracelet/x/ansi"
	"github.com/lexxzar/compose-deploy/internal/compose"
	"github.com/lexxzar/compose-deploy/internal/config"
	"github.com/lexxzar/compose-deploy/internal/runner"
)

// statsRefreshInterval is how often the container screen re-fetches status and
// stats while the user is viewing it. 5s balances responsiveness against the
// cost of one refresh — the host-wide `docker stats --no-stream` call dominates
// it, measured in docs/architecture/tui-multi-project.md — plus the
// per-project `docker compose ps` call.
const statsRefreshInterval = 5 * time.Second

// updatesCacheTTL controls how long a CheckUpdates result is kept fresh in
// the in-memory TUI cache before a screen-entry triggers another fetch. The
// `U` key force-refreshes regardless. 10 minutes balances "freshness while
// the user is actively working" against "don't hammer the registry while the
// user re-enters the container screen repeatedly during a deploy session".
const updatesCacheTTL = 10 * time.Minute

// updatesErrorTTL is the short cache window for FAILED CheckUpdates fetches.
// A failure cache entry suppresses retries for this window so a persistent
// fault (SSH dead, registry down, auth issue) cannot drive a 5-second
// refetch loop via the statusMsg self-heal — every 5s tick would otherwise
// see an empty cache, queue a refresh, fail, repeat (10-min lingering user
// generates ~120 doomed CheckUpdates attempts × all services).
//
// The shorter TTL (vs updatesCacheTTL) preserves the "transient errors clear
// quickly" property: after a 30s blip the next screen activity refetches,
// instead of waiting the full 10-min success TTL. Bumped via context-change
// session resets and U keypress just like success entries.
const updatesErrorTTL = 30 * time.Second

// updatesScanTimeout bounds ONE CheckUpdates verdict scan, for the reason
// updateDetailsTimeout and groupedStatsTimeout carry their own bounds: m.ctx
// lives for the whole program and no dockerRunner adds a deadline of its own,
// so one hung registry call pins m.updateInFlight until the user navigates to
// a site that resets it — and U, the one key that would force a rescan, is
// swallowed by that very guard.
//
// An expiry does NOT degrade on its own, which is why refreshUpdatesFor
// synthesises an error out of it: scanImageUpdates has no ctx.Err() check
// (unlike scanUpdateDetails), and a killed child's stderr matches neither
// looksLikeNetworkErr nor looksLikeLocalDaemonErr, so CheckUpdates would
// return a PARTIAL map with a NIL error — a success entry cached for the full
// updatesCacheTTL with verdicts silently missing and no warning. The
// synthesised error takes the 30-second updatesErrorTTL instead.
//
// The scan is serial and memoised per distinct image, at one local inspect
// plus one or two registry round-trips each; 20+ services over SSH measures at
// 10s+, so 90s clears roughly 60 distinct images. It sits above
// groupedStatsTimeout (30s, one call — a host-wide `docker stats` that runs
// over SSH whenever the host view is remote) and below updateDetailsTimeout
// (3m, a strictly more expensive phase), and the user is blocked for the whole
// window because updateInFlight refuses every other scan.
const updatesScanTimeout = 90 * time.Second

// updateDetailsTimeout bounds ONE inspect-detail batch.
//
// m.detailsInFlight is a GLOBAL one-batch guard whose only clear is the
// updateDetailsMsg arrival, so the arrival has to be guaranteed. m.ctx lives
// for the whole program and neither dockerRunner adds a deadline of its own,
// so without this bound a single stalled registry call would close the detail
// phase for the rest of the session — U cannot force it and no departure site
// resets it, leaving restarting cdeploy as the only escape.
//
// An expiry DEGRADES rather than errors: scanUpdateDetails checks ctx.Err() at
// the top of each image and returns the partial map, so the rows resolved
// before the deadline still land. The value therefore trades two failure modes
// against each other — too short records a partial set on an entry that then
// keeps it for the whole 10-minute success TTL (the merge normalises a partial
// map to "reported", so refillUpdateDetailsCmd will not retry it), too long
// re-opens the stall. 3 minutes clears a dozen updated images at four
// round-trips each over a slow SSH hop while keeping the worst-case stall well
// under updatesCacheTTL.
const updateDetailsTimeout = 3 * time.Minute

// groupedStatsTimeout bounds ONE chained grouped stats fetch, for the reason
// updateDetailsTimeout and pollWaitStatus carry their own bounds: the arrival
// that chains this fetch RE-ARMS refreshInFlight, so its statsMsg is the only
// thing that can clear the guard again, and m.ctx has no deadline and no
// dockerRunner adds one. Unbounded, a wedged SSH ControlMaster that returns
// `docker ps` and then hangs on `docker stats` latches the guard, and every
// later refreshTickMsg becomes a pure reschedule — frozen rows, no error line,
// healed only by a context change.
//
// An expiry DEGRADES to an ordinary statsErr: rows keep painting, the soft
// warning names the failure, the guard clears, the 5s loop lives. The value
// therefore sits well above the measured cost of the call (one cycle of blank
// CPU/Mem cells is what a false expiry costs) and well under a session.
const groupedStatsTimeout = 30 * time.Second

// ConfigProvider provides access to docker-compose configuration files.
// Defined in the tui package (not runner) because it returns *exec.Cmd and
// is TUI-only. Both Compose and RemoteCompose implement it.
type ConfigProvider interface {
	ConfigFile(ctx context.Context) ([]byte, error)
	ConfigResolved(ctx context.Context) ([]byte, error)
	EditCommand(ctx context.Context) (*exec.Cmd, error)
	ValidateConfig(ctx context.Context) error
}

// ExecProvider provides interactive exec into a container.
// Defined in the tui package (like ConfigProvider) because it returns *exec.Cmd
// and is TUI/CLI-only — not a pipeline operation. Both Compose and RemoteCompose implement it.
type ExecProvider interface {
	ExecCommand(ctx context.Context, service string, command []string) (*exec.Cmd, error)
}

// Inspector returns the raw `docker inspect` JSON for one service's container.
// Declared in the tui package beside ConfigProvider/ExecProvider and
// type-asserted on the concrete composer — a composer that does not implement
// it (a test mock) makes the `i` key a silent no-op. All three composers
// satisfy it, including the read-only *compose.HostContainers: inspect is
// read-only by nature, so unlike every other recent container key it is NOT
// gated on m.readOnly().
type Inspector interface {
	Inspect(ctx context.Context, service string) ([]byte, error)
}

// ImageInspector returns the local build time of one image reference — the
// `built` row of the inspect screen's IMAGE section. Declared here beside
// Inspector and type-asserted the same way, so runner.Composer and its five
// mocks stay untouched; a composer that does not implement it draws no `built`
// row. All three composers satisfy it, over one purely LOCAL
// `docker image inspect`.
type ImageInspector interface {
	ImageCreated(ctx context.Context, image string) (time.Time, error)
}

// UpdateDetailer resolves the extra IMAGE-section rows the inspect screen draws
// once the "⇧" verdict is true: which image is waiting and when each side was
// built. Declared here beside Inspector and type-asserted on the concrete
// composer, so runner.Composer and its five mocks stay untouched and the CLI
// keeps `list --updates` at its current cost — it has no detail view to render.
//
// All three composers satisfy it (pinned in app_test.go). A composer that does
// not simply produces verdicts with no detail rows, which is the same thing a
// detail-fetch failure produces: the glyph is the load-bearing signal and these
// rows are a bonus.
//
// Callers pass ONLY the services whose verdict is true. The compose layer reads
// an empty slice as "all services", and each image costs three registry
// round-trips, so the filter is a rate-limit guard rather than an optimisation.
type UpdateDetailer interface {
	UpdateDetails(ctx context.Context, services []string) (map[string]compose.UpdateDetail, error)
}

// Snapshotter records the currently-running image digests before a deploy so
// that `cdeploy rollback` can later restore them. Defined in the tui package
// (like ConfigProvider/ExecProvider) and type-asserted on the concrete composer
// — a composer that does not implement it (e.g. a test mock) simply skips
// snapshotting, so it is a best-effort capability rather than part of the
// runner.Composer contract. Both *compose.Compose and *compose.RemoteCompose
// satisfy it; the method set mirrors the cmd package's `snapshotter` seam.
type Snapshotter interface {
	SnapshotServices(ctx context.Context, services []string) (compose.SnapshotResult, error)
	WriteSnapshot(ctx context.Context, fresh *compose.Snapshot) error
}

// RollbackPreparer exposes the concrete-composer capability the `R` key needs:
// reading the host-side deploy snapshot and preparing a digest-pinned rollback
// (pull missing blobs, generate the override, set ExtraComposeFiles). Type-
// asserted on m.composer like Snapshotter / ConfigProvider / ExecProvider — a
// composer that does not implement it (e.g. a test mock) makes the `R` key a
// no-op, so it is a best-effort capability rather than part of the
// runner.Composer contract. Both *compose.Compose and *compose.RemoteCompose
// satisfy it; the method set mirrors the cmd package's rollbackPreparer seam.
type RollbackPreparer interface {
	ReadSnapshot(ctx context.Context) (*compose.Snapshot, error)
	PrepareRollback(ctx context.Context, entries map[string]compose.SnapshotEntry, services []string, w io.Writer) (func(), error)
}

// HostGrouper is the grouped host-view seam: ONE host-wide `docker ps` plus ONE
// host-wide `docker stats`, folded into project → service maps, so the grouped
// container screen costs a constant number of round-trips instead of one per
// project.
//
// TWO methods over ONE listing: the status half hands back an opaque
// compose.HostEntries that the stats half consumes, so the pair still lists the
// containers once while the rows paint as soon as `docker ps` returns. The
// stats half owns its error, so it degrades to a soft warning beside live rows
// while a status failure leaves no screen at all. See groupedStatsCmd.
//
// Declared here and type-asserted on the concrete composer, exactly like
// Inspector and UpdateDetailer, so runner.Composer and its five mocks stay
// untouched. Only *compose.HostContainers implements it, and the TUI reaches
// it through composerFactory(compose.Project{Unmanaged: true}) — the same
// synthetic project the unmanaged row already used — so no existing
// signature (ProjectLoader, ConnectCallback, ComposerFactory) changes.
//
// A factory that cannot produce one (a test mock) simply yields no grouped
// data: the screen renders the projects the loader found with no status.
type HostGrouper interface {
	GroupHostStatus(ctx context.Context) (compose.GroupedHostSnapshot, error)
	GroupHostStats(ctx context.Context, entries compose.HostEntries) (map[string]map[string]runner.ServiceStats, error)
}

// ReadOnlyComposer marks a composer whose write methods refuse. The method is
// NAMED and returns a bool rather than being a marker: a method-less interface
// is interface{}, which every composer satisfies, so m.readOnly() would be true
// everywhere. Only *compose.HostContainers implements it; the TUI uses it to
// gate the write keys (d/r/s/R/c/space/a), the selection widgets, the footer
// and the `?` overlay.
type ReadOnlyComposer interface {
	ReadOnlyComposer() bool
}

// ComposerFactory creates a runner.Composer for the given project. It takes the
// whole Project rather than a directory string because the synthetic unmanaged
// row carries Unmanaged: true and an empty ConfigDir, and the factory must
// branch on that to build a read-only *compose.HostContainers instead.
type ComposerFactory func(proj compose.Project) runner.Composer

// ProjectLoader loads the list of projects (local or remote).
type ProjectLoader func(ctx context.Context) ([]compose.Project, error)

// ConnectCallback is called when a remote server is selected. It returns
// the SSH connect command (for tea.ExecProcess), a ComposerFactory that takes
// the selected compose.Project, a ProjectLoader, and a disconnect function.
type ConnectCallback func(server config.Server) (connectCmd *exec.Cmd, factory ComposerFactory, loader ProjectLoader, disconnect func() error)

const warnNoSelection = "No service is selected"

// warnRollbackCrossProject refuses a rollback capture that spans projects.
// d/r/s accept one (the progress screen runs a pipeline per project), but a
// rollback restores one project's recorded digests from that project's own
// snapshot file, and there is no host-wide snapshot to restore from.
const warnRollbackCrossProject = "Rollback covers one project at a time"

// warnNoComposeDir refuses every operation on a group that carries no compose
// directory. buildSvcGroups synthesises such a group when `docker compose ls`
// and `docker ps` disagree — a project the host has containers for but the
// project list did not report. There is no directory behind it, so
// compose.New("") would leave cmd.Dir unset and the pipeline would run against
// whatever project cdeploy's OWN working directory resolves to: a silent
// wrong-target deploy on a destructive key. The next reload usually resolves
// the disagreement, so the refusal names retrying rather than a dead end.
const warnNoComposeDir = "No compose directory for this project yet — try again after the next refresh"

// warnAllSelectableFolded answers `a` when every selectable service sits inside
// a folded group. The grouped view lands folded, so scoping select-all to the
// unfolded groups makes the key inert there; going silent would only move the
// original invisible-selection surprise one keystroke along, so the refusal
// names the way out. It stays quiet when nothing is selectable at all — a
// loading or empty host has no fold to blame.
//
// SELECTABLE, not visible: an unfolded `(unmanaged)` bucket can be drawing rows
// while every compose group is closed, and those rows carry no checkbox.
const warnAllSelectableFolded = "No selectable service is visible — unfold a group to select one"

// warnUpdateScanBusy answers a scan refused because one is still out. The
// in-flight guard refuses it so a slow CheckUpdates cannot stack on itself, and
// going silent there made the key look broken: an update scan shows no
// "checking…" state — the glyph column simply blanks until the result lands —
// so nothing on screen separated a refused press from one that fired.
//
// TWO raisers: `U`, and groupUnfoldUpdatesCmd's guard 6 on a deliberate unfold.
// The text names `U` as the retry because it is the only one both raisers
// share. Waiting is not a way out of the second: the group is open by the time
// the refusal lands, so a second → reports no unfold and never rescans —
// walking → down a list of projects would otherwise scan the first and refuse
// the rest with advice that does nothing.
//
// The unfold's guard 6 is the ONLY silent-refusal exception in that helper:
// guards 3 and 4 refuse a scan the user could never have had (the unmanaged
// bucket's cost is unbounded; a group with no compose directory has nothing to
// scan through), so there is nothing to report. Guard 6 refuses one that WOULD
// otherwise have happened, so the user loses something and has to be told.
const warnUpdateScanBusy = "An update check is already running — press U when it finishes"

// serverEntryKind distinguishes selectable items from visual group headers.
type serverEntryKind int

const (
	entryLocal       serverEntryKind = iota // "Local (this machine)"
	entryGroupHeader                        // non-selectable group label
	entryServer                             // remote server
)

// serverEntry is one row in the server picker (selectable or header).
type serverEntry struct {
	kind      serverEntryKind
	serverIdx int    // index into Model.servers; valid only for entryServer
	group     string // group label; valid only for entryGroupHeader
}

// buildServerEntries creates the display list: Local first, then servers
// grouped by Server.Group (preserving YAML order of first appearance).
// Ungrouped servers (empty Group) appear right after Local with no header.
func buildServerEntries(servers []config.Server) []serverEntry {
	entries := []serverEntry{{kind: entryLocal}}

	type group struct {
		name    string
		indices []int
	}
	var groups []group
	seen := map[string]int{}

	for i, s := range servers {
		if idx, ok := seen[s.Group]; ok {
			groups[idx].indices = append(groups[idx].indices, i)
		} else {
			seen[s.Group] = len(groups)
			groups = append(groups, group{name: s.Group, indices: []int{i}})
		}
	}

	// Ungrouped servers (empty group) first, right after Local
	for _, g := range groups {
		if g.name == "" {
			for _, idx := range g.indices {
				entries = append(entries, serverEntry{kind: entryServer, serverIdx: idx})
			}
		}
	}
	// Then named groups with headers
	for _, g := range groups {
		if g.name != "" {
			entries = append(entries, serverEntry{kind: entryGroupHeader, group: g.name})
			for _, idx := range g.indices {
				entries = append(entries, serverEntry{kind: entryServer, serverIdx: idx})
			}
		}
	}

	return entries
}

// nextSelectable returns the index of the next selectable entry after current.
func nextSelectable(entries []serverEntry, current int) int {
	for i := current + 1; i < len(entries); i++ {
		if entries[i].kind != entryGroupHeader {
			return i
		}
	}
	return current
}

// prevSelectable returns the index of the previous selectable entry before current.
func prevSelectable(entries []serverEntry, current int) int {
	for i := current - 1; i >= 0; i-- {
		if entries[i].kind != entryGroupHeader {
			return i
		}
	}
	return current
}

// screen represents the current TUI screen.
type screen int

const (
	screenSelectServer screen = iota
	// There is no project-select screen: the grouped host view replaced it as
	// the "which project?" screen, and drilling in or out is a state change on
	// the container screen rather than a separate screen.
	screenSelectContainers
	screenProgress
	screenLogs
	screenConfig
	screenSettingsList
	screenSettingsForm
	screenInspect
)

// Model is the Bubble Tea model for the cdeploy TUI.
type Model struct {
	screen screen

	// Config persistence
	configPath string         // path to servers.yml for Save()
	config     *config.Config // live config for settings editor

	// Screen: server select
	servers           []config.Server
	serverEntries     []serverEntry
	serverCursor      int
	serverErr         error
	serverName        string // selected server name, for breadcrumbs
	serverHost        string // selected server host, for status bar
	serverColor       string // selected server color, for status bar
	connectCb         ConnectCallback
	disconnectFunc    func() error
	projectLoader     ProjectLoader
	preselectedServer int  // index into servers for --server flag
	hasPreselection   bool // true when --server was specified

	// Local state (preserved across server selection changes)
	localComposer      runner.Composer
	localFactory       ComposerFactory
	localProjectLoader ProjectLoader

	// Project identity of the DRILLED container screen. Empty in grouped mode,
	// where no single project owns the screen.
	projName        string // selected project name, for breadcrumbs
	composerFactory ComposerFactory

	// drilledFromHost marks a single-project container screen that has the
	// grouped host view above it — reached by drilling into a group header, or
	// by the local fast track from the server picker. It is the drilled
	// screen's canGoBack rule: esc drills back out to the host view.
	//
	// It is false on a drilled screen with no grouped view under it: a
	// loneDrilled visit, or a standalone `cdeploy` launched in a directory that
	// holds a compose file, with no servers configured. That second screen is a
	// root — q quits and esc does nothing — and no predicate derivable from the
	// composer, the factory or the group list can tell it apart from a
	// drill-in, so the entry sites record it instead.
	drilledFromHost  bool
	loneDrilled      bool
	loneHostServices []string

	// Grouped row state. svcGroups is the source of truth and svcEntries is
	// derived from it by rebuildSvcEntries — never write svcEntries by hand.
	// svcEntries is the ROW model: svcCursor, svcOffset, searchMatches and the
	// renderer all index into it, so the cursor can land on a group header and
	// a fold changes every row index. Nothing may be keyed on a row index
	// across a rebuild — that is why selection keys on svcKey.
	svcGroups  []svcGroup
	svcEntries []svcEntry

	// grouped marks the host-wide mode of the container screen: every compose
	// project on the host plus the unmanaged bucket, each a foldable group.
	// It is an explicit field rather than a len(svcGroups) > 1 inference — a
	// host can legitimately run exactly one project, and the drilled screen is
	// always one group, so the two shapes are indistinguishable by count.
	//
	// In grouped mode m.composer stays nil: no single composer serves the whole
	// host, so the action keys bind one at press time from the cursor's group.
	// Every predicate that used to read "the composer" therefore has to consult
	// this flag too — canGoBack, the refresh dispatch, the tick gate and
	// autoUpdatesAllowed all branch on it.
	grouped bool

	// groupFoldPending arms the one-shot "land folded" fold. There are exactly
	// TWO arming sites and neither implies the other: enterGroupedContainers
	// (connect success, entryLocal with no local composer, drill-out) and
	// NewModel's own grouped branch, which is a plain field assignment rather
	// than a transition — a bare `cdeploy` in a directory with no compose file
	// and no servers.yml never runs the helper at all.
	//
	// The FIRST grouped payload that installs ROWS consumes it and clears it
	// again. The one-shot is the whole point: that same branch is the 5-second
	// reload, which must preserve the folds the user opened, so a flat "fold
	// on a grouped payload" would re-fold the screen every tick. A drill-out
	// arms it here too, but carries groupFoldRestore, which
	// applyPendingGroupFold applies INSTEAD of the blanket fold.
	//
	// Disarming rides with the rows the flag names: clearContainerScreen
	// clears it, and drillIntoGroup — the one departure site that does not
	// call that helper — clears it by hand.
	groupFoldPending bool

	// groupCursorPending names the row the next grouped payload must aim the
	// cursor at. It is armed at ONE site — the esc that drills OUT of a
	// project, carrying that project's header — so the host view comes back on
	// the project the user just visited instead of on row 0.
	//
	// It is a one-shot for the same reason groupFoldPending is: the branch that
	// spends it is also the 5-second reload, so a persistent target would
	// re-aim the cursor every tick and fight every arrow key the user presses.
	// Disarming rides with the rows it names — clearContainerScreen drops it,
	// drillIntoGroup clears it by hand — so the drill-out site arms AFTER
	// enterGroupedContainers returns.
	groupCursorPending svcRowID

	// loneLandingSkip arms the fast-track drill-out to skip a one-group landing.
	loneLandingSkip bool
	loneAutoDrill   bool

	// groupFoldRestore carries the host view's fold layout across a drill-in /
	// drill-out round trip, so a project the user left open comes back open.
	// drillIntoGroup is its ONE writer, because setSingleGroup replaces the
	// host groups that hold the flags: by the time the drill-out esc runs there
	// is nothing left to read them from.
	//
	// It is keyed by the sanitized project NAME, like buildSvcGroups' own
	// carry-forward, and a project the map does not name lands FOLDED — it
	// appeared while the user was inside a project, and the host view is
	// compact by default.
	//
	// applyPendingGroupFold spends it together with groupFoldPending, and it
	// rides clearContainerScreen like the other one-shots — it names ONE
	// host's projects, and applying host A's folds to host B's projects of the
	// same name is the hazard of the whole mechanism. The drill-out esc is the
	// one site that needs it ACROSS the landing, so it carries it over
	// enterGroupedContainers by hand, the same shape groupCursorPending uses.
	groupFoldRestore map[string]bool

	// groupSelectionRestore is groupFoldRestore's twin for the selection: the
	// host view's ticked services come back after a drill-out, so looking
	// inside a project is not a destructive act on a plan the user built row by
	// row across the host.
	//
	// It carries only OUTWARDS. drillIntoGroup captures it and then still
	// clears m.selected, because the drilled screen addresses one project and
	// inherits nothing — the same asymmetry the fold snapshot has.
	//
	// nil means "no snapshot", and a selection holding no KEYS captures as
	// nil, so a round trip that ticked nothing restores nothing. An untick
	// leaves a false entry rather than dropping the key, so tick-then-untick
	// captures a non-nil all-false map instead — harmless, because the reads
	// that decide what an operation acts on (selectedContainers,
	// selectedCount, groupSelected, allVisibleSelected) are truthiness-based.
	// applyPendingGroupSelection spends it, under the same zero-group rule as
	// the fold.
	//
	// It rides clearContainerScreen for the same reason the fold snapshot does
	// — the keys name ONE host's projects — so the drill-out esc carries it
	// across enterGroupedContainers BY HAND. Deleting that hand-carry silently
	// restores the old behaviour.
	groupSelectionRestore map[string]bool

	// svcStatus and stats are keyed by the QUALIFIED key svcKey produces, not
	// by the bare service name a Composer returns: two projects on one host
	// routinely both own a "db", and a bare key would let one overwrite the
	// other. The servicesMsg/statusMsg/statsMsg handlers qualify the incoming
	// map at arrival; nothing qualified travels back out to runner or compose.
	svcStatus       map[string]runner.ServiceStatus // svcKey → status
	stats           map[string]runner.ServiceStats  // svcKey → resource usage; populated asynchronously by refreshStats
	statsErr        error                           // last error from ContainerStats; rendered in the same slot as svcErr (svcErr wins)
	statsSession    uint64                          // bumped before every refreshStats() and on context change so older in-flight responses are filtered out
	statusSession   uint64                          // mirror of statsSession for refreshStatus(); without it, periodic-tick statusMsg from project A could overwrite the svcStatus map after the user has navigated to project B
	statsRequested  bool                            // true once refreshStats has been requested for the current container-screen entry; reserves CPU/Mem column widths so captions don't pop in when data arrives
	refreshInFlight bool                            // true while a periodic-tick refreshStats fetch is pending; prevents the next tick from stacking another fetch on top of a slow docker stats / SSH call
	tickCmdOverride func() tea.Cmd                  // test seam: when non-nil, replaces tea.Tick in refreshTick() with a non-blocking Cmd; production code never sets this

	// Update-available indicator state. CheckUpdates is run on entry to
	// screenSelectContainers (when the cache is stale) and explicitly via `U`.
	// Cache is in-memory and process-local — not persisted across cdeploy
	// runs. updateCache key is projectDir + "|" + serverName (empty serverName
	// = local). projDir is empty for the local-fast-track entry, giving that
	// context a single cache slot of "".
	updateCache     map[string]updateEntry
	updatesSession  uint64            // mirror of statsSession — bumped at the 7 context-change sites so a stale CheckUpdates response can't hydrate UpdateAvailable into a different project's svcStatus map
	updateInFlight  bool              // mirror of refreshInFlight for refreshUpdates — prevents a slow CheckUpdates from stacking on the next screen entry / `U` press
	detailsInFlight bool              // updateInFlight's twin for the detail phase; a GLOBAL one-batch bound — no context-change site resets it, and its only clear is the unconditional one on every updateDetailsMsg arrival
	inspectMemo     inspectDetailMemo // one slot: the last detail the inspect screen fetched, keyed to the cache entry it annotates so it expires with it — survives every departure, which is what stops `i` refetching
	updatesErr      string            // last error from CheckUpdates; rendered as soft warning below statsErr (priority: svcErr > statsErr > updatesErr)
	projDir         string            // active project's config dir; used for the updateCache key
	selected        map[string]bool   // svcKey → selected; index keys would not survive a fold rebuild, which renumbers every row
	svcCursor       int
	svcOffset       int // index of first visible service in scroll window
	svcErr          error

	// Confirmation state (within container screen)
	confirming  bool
	pendingOp   runner.Operation
	pendingExec bool
	warning     string
	// svcReloadPending records a DRILLED loadServices payload that the armed
	// prompt refused, so the prompt's two on-screen exits can fire it again.
	// Grouped mode needs no such flag — its 5-second tick refetches on its own.
	svcReloadPending bool

	// Quit confirmation state (for remote connections)
	quitting bool

	// Key-reference overlay (`?`). A flag, not a screen: no back-navigation,
	// no session counter, no departure checklist. View() renders viewHelp()
	// for m.screen while it is set.
	helpOpen bool

	// Screen 2: progress
	steps        []stepState
	logContent   string
	logViewport  viewport.Model
	spinner      spinner.Model
	done         bool
	failed       bool
	eventCh      <-chan runner.StepEvent
	cancel       context.CancelFunc
	opContainers []string // the CURRENT batch's resolved target services; seeds the wait target set

	// Screen 2: progress — batch sequence. One operation can span several
	// compose projects, and runner.Run closes the events channel it is given,
	// so the batches cannot share one: each runs its own pipeline, in screen
	// order, and the next starts only when the previous one reports done.
	//
	// batchStepCount is the per-batch step count, which turns batchIdx into the
	// step range that owns an incoming StepEvent. It is MANDATORY: enterProgress
	// is the only producer of a progress screen and always sets it to
	// len(runner.Steps(op)), which is never zero. A hand-built Model that fills
	// `steps` without it resolves no event at all — currentStepRange returns the
	// empty range [0, 0) — so a fixture must go through enterProgress or set the
	// count itself.
	//
	// batchSession invalidates a pipelineDoneMsg whose sequence is over: esc
	// cancels the running batch, and the message it already queued must not
	// advance the sequence it was cancelled out of. Bumped on esc-cancel and on
	// every departure from screenProgress — never in enterProgress, so a
	// zero-valued pipelineDoneMsg still resolves against a fresh sequence.
	batches        []opBatch
	batchIdx       int
	batchStepCount int
	batchSession   uint64

	// Screen 2: progress — health-wait sub-state. After a Deploy/Restart/Rollback
	// pipeline completes (m.done), the progress screen enters a waiting sub-state
	// that polls ContainerStatus and drives runner.EvaluateWait until every
	// targeted service resolves (or the timeout elapses). StopOnly never waits.
	// All fields are reset via clearWaitState() at every departure site and on
	// esc-skip (which also bumps waitSession to invalidate in-flight polls/ticks).
	waiting          bool             // actively polling for health (esc = skip)
	waitState        runner.WaitState // per-service verdict accumulator; non-empty Services ⇒ verdicts are rendered
	waitSession      uint64           // gates waitTickMsg/waitStatusMsg against a stale poll after esc-skip / departure
	waitDeadline     time.Time        // wall-clock deadline; drives the countdown and the elapsed input to EvaluateWait
	waitTickOverride func() tea.Cmd   // test seam: replaces tea.Tick in waitTick(); production never sets this

	// Rollback (`R` key) support. rollbackSnapshot holds the host-side snapshot
	// fetched by `R` so the confirm prompt can show its age and PrepareRollback
	// can pin the digests. rollbackTargets is the selected service set CAPTURED
	// at `R`-press time — the async snapshot fetch means the live multi-select
	// may change or clear before rollbackSnapshotMsg lands, so the captured set
	// (never the live selection) drives validation, the confirm prompt, prep, and
	// the pipeline; an empty target set must NEVER reach the runner (empty == all
	// services). rollbackFetchSession gates the async rollbackSnapshotMsg (bumped
	// on `R` press and at the same context-change sites as the other sessions),
	// which also protects the captured rollbackTargets from a stale fetch.
	// rollbackProj is the PROJECT that capture belongs to, captured at the same
	// keystroke. Grouped mode holds no project identity of its own, so
	// m.currentProject() there is the zero Project — the batch would carry no
	// name for the progress breadcrumb and the post-success update-cache
	// invalidation would delete the wrong key, leaving the rolled-back
	// project's glyphs stale for the whole TTL.
	// rollbackCleanup is PrepareRollback's cleanup (override-file removal +
	// ExtraComposeFiles reset), invoked when LEAVING screenProgress — NEVER
	// goroutine-deferred (see the rollback cleanup timing race rule). rollbackErr
	// surfaces a prep failure on the progress screen. rollbackSnapshot,
	// rollbackTargets and rollbackProj are cleared together at every documented
	// departure site.
	rollbackSnapshot     *compose.Snapshot
	rollbackTargets      []string
	rollbackProj         compose.Project
	rollbackFetchSession uint64
	rollbackCleanup      func()
	rollbackErr          string

	// Screen: logs
	logsService  string             // service being viewed
	logsViewport viewport.Model     // dedicated viewport for log screen
	logsCancel   context.CancelFunc // cancels the log goroutine; derived from m.ctx
	logsDone     bool               // true when streaming finished
	logsErr      error              // error from Logs() call
	logsPipeR    io.Reader          // pipe reader for log streaming
	logsSession  uint64             // monotonic counter to discard stale messages from prior sessions
	logsWrap     bool               // soft-wrap long lines at viewport width
	logsPretty   bool               // pretty-print JSON log bodies

	// Screen: logs — raw-line buffer (source of truth for the viewport derivation)
	logsRawLines  []string // complete logical lines, unfiltered
	logsPartial   string   // trailing incomplete line (no newline yet)
	logsScanned   int      // raw-line scan cursor: count of logsRawLines already folded into logsFormatted (a resume point, NOT a survivor count)
	logsFormatted string   // cached formatted output for the scanned raw lines
	logsErrLine   string   // filter-exempt terminal error text; always rendered regardless of an active filter

	// Screen: logs — filter (live grep; see clearLogFilter/logFilterPred/recomputeLogFilter)
	logFiltering            bool            // filter bar open, capturing text
	logFilterInput          textinput.Model // (re)constructed lazily in the "f" open handler
	logFilterQuery          string          // last-good committed query; != "" ⇒ filter active
	logFilterIsRegex        bool            // live/desired mode; ctrl+r toggles (regex vs. substring)
	logFilterCommittedRegex bool            // whether the last-good committed query is a regex; source of truth for regex-ness in logFilterPred (NOT the live logFilterIsRegex)
	logFilterShown          int             // running count of survivor lines folded into logsFormatted; maintained incrementally by applyLogFormat/fullReformat. Read by logFilterCounts as the committed-filter survivor count (O(1) per frame, display-meaningful only when logFilterQuery != ""), AND by applyLogFormat as the seed-vs-append gate (== 0 means logsFormatted holds no survivor yet — a delta, even an empty blank-line delta, seeds it; else it joins with "\n"). logsFormatted == "" is ambiguous (empty when only blank survivors folded), so this count is the authoritative "have we folded any line" signal.

	// Screen: logs — search-within-highlight (see clearLogSearch/logSearchPred/recomputeLogSearch)
	logSearching            bool            // search bar open, capturing text
	logSearchInput          textinput.Model // (re)constructed lazily in the "/" open handler
	logSearchQuery          string          // live/committed query; != "" ⇒ highlights + n/N active
	logSearchIsRegex        bool            // live/desired mode; ctrl+r toggles (regex vs. substring)
	logSearchCommittedRegex bool            // whether the committed query is a regex; source of truth for regex-ness in logSearchPred (NOT the live logSearchIsRegex)
	logSearchMatches        []int           // PHYSICAL line indices of matches, ascending (recomputed at SetContent time)
	logSearchCur            int             // index into logSearchMatches (the current match)

	// Screen: config
	configContent  []byte         // raw compose file content
	configResolved []byte         // resolved/interpolated config (cached)
	configViewport viewport.Model // viewport for config content
	configShowRes  bool           // true = showing resolved, false = showing raw
	configErr      error          // error from config operations
	configValid    *bool          // nil = not checked, true = valid, false = invalid
	configValidMsg string         // validation error message
	configSession  uint64         // monotonic counter for stale message rejection

	// Screen: inspect
	inspectService      string         // service whose container is being inspected
	inspectRaw          []byte         // raw `docker inspect` JSON, verbatim (raw mode)
	inspectSummary      string         // rendered curated summary (cached; rebuilt on resize)
	inspectShowRaw      bool           // false = summary (default), true = raw JSON
	inspectViewport     viewport.Model // viewport for whichever mode is active
	inspectErr          error          // fetch or parse failure
	inspectImageCreated time.Time      // build date fetchInspect probed; re-merged on every re-parse
	inspectSession      uint64         // monotonic counter for stale message rejection

	// Screen: settings list
	settingsCursor int  // cursor in settings list
	settingsDelete bool // inline delete confirmation active

	// Screen: settings form
	settingsEditing int // -1 = add new, >=0 = edit index into config.Servers
	settingsField   int // focused field: 0-3 = text inputs, 4 = color picker
	settingsInputs  [4]textinput.Model
	settingsColor   string // currently selected color value
	settingsErr     string // validation / save error message

	// Screen: container search (search & jump — see clearSearch/computeMatches)
	searching     bool            // search bar open, capturing text
	searchInput   textinput.Model // (re)constructed in the "/" open handler
	searchQuery   string          // current query; != "" ⇒ highlights + n/N live
	searchMatches []int           // svcEntries indices of the rows that match (cached); headers never match
	searchReturn  int             // svcCursor to restore on esc-while-typing
	// searchReturnID is searchReturn's identity twin. Typing into the search
	// input UNFOLDS a group holding a match, and the grouped 5-second reload
	// rebuilds the rows underneath — either renumbers svcEntries, so the raw
	// index alone restored the cursor to a different row.
	searchReturnID svcRowID

	// Shared
	ctx       context.Context
	ctxCancel context.CancelFunc
	composer  runner.Composer
	logWriter io.Writer
	width     int
	height    int
}

// statusSkipped marks a step that will never run because an earlier batch of
// the same sequence failed or was cancelled. It is a TUI-only status: the
// runner never emits it, because a runner.Run that stops emits StatusFailed and
// then closes its channel.
const statusSkipped = "skipped"

// stepState is one row of the progress screen. name is the RUNNER step name a
// StepEvent matches on; label is the drawn text, which carries the "web: "
// project prefix in a multi-batch sequence. enterProgress is the only producer
// and always sets both.
type stepState struct {
	name   string
	label  string
	status string // "", "running", "done", "failed", "skipped"
}

// Messages

// stepEventMsg carries one runner.StepEvent plus the identity of the batch that
// produced it, captured in waitForEvent at the moment the read was scheduled —
// the same pair pipelineDoneMsg and batchDoneMsg carry, and for the same
// reason. The channel read blocks, so an event can arrive long after the user
// left: an esc-cancel marks the screen terminal immediately, and the second esc
// navigates away while the cancelled step's StatusFailed is still in flight.
// Ungated, that straggler latched m.failed on whatever screen it landed on and
// poisoned the NEXT operation started from there — pipelineDoneMsg returns
// early on m.failed, so the health gate never opened and no batch past the
// first ever ran.
type stepEventMsg struct {
	event    runner.StepEvent
	batchIdx int
	session  uint64
}

// servicesMsg carries a container-screen load in either of the two shapes the
// screen has. The DRILLED shape (services + status) comes from loadServices and
// carries the bare names one composer knows. The GROUPED shape (projects +
// hostStatus) comes from loadGroups and carries every project on the host.
//
// Both shapes stay in BARE-name form on the wire: qualified keys live only
// inside the Model, so the handler converts at arrival — flattenQualified for
// the grouped shape, qualifyMap for the drilled one.
//
// groupedPayload discriminates rather than a nil check on either field: a host
// with no projects and no containers is a legitimate grouped result whose two
// payload fields are both empty, and it must clear the screen rather than be
// mistaken for a drilled load.
type servicesMsg struct {
	services []string
	status   map[string]runner.ServiceStatus

	// The GROUPED shape carries the LISTING its status half was folded from,
	// plus the seam that produced it — never the stats, which groupedStatsCmd
	// chains off this message. Both are captured at DISPATCH, the same rule
	// updatesMsg.forKey follows: re-resolving the seam at arrival made the
	// chain depend on two independent resolutions agreeing, and the one that
	// disagreed handed GroupHostStats a zero handle. An unstamped handle is
	// what every failure path and every no-grouper path carries, and it is the
	// gate the chain reads.
	groupedPayload bool
	projects       []compose.Project
	hostStatus     map[string]map[string]runner.ServiceStatus
	hostEntries    compose.HostEntries
	hostGrouper    HostGrouper

	err     error
	session uint64 // reuses m.statusSession: loadServices fetches both list + initial status, so it lives in the same context lifecycle as refreshStatus
}
type statusMsg struct {
	status  map[string]runner.ServiceStatus
	err     error
	session uint64
}

// statsMsg mirrors servicesMsg's two shapes: drilled stats keyed by bare
// service name, or the grouped host-wide map keyed project → service. The
// handler qualifies whichever arrived.
type statsMsg struct {
	stats map[string]runner.ServiceStats

	groupedPayload bool
	hostStats      map[string]map[string]runner.ServiceStats

	err     error
	session uint64
}

// updateEntry holds one cached CheckUpdates result. results is a partial map
// (services with verdicts only) — absent services are tri-state "unknown".
//
// Errors ARE cached, but with a much shorter TTL (updatesErrorTTL ~30s vs.
// updatesCacheTTL 10m). The error entry has results=nil and err=true. This
// gives us two properties at once:
//
//  1. No 5-second tight retry loop on persistent failure. Without the cached
//     failure, every 5s statusMsg tick would self-heal: empty cache →
//     queue refresh → fail → empty cache → repeat. On a slow remote SSH hop
//     or a Docker Hub outage that's ~120 failed CheckUpdates attempts in 10
//     minutes (multiplied by services per project), hammering the registry.
//
//  2. Transient errors clear quickly. After ~30s the cache entry ages out
//     and the next screen activity (or self-heal) refetches — much sooner
//     than the 10-minute success TTL.
//
// A new error entry also overwrites any prior successful entry for the same
// key (don't trust stale success once the latest refresh disagreed). The
// hydration paths (servicesMsg / statusMsg cache-replay) check err and skip
// hydration for failure entries, so cached failures never paint glyphs.
type updateEntry struct {
	fetchedAt time.Time
	results   map[string]bool
	// details carries the inspect screen's extra IMAGE rows for the services
	// whose verdict came back true. It rides this entry rather than a cache of
	// its own so it inherits the key, the TTL and the post-Deploy invalidation
	// the "⇧" glyph already owns — the requirement is that the two use the same
	// rules and timings, and sharing one entry satisfies it by construction
	// rather than through a parallel mechanism that could drift.
	//
	// nil versus empty is LOAD-BEARING. nil means no detail batch has ever
	// REPORTED for this entry, and it is the sole trigger refillUpdateDetailsCmd
	// keys off, so the merge normalises a nil map to an empty one: a batch that
	// came back with nothing (a 429, a transport abort before the first row) is
	// recorded as reported and is NOT retried for the rest of the TTL. An entry
	// can also stay nil forever without being a fault — no verdict was true, or
	// the composer does not implement UpdateDetailer — because both make
	// updateDetailsCmd return nil, so the refill is a no-op rather than a loop.
	details map[string]compose.UpdateDetail
	err     bool
	// errMsg is the original error text from CheckUpdates. It's only set when
	// err == true. Stored alongside the failure flag so cache-hit paths
	// (maybeRefreshUpdatesCmd, servicesMsg/statusMsg cache replays) can
	// restore m.updatesErr on re-entry within updatesErrorTTL — otherwise a
	// user who navigates away from the container screen and back (which
	// clears updatesErr) would see blank glyphs with no warning, even though
	// the system knows the data is stale-bad.
	errMsg string
}

// inspectDetailMemo is the one-slot memo behind fetchInspectDetail: it expires
// with the cache entry it annotates, so no departure site resets it.
type inspectDetailMemo struct {
	key     string               // inspectUpdateKey() the fetch was dispatched under
	service string               // the ONE service it resolved
	entry   time.Time            // fetchedAt of the cache entry it annotates
	detail  compose.UpdateDetail // the rows that fetch resolved
}

// answers reports whether the memo already holds the result of this exact
// fetch. The zero memo answers nothing: every cache key carries the NUL
// separator, so an empty key matches none of them.
func (m inspectDetailMemo) answers(key, service string, entry time.Time) bool {
	return m.key == key && m.service == service && m.entry.Equal(entry)
}

// updatesMsg carries the result of a refreshUpdates fetch. session is
// captured at fetch time and compared against m.updatesSession in the
// handler to drop stale responses from a previous project/server context.
//
// forKey is the updateCache key the scan was dispatched under, captured at
// DISPATCH time and travelling WITH the message — the handler must never
// re-derive it. In grouped mode U scans the CURSOR row's group, and the cursor
// is free to move (or fold a group) while the scan runs, so a handler-time
// re-derive would file one project's verdicts under another project's key: the
// wrong glyphs would paint and the scanned project would look unchecked. The
// same capture also keeps the drilled path honest, where the key is stable and
// the session gate already covers the context change.
type updatesMsg struct {
	results map[string]bool
	err     error
	session uint64
	forKey  string
}

// updateDetailsMsg carries the inspect screen's extra IMAGE rows, fetched by a
// follow-up Cmd the updatesMsg handler enqueues once the verdicts are already
// stored. It is deliberately a second message rather than a field on
// updatesMsg: the verdicts drive the "⇧" glyph and must not wait on three
// registry round-trips per updated image.
//
// It carries no error of its own — a detail-fetch failure is discarded at the
// fetch site, so a registry 429 during this phase cannot blank the glyph
// column or shorten the entry to the error TTL.
//
// forKey and forEntry are the batch's identity, and both are captured at
// DISPATCH time and travel WITH the message. forKey is the updatesCacheKey()
// the batch was fetched under and forEntry the fetchedAt of the entry it
// annotates; together they name exactly one verdict set. It carries NO session:
// the counter is bumped by ordinary navigation that does NOT change the context
// (esc back from logs or progress, execDone), and because those sites find the
// just-written entry fresh they enqueue no replacement, so a session gate here
// dropped the only message that could fill the entry, for its whole 10-minute
// TTL. Re-deriving the key in the handler instead had the same shape of bug one
// step further out: a scan runs for tens of seconds, so an ordinary navigation
// away and back left the merge looking up a key the batch was never fetched
// for.
type updateDetailsMsg struct {
	details  map[string]compose.UpdateDetail
	forKey   string
	forEntry time.Time
}

// refreshTickMsg fires every statsRefreshInterval to drive periodic
// status+stats refresh on screenSelectContainers. It's a singleton tick: the
// handler always reschedules itself, so exactly one tick is in flight at any
// time regardless of how many transitions into the screen happen.
type refreshTickMsg struct{}

// pipelineDoneMsg reports that one batch's events channel closed. It carries
// its own identity because a sequence runs several pipelines: batchIdx names
// the batch that finished and session the sequence it belonged to, so a message
// from a cancelled or already-superseded batch can never advance the one
// running now. Both are captured in waitForEvent, at the moment the read is
// scheduled.
type pipelineDoneMsg struct {
	batchIdx int
	session  uint64
}

// batchDoneMsg reports that one batch is finished for good — pipeline AND
// health wait. It is what releases the next batch, so it carries the same
// identity pair pipelineDoneMsg does: a message from a cancelled or superseded
// sequence can never start a successor. The split matters because a batch's
// pipeline closing its channel no longer means the batch is over: the health
// gate of batch i runs before batch i+1 starts, so a project that came up
// unhealthy stops the sequence instead of dragging the next one down with it.
type batchDoneMsg struct {
	batchIdx int
	session  uint64
}

// waitTargetsMsg carries the resolved service set for a whole-project batch —
// one whose target slice is empty, which the runner reads as ALL services.
// The wait reducer needs those names spelled out, and only ListServices can
// name them (the host-wide `docker ps` behind the grouped view cannot see a
// service that was never created). session mirrors waitTickMsg.
type waitTargetsMsg struct {
	targets []string
	err     error
	session uint64
}

// waitTickMsg fires after runner.DefaultWaitPoll to schedule the next health
// poll. session is captured at scheduling time and compared against
// m.waitSession in the handler so a tick left over from a skipped/departed wait
// is dropped. Singleton reschedule discipline like refreshTickMsg, but the loop
// stops once the wait resolves (not an unconditional forever-loop).
type waitTickMsg struct{ session uint64 }

// waitStatusMsg carries one ContainerStatus poll result into the wait reducer.
// session mirrors waitTickMsg so a poll from a skipped/departed wait is dropped.
type waitStatusMsg struct {
	status  map[string]runner.ServiceStatus
	err     error
	session uint64
}

// rollbackSnapshotMsg carries the result of the async ReadSnapshot fired by the
// `R` key. session is captured at fetch time and compared against
// m.rollbackFetchSession so a fetch that outlived its container-screen visit
// (the user navigated away, or pressed `R` again) is dropped. live is the CURRENT
// compose service set (from ListServices), fetched alongside the snapshot so the
// handler can drop a selected target that has since been removed from the compose
// file — mirroring the CLI's filterLiveTargets so a stale snapshot entry can't
// resurrect a removed service as an image-only override. It is populated only when
// err == nil and the snapshot is non-empty.
type rollbackSnapshotMsg struct {
	snap    *compose.Snapshot
	live    []string
	err     error
	session uint64
}

// rollbackPreppedMsg carries the outcome of PrepareRollback (run before the
// Rollback pipeline). On success cleanup is the deferred override-file / -f
// reset — stored on the Model and invoked when LEAVING screenProgress, never
// goroutine-deferred (see the rollback cleanup timing race rule). On failure err
// is set and the op is marked failed before any pipeline step runs.
//
// batchIdx and session carry the SAME identity stepEventMsg and pipelineDoneMsg
// carry, captured in startBatch at the moment the prep was dispatched. The
// screen alone is not identity: a prep the user cancelled with esc keeps
// running until PrepareRollback notices the cancelled context, and by the time
// it answers the user can already be on screenProgress again with a different
// operation. Ungated, its err marked THAT operation failed, its success
// overwrote the cleanup the new one owns, and the waitForEvent it starts put a
// SECOND consumer on the live event channel — two readers splitting one
// pipeline's events, which loses steps and hangs the sequence.
type rollbackPreppedMsg struct {
	cleanup  func()
	err      error
	batchIdx int
	session  uint64
}

type logChunkMsg struct {
	data    []byte
	session uint64
}
type logDoneMsg struct {
	err     error
	session uint64
}
type execDoneMsg struct{ err error }
type connectResultMsg struct{ err error }
type preselectedConnectMsg struct{}
type disconnectDoneMsg struct{}
type configFileMsg struct {
	data    []byte
	err     error
	session uint64
}
type configResolvedMsg struct {
	data    []byte
	err     error
	session uint64
}
type configEditDoneMsg struct {
	err     error
	session uint64
}
type configValidateMsg struct {
	err     error
	session uint64
}
type inspectDataMsg struct {
	data         []byte
	imageCreated time.Time
	err          error
	session      uint64
}

// inspectDetailMsg carries the update rows the inspect screen fetched for the
// ONE service it is showing. forKey and forEntry are the memo's identity,
// captured at DISPATCH: an updatesMsg can replace the cache entry mid-visit
// under the SAME session, so a handler-time read would file one entry's rows
// under another's stamp.
type inspectDetailMsg struct {
	detail   compose.UpdateDetail
	forKey   string
	forEntry time.Time
	session  uint64
}

// NewModel creates a new TUI model.
//
// Decision table for starting screen:
//
//	servers!=nil                -> screenSelectServer (always show picker)
//	servers=nil + composer=nil  -> screenSelectContainers, GROUPED host view
//	servers=nil + composer!=nil -> screenSelectContainers, DRILLED single project
//
// Option configures optional Model behavior.
type Option func(*Model)

// WithPreselectedServer makes the TUI skip the server picker and auto-connect
// to the server at the given index. The index refers to the servers slice
// passed to NewModel.
func WithPreselectedServer(idx int) Option {
	return func(m *Model) {
		m.preselectedServer = idx
		m.hasPreselection = true
	}
}

// WithLocalProjectLoader sets the project loader used for local project discovery.
// This replaces the default compose.ListProjects fallback with a loader that
// respects standalone docker-compose detection.
func WithLocalProjectLoader(loader ProjectLoader) Option {
	return func(m *Model) {
		m.localProjectLoader = loader
		m.projectLoader = loader
	}
}

// WithConfigPath sets the file path used by the settings editor to save config changes.
func WithConfigPath(path string) Option {
	return func(m *Model) {
		m.configPath = path
	}
}

// WithConfig sets the live Config used by the settings editor for CRUD operations.
func WithConfig(cfg *config.Config) Option {
	return func(m *Model) {
		m.config = cfg
	}
}

func NewModel(composer runner.Composer, logWriter io.Writer, factory ComposerFactory, servers []config.Server, connectCb ConnectCallback, opts ...Option) Model {
	s := spinner.New()
	s.Spinner = spinner.Dot

	ctx, cancel := context.WithCancel(context.Background())

	m := Model{
		composerFactory: factory,
		localComposer:   composer,
		localFactory:    factory,
		servers:         servers,
		serverEntries:   buildServerEntries(servers),
		connectCb:       connectCb,
		selected:        make(map[string]bool),
		spinner:         s,
		ctx:             ctx,
		ctxCancel:       cancel,
		composer:        composer,
		logWriter:       logWriter,
	}

	for _, opt := range opts {
		opt(&m)
	}

	// Determine start screen after options are applied (config may be set).
	if len(servers) > 0 || m.config != nil {
		m.screen = screenSelectServer
	} else if composer == nil {
		// No cwd compose file and no servers: land on the grouped host view.
		// It is the "which project?" screen — every project on the host is a
		// foldable group, so picking one is a drill-in rather than a separate
		// screen.
		m.screen = screenSelectContainers
		m.grouped = true
		// The second arming site; NewModel is not a transition, so it cannot
		// go through enterGroupedContainers. See groupFoldPending.
		m.groupFoldPending = true
		m.loneAutoDrill = true
		m.statsRequested = true
		// Init() will fire loadGroups; its servicesMsg either clears the flag or
		// re-arms it for the stats half it chains.
		m.refreshInFlight = true
		// Grouped mode never scans automatically (autoUpdatesAllowed is false
		// there), so the flag must start clear or the first U would be refused
		// by a guard with no fetch behind it.
		m.updateInFlight = false
	} else {
		m.screen = screenSelectContainers
		m.statsRequested = true
		m.refreshInFlight = true // Init() will fire refreshStats; statsMsg arrival clears the flag
		// Init() fires refreshUpdates on the fast-path only when the composer
		// permits an automatic check; a read-only one waits for U. The flag
		// must track that decision — a true with no fetch behind it never
		// clears, and maybeRefreshUpdatesCmd would refuse every later fetch.
		m.updateInFlight = m.autoUpdatesAllowed()
	}

	return m
}

func (m Model) Init() tea.Cmd {
	// Always start the periodic refresh tick — the handler gates on screen,
	// so it's a no-op until the user reaches screenSelectContainers, but
	// starting from Init means we never have to remember to kick it off in
	// each individual screen transition.
	tick := m.refreshTick()

	if m.screen == screenSelectServer {
		if m.hasPreselection && m.preselectedServer >= 0 && m.preselectedServer < len(m.servers) {
			return tea.Batch(func() tea.Msg { return preselectedConnectMsg{} }, tick)
		}
		return tick // server list is static from config; only the tick is live
	}
	if m.grouped {
		return tea.Batch(m.loadGroups(), tick)
	}
	// Fast-path: standalone container screen on launch. updateInFlight was
	// set by NewModel for the standalone case (mirrors refreshInFlight), so
	// just fire the cmd directly. Cache is empty on first launch so no need
	// for the maybe-fetch helper here — but the opt-in gate still applies:
	// a read-only composer handed straight to NewModel must not fan out to
	// the registry before the user presses U. NewModel leaves updateInFlight
	// clear in that case, so the two stay in step.
	cmds := []tea.Cmd{m.loadServices(), m.statsRefreshCmd()}
	if m.autoUpdatesAllowed() {
		cmds = append(cmds, m.refreshUpdates())
	}
	return tea.Batch(append(cmds, tick)...)
}

func (m Model) Update(msg tea.Msg) (tea.Model, tea.Cmd) {
	switch msg := msg.(type) {
	case tea.WindowSizeMsg:
		m.width = msg.Width
		m.height = msg.Height
		if m.screen == screenProgress {
			m.logViewport.Width = msg.Width - 4
			h := msg.Height - len(m.steps) - 8
			if h < 3 {
				h = 3
			}
			m.logViewport.Height = h
		}
		if m.screen == screenConfig {
			m.configViewport.Width = msg.Width - 4
			h := msg.Height - 6
			if h < 3 {
				h = 3
			}
			m.configViewport.Height = h
		}
		if m.screen == screenInspect {
			m.inspectViewport.Width, m.inspectViewport.Height = inspectViewportSize(msg.Width, msg.Height)
			// The summary is wrapped to the viewport width, so it has to be
			// rebuilt from the raw bytes — which survive, keeping raw mode
			// byte-identical to `docker inspect` across a resize.
			m.rebuildInspectSummary()
			m.setInspectContent()
		}
		if m.screen == screenSelectContainers {
			m.fixSvcOffset()
			if m.searching {
				// Refresh the search input's horizontal-scroll viewport for the
				// new width — otherwise a narrower resize leaves a stale (right-
				// clipped) viewport until the next keystroke. searchInputWidth()
				// returns 0 when m.width<=0 (unbounded), so this is a safe no-op
				// on a zero-size resize.
				m.searchInput.Width = m.searchInputWidth()
			}
		}
		if m.screen == screenLogs {
			following := m.logsViewport.AtBottom()
			m.logsViewport.Width = msg.Width - 4
			// -7 (not -6): one row reserved for the log bar line. The config
			// branch above keeps -6 — do NOT unify these.
			h := msg.Height - 7
			if h < 3 {
				h = 3
			}
			m.logsViewport.Height = h
			m.fullReformat()
			if following {
				m.logsViewport.GotoBottom()
			}
			// Refresh an open input's horizontal-scroll window for the new width —
			// otherwise a narrower resize leaves a stale (right-clipped) viewport
			// until the next keystroke (mirrors the screenSelectContainers branch).
			if m.logFiltering {
				m.logFilterInput.Width = m.logFilterInputWidth()
			}
			if m.logSearching {
				m.logSearchInput.Width = m.logSearchInputWidth()
			}
		}
		return m, nil

	case tea.KeyMsg:
		return m.handleKey(msg)

	case servicesMsg:
		// Drop responses from a previous context (same race class as statusMsg/statsMsg):
		// loadServices runs ListServices + ContainerStatus, so a stale response can
		// overwrite both `svcGroups` and `svcStatus` for the new context. Sharing
		// statusSession is intentional — loadServices is the initial-fetch sibling
		// of refreshStatus and lives in the same lifecycle.
		if msg.groupedPayload && msg.session == m.statusSession {
			// Clear the fetch guard FIRST, unconditionally and BEFORE the
			// screen check, exactly as statsMsg does. See the chain site below
			// for the two-step rule this half of it belongs to.
			m.refreshInFlight = false
		}
		if m.screen != screenSelectContainers || msg.session != m.statusSession {
			return m, nil
		}
		hostServices := m.loneHostServices
		m.loneHostServices = nil
		// An armed confirmation prompt names a target set derived from these
		// very rows — the batch list for d/r/s, the cursor's service for x —
		// and the confirm resolves that set AGAIN when enter lands. In grouped
		// mode this message IS the 5-second refresh, so a reload arriving
		// mid-prompt could prune the selection (turning "web (nginx)" into the
		// whole project), clamp the cursor into another group, or introduce a
		// batch armOperation never validated. The tick already refuses to fetch
		// while m.confirming; this drops the fetch that was already in flight
		// when the prompt armed, which is the only way one can still land here.
		// Nothing is lost — the next tick after the prompt closes refetches —
		// and refreshInFlight was already cleared above.
		if m.confirming {
			// The DRILLED payload is dropped for the same reason — it can
			// prune the selection or clamp the cursor onto another row, so a
			// confirm landing after it would resolve a different target set
			// — but unlike the grouped one nothing re-dispatches
			// it: containerFetchBatch(false) resolves to refreshStatus, so the
			// drilled screen would keep the host-ps-derived subset (and swallow
			// a loadServices error) for the whole visit. Remember it and fire
			// it again when the prompt closes.
			if !msg.groupedPayload {
				m.svcReloadPending = true
			}
			return m, nil
		}
		skip := m.loneLandingSkip
		m.loneLandingSkip = false
		drill := m.loneAutoDrill
		m.loneAutoDrill = false
		if msg.err != nil {
			if !msg.groupedPayload && m.loneDrilled {
				proj := m.projName
				cmd := m.enterGroupedContainers()
				m.warning = fmt.Sprintf("could not open %s: %v", proj, msg.err)
				return m, cmd
			}
			m.svcErr = msg.err
			return m, nil
		}
		m.svcErr = nil
		if msg.groupedPayload {
			groups := buildSvcGroups(msg.projects, msg.hostStatus, m.svcGroups)
			if skip && len(groups) == 1 && !m.containerSubStateActive() && !m.helpOpen && m.searchQuery == "" {
				m.warning = ""
				// Hoisted: pointer receiver, same m as the return.
				cmd := m.backToServerScreen()
				return m, cmd
			}
			if drill && len(groups) == 1 && !groups[0].proj.Unmanaged && groups[0].proj.ConfigDir != "" &&
				!m.containerSubStateActive() && !m.helpOpen && m.searchQuery == "" {
				m.setGroups(groups)
				m.svcStatus = flattenQualified(msg.hostStatus)
				cmd := m.drillIntoGroup(0)
				if !m.grouped {
					m.drilledFromHost = false
					m.loneDrilled = true
					m.loneHostServices = slices.Clone(groups[0].services)
					m.groupFoldRestore = nil
					m.groupSelectionRestore = nil
					return m, cmd
				}
			}
			// The grouped payload is BOTH the initial load and the 5-second
			// refresh, so it must preserve what the user set: cursor,
			// selection, fold state and an active search all survive.
			// Resetting them here would fight the user every tick. The
			// landing sites clear that state once, on entry.
			// Capture the cursor's identity BEFORE the rebuild renumbers
			// every row; restoreCursorRow puts it back on the same row below.
			cursorID := m.cursorRowID()
			m.setGroups(groups)
			// Before anything below re-derives from the rows: a fold
			// renumbers every one of them.
			m.applyPendingGroupFold()
			// A drill-out overrides the captured cursor: the row it names is
			// the project the user just left, which the drilled screen's own
			// cursor cannot name. The window is setGroups → here →
			// restoreCursorRow: the take reads len(svcGroups), and
			// restoreCursorRow is the one consumer of cursorID. Where the fold
			// sits either side of this is free.
			if id, ok := m.takePendingGroupCursor(); ok {
				cursorID = id
			}
			m.svcStatus = flattenQualified(msg.hostStatus)
			// The fresh status map carries no verdicts, and this branch is the
			// 5-second refresh as well as the initial load — without the replay
			// every glyph a U scan painted would vanish on the next tick, and
			// nothing in grouped mode would fetch it back.
			m.hydrateGroupedUpdates()
			// This branch is the 5-second refresh AND the initial load, so it
			// is where the soft update warning is re-derived: U is the only
			// thing that can refresh a grouped scan, so no other path would
			// ever clear the text — or put it back after a landing site blanked
			// it. See syncGroupedUpdatesErr.
			m.syncGroupedUpdatesErr()
			// Above pruneSelection on purpose: the restored keys are then
			// reconciled against the rows this payload actually carries by the
			// same walk that reconciles the live selection.
			m.applyPendingGroupSelection()
			m.pruneSelection()
			m.restoreCursorRow(cursorID)
			// searchMatches indexes svcEntries, which the rebuild renumbered.
			m.searchMatches = computeMatches(m.svcEntries, m.searchQuery)
			m.fixSvcOffset()
			// Chain the stats half off the seam and the listing THIS payload
			// carried — never a second m.hostGrouper() resolution; see
			// groupedStatsCmd. Ownership of m.stats and m.statsErr transfers
			// here: neither is touched anywhere above, so the previous cycle's
			// cells (and its soft warning) stand until the chained statsMsg
			// lands. Do not re-add a clear — this branch is the 5-second reload
			// as well as the first load, so it would blank the CPU/Mem column
			// for the length of every stats call, every tick.
			//
			// This is also the ONE site that sets refreshInFlight outside a
			// fetch dispatch. It is safe because it is inseparable from the Cmd
			// whose statsMsg clears the flag again, and that Cmd is bounded by
			// groupedStatsTimeout so the message cannot fail to arrive. Every
			// other path out of this handler leaves the clear above standing
			// or dispatches a fetch of its own.
			if cmd := m.groupedStatsCmd(msg.hostGrouper, msg.hostEntries); cmd != nil {
				m.refreshInFlight = true
				return m, cmd
			}
			return m, nil
		}
		if orphans := missingServices(hostServices, msg.services); len(orphans) > 0 {
			cmd := m.enterGroupedContainers()
			m.warning = "not in the compose file: " + strings.Join(orphans, ", ")
			return m, cmd
		}
		cursorID := m.cursorRowID()
		m.setSingleGroup(sortServices(msg.services))
		// Qualify at arrival: the payload carries the bare names the composer
		// knows, and the group installed a line above is the owner that turns
		// them into the keys the rest of the Model reads.
		m.svcStatus = qualifyMap(m.ownerProjName(), msg.status)
		m.pruneSelection()
		m.restoreCursorRow(cursorID)
		m.searchMatches = computeMatches(m.svcEntries, m.searchQuery)
		// Re-apply any cached update verdicts so cached glyphs survive the
		// status-map overwrite. Race-safe regardless of whether the synthetic
		// cache-hit updatesMsg arrives before or after this message. On a
		// fresh CACHED FAILURE entry (within updatesErrorTTL) restore the
		// warning text from the cache too — otherwise periodic re-entries
		// or initial-load arrivals would silently drop the soft warning
		// while the same failure is still known-bad.
		if entry, fresh := m.updatesCacheLookup(); fresh {
			if entry.err {
				m.updatesErr = entry.errMsg
			} else if entry.results != nil {
				m.hydrateUpdates(entry.results)
			}
		}
		m.fixSvcOffset()
		return m, nil

	case statusMsg:
		// Drop responses from a previous context — without this guard, a
		// periodic-tick refreshStatus from project A could land after the user
		// has navigated to project B and silently overwrite the new svcStatus
		// map. Mirrors the statsSession filter on statsMsg.
		if m.screen != screenSelectContainers || msg.session != m.statusSession {
			return m, nil
		}
		// A failure replaces the WHOLE container view with the error screen,
		// which draws neither the confirm prompt nor the search bar. The key
		// swallow that makes every row action inert while svcErr is set sits
		// BELOW both sub-state intercepts in handleKey, so it can only stop a
		// prompt from being ARMED — an already-armed one would vanish behind the
		// error text while `enter` still ran the operation against a selection
		// the user can no longer see. That is the exact failure the swallow
		// exists to prevent, one path narrower. servicesMsg drops its whole
		// payload while confirming for the same reason; here only the ERROR is
		// dropped, because a successful status refresh just repaints the dots.
		// Nothing is lost — the next tick after the sub-state closes refetches.
		if msg.err != nil && m.containerSubStateActive() {
			return m, nil
		}
		if msg.err != nil {
			m.svcErr = msg.err
			return m, nil
		}
		m.svcErr = nil
		m.svcStatus = qualifyMap(m.ownerProjName(), msg.status)
		// Re-apply cached update verdicts (status fetch wipes UpdateAvailable
		// fields when overwriting the map). Same rationale as servicesMsg.
		// On a fresh CACHED FAILURE entry (within updatesErrorTTL) restore
		// the warning text so the periodic status tick doesn't silently
		// drop the soft warning while the same failure is still known-bad.
		entry, fresh := m.updatesCacheLookup()
		if fresh {
			if entry.err {
				m.updatesErr = entry.errMsg
			} else if entry.results != nil {
				m.hydrateUpdates(entry.results)
			}
		} else if !m.autoUpdatesAllowed() {
			// The failure entry the warning described has expired and no
			// automatic refetch will replace it here (U is the only trigger),
			// so the warning is no longer current — drop it instead of leaving
			// it on screen for the life of the read-only view. Cleared before
			// fixSvcOffset below, which re-clamps the row the warning freed.
			m.updatesErr = ""
		}
		m.fixSvcOffset()
		// Self-heal: if no fresh cache entry exists (TTL expired or never
		// fetched) and no refreshUpdates is in flight, queue a fresh fetch.
		// Without this, a user who lingers on the container screen past the
		// TTL window would see update glyphs vanish silently on the next
		// periodic statusMsg — the overwrite above wipes UpdateAvailable
		// and the cache lookup misses, so nothing replaces them. Mirror
		// maybeRefreshUpdatesCmd's in-flight guard discipline so we never
		// stack a second fetch, and its autoUpdatesAllowed gate — otherwise
		// the read-only screen would fire the unbounded host-wide registry
		// fan-out on every 5-second status tick instead of never.
		if !fresh && !m.updateInFlight && m.composer != nil && m.autoUpdatesAllowed() {
			m.updateInFlight = true
			return m, m.refreshUpdates()
		}
		return m, nil

	case statsMsg:
		// Stale-session responses are unconditionally dropped; they don't touch
		// in-flight state either (the bump at the context-change site already
		// reset refreshInFlight).
		if msg.session != m.statsSession {
			return m, nil
		}
		// Clear the in-flight guard FIRST, before the screen check. If the user
		// navigated to an off-screen view (config, logs, progress) while a
		// fetch was pending, the response would otherwise be discarded silently
		// and leave refreshInFlight stuck at true, permanently suppressing
		// further periodic refreshes when the user returns. Guard is per-session,
		// so clearing it on the current-session response is always correct.
		m.refreshInFlight = false
		if m.screen != screenSelectContainers {
			return m, nil
		}
		if msg.err != nil {
			// Clear m.stats alongside setting statsErr so the screen never shows
			// stale CPU/Mem cells next to a "Stats unavailable" warning — the
			// contradiction would confuse users into trusting the stale values.
			m.statsErr = msg.err
			m.stats = nil
			m.fixSvcOffset()
			return m, nil
		}
		m.statsErr = nil
		if msg.groupedPayload {
			m.stats = flattenQualified(msg.hostStats)
		} else {
			m.stats = qualifyMap(m.ownerProjName(), msg.stats)
		}
		m.fixSvcOffset()
		return m, nil

	case updatesMsg:
		// Clear the in-flight guard FIRST — before BOTH the session check
		// and the screen check. Two scenarios motivate clearing on stale
		// arrivals as well as current ones:
		//   (a) Off-screen current-session: the user opened logs/config/
		//       progress while the fetch was pending. The response arrives
		//       off-screen; without clearing first, the guard would stick
		//       on, silently blocking the next maybeRefreshUpdatesCmd /
		//       U keypress when the user returns to the container screen.
		//   (b) Stale session: the user pressed U (in-flight=true),
		//       navigated away, and the bump moved the session forward.
		//       The original fetch returns with the OLD session; without
		//       clearing first, the guard stays on forever — every
		//       subsequent U keypress is silently swallowed by its own
		//       in-flight guard, and maybeRefreshUpdatesCmd on cache hits
		//       skips the fetch too. Clearing on any arrival is safe
		//       because the cache write below is still gated on session
		//       match (so stale results don't pollute the cache), and the
		//       new-context handler that bumped the session also fires its
		//       own refreshUpdates (which sets the flag back to true if a
		//       new fetch is actually in flight). Worst case: a stale
		//       arrival clears the flag while a new fetch is also pending
		//       — then a U keypress could stack a second fetch, which is
		//       wasteful but harmless (session check still drops the
		//       stale one).
		m.updateInFlight = false
		if msg.session != m.updatesSession {
			return m, nil
		}
		// Cache BOTH successful results and failures, with different TTLs.
		// Success entries live for updatesCacheTTL (10m); failure entries
		// for updatesErrorTTL (~30s). A new entry always overwrites the
		// prior one for the same key — a fresh failure evicts a stale
		// success (don't trust outdated verdicts the latest refresh
		// disagreed with), and a fresh success replaces a cached failure.
		//
		// Caching failures (with a short TTL) prevents the 5-second tight
		// retry loop that would otherwise emerge from the statusMsg
		// self-heal: every 5s tick → empty cache → queue refresh → fail
		// → empty cache → repeat. With a short-TTL failure entry, the
		// self-heal sees a "fresh" hit and skips the refetch until the
		// 30s window expires, at which point a retry is appropriate.
		// The key travels WITH the message. Re-deriving it here would read
		// whatever context the Model is in NOW, which in grouped mode is
		// wherever the cursor has since moved — see updatesMsg.forKey.
		key := msg.forKey
		if m.updateCache == nil {
			m.updateCache = make(map[string]updateEntry)
		}
		var detailsCmd tea.Cmd
		if msg.err == nil {
			entry := updateEntry{fetchedAt: time.Now(), results: msg.results}
			m.updateCache[key] = entry
			// The inspect screen's detail rows are fetched as a SECOND Cmd,
			// not inside refreshUpdates' own goroutine. One Cmd returns one
			// message, so folding them together would hold the verdicts —
			// the load-bearing "⇧" signal — behind three registry
			// round-trips per updated image, with updateInFlight pinned true
			// (a dead U key) for that whole window. Enqueuing here keeps
			// every trigger, key and TTL rule identical and moves only the
			// message boundary. It sits AFTER the session check, so a scan
			// already superseded when its verdicts arrive spends no detail
			// calls at all; one superseded LATER cannot be stopped (m.ctx is
			// never cancelled per fetch), which is why updateDetailsCmd
			// carries an in-flight guard of its own. A refusal there is not a
			// loss: the entry written just above keeps details == nil, and
			// refillUpdateDetailsCmd re-dispatches it at the next arrival or
			// screen entry.
			detailsCmd = m.detailsCmdFor(entry, key)
		} else {
			m.updateCache[key] = updateEntry{
				fetchedAt: time.Now(),
				results:   nil,
				err:       true,
				errMsg:    msg.err.Error(),
			}
		}
		// Without this rebuild, pressing `i` while the first fetch is still in
		// flight (a cold cache is exactly when that happens) would leave the new
		// IMAGE rows absent until the user backs out and re-enters. Runs on the
		// failure path too: the entry that just landed carries no details, so a
		// summary drawn from a previous one must stop showing them.
		// rebuildInspectSummary early-returns when no raw bytes are in hand, so
		// this is a no-op before the inspect fetch lands.
		m.redrawInspectFromCache()
		// State mutations below happen regardless of which screen the user is
		// on: m.svcStatus is the source of truth that the next entry to
		// screenSelectContainers (re-)renders from, so leaving stale
		// UpdateAvailable glyphs in it during an off-screen window would let
		// them resurface when the user returns — e.g. from the config screen,
		// which is read-only and does NOT trigger refreshStatus, so nothing
		// downstream would clear them. Similarly updatesErr must be set
		// off-screen so the soft warning is in place the moment the user
		// returns. Only fixSvcOffset is screen-coupled (it touches scroll
		// offsets only meaningful while the container list is rendered).
		if msg.err != nil {
			m.updatesErr = msg.err.Error()
			// Clear UpdateAvailable for every service: when the latest
			// fetch failed we can't trust ANY of the previous verdicts
			// (the registry/SSH path is broken). Leaving stale glyphs
			// alongside the "updates unavailable" warning is confusing
			// — the soft warning says "data is bad" while the glyphs
			// say "here's the data." Discarding partial verdicts on
			// error matches the runner.Composer contract.
			//
			// In grouped mode that contract binds ONE project — the scan
			// covered one group — so the reapply puts the other groups'
			// cached verdicts straight back; the failed group's entry is an
			// error entry, so its rows are the ones that end up blank.
			m.reapplyUpdateVerdicts(nil)
			// Setting updatesErr adds a soft-warning footer line, which
			// shrinks svcVisibleCount() by one. If the cursor was sitting
			// at the previously-last-visible row, it now falls outside the
			// window. Call fixSvcOffset off-screen too — the helper only
			// touches svcOffset based on svcCursor/services/visibleCount,
			// none of which are screen-coupled — so the user returns to a
			// correctly-scrolled list instead of an off-screen cursor that
			// only snaps back on the next keypress. The config screen path
			// is the worst case (no refreshStatus on return).
			m.fixSvcOffset()
			return m, nil
		}
		// Grouped mode holds several projects at once and this scan covered
		// ONE of them, so the clear is re-derived from the cache rather than
		// unconditional: a success on `web` must not erase a still-unexpired
		// failure warning that belongs to `db`.
		m.updatesErr = ""
		if m.grouped {
			m.updatesErr = m.groupedUpdatesErr()
		}
		// Fresh successful refresh: clear UpdateAvailable for every service
		// in svcStatus BEFORE hydrating so verdicts the new result omits
		// (build-only this time, failed lookup, removed from compose) lose
		// their stale glyph. Cache-replay paths in servicesMsg/statusMsg
		// stay purely additive — they're not introducing new data, just
		// preserving existing verdicts across a status-map overwrite.
		m.reapplyUpdateVerdicts(msg.results)
		// Clearing updatesErr (when previously set) frees a footer line and
		// grows svcVisibleCount() by one. Run fixSvcOffset unconditionally
		// — also covers the symmetric off-screen success case, and the
		// helper is a cheap clamp when nothing actually changed.
		m.fixSvcOffset()
		return m, detailsCmd

	case updateDetailsMsg:
		// Clear the in-flight guard on EVERY arrival, before the identity
		// gates below — the same clear-before-check discipline updateInFlight
		// follows. A message that is dropped as superseded still means the
		// batch that produced it has finished, so leaving the flag set would
		// silently refuse every later detail fetch for the rest of the session.
		// Nothing else clears it, which is what keeps the phase bounded to one
		// batch globally: one raise, one arrival, one clear.
		m.detailsInFlight = false
		// The details are a bonus annotation on an entry the verdicts already
		// wrote, so this handler only ever merges into an existing entry and
		// never creates one. The identity is the message's OWN forKey plus the
		// entry's own fetchedAt, and NOT the session counter: forKey is the
		// context the batch was fetched under and fetchedAt names the exact
		// verdict set it annotates, so a U press mid-fetch (which replaces the
		// entry under the SAME session) is refused while a benign session bump
		// that left the entry untouched still merges. Both identities must
		// travel WITH the message: a session gate, or a key re-derived here,
		// made the rows unrecoverable for the entry's full 10-minute TTL after
		// an ordinary navigation — see the updateDetailsMsg doc comment.
		//
		// forKey rather than the CURRENT key is also what lets a scan that
		// finishes after the user has navigated away still land on the entry it
		// was fetched for, so returning to that project inside the TTL shows the
		// rows instead of an entry that can never fill.
		if entry, ok := m.updateCache[msg.forKey]; ok && !entry.err && entry.fetchedAt.Equal(msg.forEntry) {
			entry.details = msg.details
			if entry.details == nil {
				// Normalise so the entry RECORDS that a batch reported, even
				// though it reported nothing. details == nil is the refill
				// trigger, so leaving it nil here would re-scan the registry on
				// every screen entry for the full 10-minute success TTL each
				// time the detail fetch failed — the exact amplification the
				// error-swallowing at the fetch site exists to avoid.
				entry.details = map[string]compose.UpdateDetail{}
			}
			m.updateCache[msg.forKey] = entry
			// Render only when the merge landed on the context currently on
			// screen. redrawInspectFromCache reads the CURRENT key (it is a
			// render path), and its setInspectContent does SetXOffset(0), so
			// calling it for a foreign entry would reset the pane's horizontal
			// scroll to show data that did not change.
			//
			// The key compared is inspectUpdateKey(), the one the inspect screen
			// actually reads through — NOT updatesCacheKey(). In grouped mode
			// the model holds no project identity, so updatesCacheKey resolves
			// to the degenerate "\x00|<server>" and never equals the batch's
			// key: a batch landing while the inspect screen was open repainted
			// nothing, and the rows appeared only after esc and a second `i`.
			// Off the inspect screen the call is a no-op either way.
			if msg.forKey == m.inspectUpdateKey() {
				m.redrawInspectFromCache()
			}
		}
		// A batch this one's guard refused waits here, not on the next keystroke:
		// the guard bounds the phase to one batch, it does not cancel the work.
		// The refill reads the CURRENT entry, so it also covers the batch that
		// was refused while the user was somewhere else — the entry it would
		// have filled is the one still carrying details == nil.
		//
		// The call is hoisted out of the return on purpose. It has a pointer
		// receiver and mutates the same m the return carries; Go leaves the
		// evaluation order of a bare operand against a call operand
		// unspecified, and the mutation it would lose (detailsInFlight) is the
		// one that keeps this from becoming an unbounded registry loop.
		cmd := m.refillUpdateDetailsCmd()
		return m, cmd

	case refreshTickMsg:
		// Always reschedule the next tick to keep this a singleton background
		// loop. Only fire actual refreshes when the user is on the container
		// screen, not mid-confirmation, and no previous refresh is still in
		// flight — on a slow remote SSH hop docker stats can take longer than
		// statsRefreshInterval (5s), and without the m.refreshInFlight gate
		// the next tick would stack another pair of fetches on top.
		// The composer check gains a grouped branch: grouped mode holds no
		// composer by design, so testing for one would silence the periodic
		// refresh on exactly the screen that most needs it. What it needs
		// instead is a factory to reach the host-wide seam through.
		live := m.composer != nil
		if m.grouped {
			live = m.composerFactory != nil
		}
		if m.screen != screenSelectContainers || m.confirming || !live || m.refreshInFlight {
			return m, m.refreshTick()
		}
		m.refreshInFlight = true
		return m, tea.Batch(m.statusRefreshCmd(), m.statsRefreshCmd(), m.refreshTick())

	case stepEventMsg:
		// Same three gates pipelineDoneMsg and batchDoneMsg carry: the screen,
		// the sequence and the batch index. A step event from a cancelled or
		// superseded batch must not paint a row of the sequence running now —
		// and, above all, must not latch m.failed on a screen that has no
		// operation at all.
		if m.screen != screenProgress || msg.session != m.batchSession || msg.batchIdx != m.batchIdx {
			return m, nil
		}
		return m.handleStepEvent(msg.event)

	case preselectedConnectMsg:
		server := m.servers[m.preselectedServer]
		m.serverName = server.Name
		m.serverHost = server.Host
		m.serverColor = m.resolveServerColor(server)
		connectCmd, factory, loader, disconnect := m.connectCb(server)
		m.composerFactory = factory
		m.projectLoader = loader
		m.disconnectFunc = disconnect
		return m, tea.ExecProcess(connectCmd, func(err error) tea.Msg {
			return connectResultMsg{err: err}
		})

	case connectResultMsg:
		// Close the overlay on both branches. Neither is reachable with it open
		// today (the connect runs through tea.ExecProcess, which suspends key
		// input, and the overlay swallows the enter that starts a connect), but
		// the success branch reassigns m.screen and an overlay left open across
		// that would silently swap its key table. Departure-site cleanup here is
		// uniform with quitting / clearSearch / clearWaitState below.
		m.helpOpen = false
		if msg.err != nil {
			m.serverErr = msg.err
			m.composerFactory = m.localFactory
			m.projectLoader = m.localProjectLoader
			m.disconnectFunc = nil
			m.quitting = false
			// Clear ALL transient state from the failed connect attempt: name,
			// host, color, and update-detection flags. Without these, a
			// subsequent connect attempt to a different server would inherit
			// stale serverName (used in updatesCacheKey) and a leaked
			// updateInFlight that would suppress the next periodic refresh.
			m.serverName = ""
			m.serverHost = ""
			m.serverColor = ""
			m.updatesErr = ""
			m.updateInFlight = false
			// Clear rollback state too: a container-screen R fetch cannot have
			// been in flight during a connect attempt, but keep the departure-site
			// cleanup discipline uniform (mirrors clearSearch/clearWaitState).
			m.rollbackSnapshot = nil
			m.rollbackTargets = nil
			m.rollbackProj = compose.Project{}
			m.rollbackCleanup = nil
			m.rollbackFetchSession++
			// The failed connect leaves the user on the server screen, so the
			// grouped host view a previous server populated must go with it.
			m.grouped = false
			m.clearContainerScreen()
			m.clearSearch()
			m.clearWaitState()
			return m, nil
		}
		m.serverErr = nil
		// A successful connect lands on LIVE data rather than a static list,
		// so this site DOES bump statsSession / statusSession /
		// updatesSession (enterGroupedContainers does it) — the inverse of the
		// rule that held while the next screen was the project picker. The
		// resource those counters guard is fetched from here on, so the site
		// that starts fetching it is the site that must invalidate whatever a
		// previous server left in flight.
		cmd := m.enterGroupedContainers()
		m.loneAutoDrill = true
		return m, cmd

	case disconnectDoneMsg:
		return m, nil

	case logChunkMsg:
		if m.screen != screenLogs || msg.session != m.logsSession {
			return m, nil
		}
		following := m.logsViewport.AtBottom() // capture BEFORE appending
		m.appendRawChunk(msg.data)
		m.applyLogFormat() // SetContent preserves YOffset
		if following {
			m.logsViewport.GotoBottom()
		}
		return m, m.readLogChunk()

	case logDoneMsg:
		if m.screen != screenLogs || msg.session != m.logsSession {
			return m, nil
		}
		m.logsDone = true
		// Flush any in-flight partial line (a final line with no trailing newline)
		// into the raw buffer on BOTH clean and error EOF. Without this, the last
		// unterminated line would render (via derivedLogContent's unfiltered
		// partial slot) but permanently bypass the filter; and if it were the sole
		// content, logsRawLines would stay empty and the `f`/`/` open handlers'
		// empty-buffer guard would refuse to open. Capture the follow state before
		// re-deriving so a live tail stays pinned to the (now filtered) bottom.
		following := m.logsViewport.AtBottom()
		flushed := false
		if m.logsPartial != "" {
			m.logsRawLines = append(m.logsRawLines, m.logsPartial)
			m.logsPartial = ""
			flushed = true
		}
		if msg.err != nil {
			m.logsErr = msg.err
			// The terminal error is filter-exempt: it must render regardless of an
			// active filter, so it lives in a dedicated slot outside the filterable
			// raw-line buffer.
			m.logsErrLine = fmt.Sprintf("Error: %v", msg.err)
			m.applyLogFormat()
			m.logsViewport.GotoBottom() // force the error into view even if paused
			return m, nil
		}
		if flushed {
			m.applyLogFormat() // subject the flushed line to the filter
			if following {
				m.logsViewport.GotoBottom()
			}
		}
		return m, nil

	case configFileMsg:
		if m.screen != screenConfig || msg.session != m.configSession {
			return m, nil
		}
		if msg.err != nil {
			m.configErr = msg.err
			return m, nil
		}
		m.configErr = nil
		m.configContent = msg.data
		m.configViewport.SetContent(string(msg.data))
		return m, nil

	case configResolvedMsg:
		if m.screen != screenConfig || msg.session != m.configSession {
			return m, nil
		}
		if msg.err != nil {
			m.configShowRes = false
			if m.configContent != nil {
				m.configViewport.SetContent(string(m.configContent))
				v := false
				m.configValid = &v
				m.configValidMsg = fmt.Sprintf("resolved config failed: %v", msg.err)
			} else {
				m.configErr = msg.err
			}
			return m, nil
		}
		m.configErr = nil
		m.configValid = nil
		m.configValidMsg = ""
		m.configResolved = msg.data
		if m.configShowRes {
			m.configViewport.SetContent(string(msg.data))
		}
		return m, nil

	case configEditDoneMsg:
		if m.screen != screenConfig || msg.session != m.configSession {
			return m, nil
		}
		if msg.err != nil {
			m.configErr = msg.err
			return m, nil
		}
		// Re-fetch raw content and validate concurrently; reset to raw view
		// since the resolved cache is invalidated and raw is being re-fetched.
		m.configResolved = nil
		m.configShowRes = false
		return m, tea.Batch(m.fetchConfigFile(), m.fetchConfigValidate())

	case configValidateMsg:
		if m.screen != screenConfig || msg.session != m.configSession {
			return m, nil
		}
		if msg.err != nil {
			v := false
			m.configValid = &v
			m.configValidMsg = msg.err.Error()
		} else {
			v := true
			m.configValid = &v
			m.configValidMsg = ""
		}
		return m, nil

	case inspectDataMsg:
		if m.screen != screenInspect || msg.session != m.inspectSession {
			return m, nil
		}
		if msg.err != nil {
			m.inspectErr = msg.err
			return m, nil
		}
		if len(msg.data) == 0 {
			// A call that succeeded and printed nothing. rebuildInspectSummary
			// early-returns on empty bytes, so ParseInspect's own "empty
			// output" error never fires and viewInspect would read
			// "Loading..." for ever, with no error and no way to retry.
			m.inspectErr = fmt.Errorf("docker inspect returned no output")
			return m, nil
		}
		m.inspectRaw = msg.data
		m.inspectImageCreated = msg.imageCreated
		m.rebuildInspectSummary()
		if m.inspectErr != nil {
			// The parse failed and the raw bytes are the only content there is,
			// so land the user on them instead of on an empty pane under an
			// error line. Done HERE, on the transition into the error state,
			// not in rebuildInspectSummary — that also runs on every resize,
			// which would silently undo a later `r` back to the summary.
			m.inspectShowRaw = true
			m.setInspectContent()
			// Every redraw re-parses the same bytes and fails again, so the
			// rows have nowhere to land and the fetch would be discarded.
			return m, nil
		}
		m.setInspectContent()
		// A SECOND message, for updateDetailsCmd's reason: registry round-trips
		// must not hold the document.
		return m, m.fetchInspectDetail()

	case inspectDetailMsg:
		if m.screen != screenInspect || msg.session != m.inspectSession {
			return m, nil
		}
		// The service is the screen's — one visit inspects one — while the key
		// and the stamp are the message's, which the session gate does not pin.
		m.inspectMemo = inspectDetailMemo{
			key:     msg.forKey,
			service: m.inspectService,
			entry:   msg.forEntry,
			detail:  msg.detail,
		}
		m.redrawInspectFromCache()
		return m, nil

	case execDoneMsg:
		if m.screen != screenSelectContainers {
			return m, nil
		}
		m.pendingExec = false
		m.confirming = false
		if msg.err != nil {
			m.warning = fmt.Sprintf("exec failed: %v", msg.err)
		}
		// x bound the composer at press time and kept it across the prompt;
		// the exec is over, so grouped mode drops it again.
		m.unbindGroupedComposer()
		m.bumpFetchSessions()
		m.statsRequested = true
		m.refreshInFlight = true
		// Reset updateInFlight before calling maybeRefreshUpdatesCmd: the
		// session bump above invalidates any pending updatesMsg, so the
		// guard inside maybeRefreshUpdatesCmd must not refuse to fire a
		// fresh fetch just because a now-stale fetch is still in flight.
		m.updateInFlight = false
		cmd := m.containerFetchBatch(false)
		return m, cmd

	case pipelineDoneMsg:
		// Three gates: the screen, the sequence (esc-cancel and every departure
		// bump batchSession) and the batch index. Without the last two, a done
		// message queued by a batch the user cancelled out of would start the
		// next batch of a sequence that is over.
		if m.screen != screenProgress || msg.session != m.batchSession || msg.batchIdx != m.batchIdx {
			return m, nil
		}
		if m.failed {
			return m, nil
		}
		// The LAST batch's pipeline resolves the whole operation. Every other
		// one leaves it running, so the footer keeps saying "esc cancel".
		if m.batchIdx+1 >= len(m.batches) {
			m.done = true
		}
		// StopOnly has no health phase; a failed pipeline never reaches here.
		// Deploy/Restart/Rollback enter the waiting sub-state first, and it is
		// the wait — not the pipeline — that releases the next batch.
		if m.pendingOp == runner.StopOnly {
			return m, m.batchFinished()
		}
		// Hoisted: startWaitPhase mutates the receiver.
		cmd := m.startWaitPhase()
		return m, cmd

	case batchDoneMsg:
		// Same three gates pipelineDoneMsg carries: the screen, the sequence
		// and the batch index. A batch whose wait resolved after an esc-cancel
		// must not start the successor of a sequence that is over.
		if m.screen != screenProgress || msg.session != m.batchSession || msg.batchIdx != m.batchIdx {
			return m, nil
		}
		if m.failed || m.batchIdx+1 >= len(m.batches) {
			return m, nil
		}
		// This batch's pipeline has closed its channel and its health gate is
		// over, so its context is finished — cancel it to release it before the
		// next batch takes over m.cancel, which esc reads.
		if m.cancel != nil {
			m.cancel()
		}
		// Drop the finished batch's verdicts before the next one arms its own.
		m.clearWaitState()
		m.batchIdx++
		// Hoisted: startBatch mutates the receiver.
		cmd := m.startBatch()
		return m, cmd

	case waitTargetsMsg:
		if m.screen != screenProgress || !m.waiting || msg.session != m.waitSession {
			return m, nil
		}
		if msg.err != nil || len(msg.targets) == 0 {
			// The pipeline ran, but the batch's service set could not be
			// named, so there is nothing for the reducer to evaluate. Skip the
			// health gate rather than stall the sequence on it — in the TUI the
			// wait is advisory (esc skips it by hand for the same reason).
			m.clearWaitState()
			return m, m.batchFinished()
		}
		m.waitState = runner.NewWaitState(msg.targets)
		return m, m.pollWaitStatus()

	case waitTickMsg:
		// Stale ticks (skipped wait, departed screen, or a superseded session)
		// are dead — drop without rescheduling. A live tick fires the next poll.
		if m.screen != screenProgress || !m.waiting || msg.session != m.waitSession {
			return m, nil
		}
		return m, m.pollWaitStatus()

	case waitStatusMsg:
		if m.screen != screenProgress || !m.waiting || msg.session != m.waitSession {
			return m, nil
		}
		elapsed := m.waitElapsed()
		if msg.err != nil {
			// Transient poll failure: carry the reducer state forward and keep
			// polling. Feeding a nil/zero status map into EvaluateWait would
			// corrupt per-service verdicts (a running service would read as
			// not-running), so instead we sweep pending → timed out directly
			// once the deadline passes — guaranteeing termination even if
			// ContainerStatus keeps failing.
			if elapsed >= runner.DefaultWaitTimeout {
				m.sweepWaitTimeout()
				m.waiting = false
				// Hoisted: waitPhaseResolved mutates the receiver.
				cmd := m.waitPhaseResolved()
				return m, cmd
			}
			return m, m.waitTick()
		}
		var done bool
		m.waitState, done = runner.EvaluateWait(m.waitState, msg.status, runner.WaitOptions{}, elapsed)
		if done {
			// Wait resolved: stop polling but KEEP waitState so the verdict
			// lines (and the rollback hint on a failed deploy) stay rendered.
			m.waiting = false
			// Hoisted: waitPhaseResolved mutates the receiver.
			cmd := m.waitPhaseResolved()
			return m, cmd
		}
		return m, m.waitTick()

	case rollbackSnapshotMsg:
		// Drop a fetch that outlived its container-screen visit (a context change
		// bumped the session) or one that raced ahead of an in-progress
		// confirmation / search (don't clobber an active prompt).
		if m.screen != screenSelectContainers || msg.session != m.rollbackFetchSession {
			return m, nil
		}
		if m.confirming || m.searching {
			// Deliberately NO unbind here: an armed x prompt holds a composer
			// of its own that its own esc/enter path drops. Every other refusal
			// below unbinds, so grouped mode is never left holding one
			// project's composer while the cursor sits on another's row.
			return m, nil
		}
		if msg.err != nil {
			m.warning = fmt.Sprintf("rollback unavailable: %v", msg.err)
			m.unbindGroupedComposer()
			m.fixSvcOffset()
			return m, nil
		}
		if msg.snap == nil || len(msg.snap.Services) == 0 {
			m.warning = "No rollback snapshot found — deploy first to record one"
			m.unbindGroupedComposer()
			m.fixSvcOffset()
			return m, nil
		}
		// Use the target set captured at R-press time — NOT the live selection.
		// The user may have changed or cleared the multi-select during the async
		// fetch; re-deriving from the current selection would let an empty set
		// become an unintended all-service rollback (empty == all in the runner).
		// The session check above already rejected a stale fetch, so a matching
		// fetch always carries the capture from this R press.
		targets := m.rollbackTargets
		if len(targets) == 0 {
			// Defensive: a matching-session fetch always carries a non-empty
			// capture (guarded at R-press). Refuse rather than fall through to
			// an all-service rollback.
			m.warning = warnNoSelection
			m.unbindGroupedComposer()
			m.fixSvcOffset()
			return m, nil
		}
		// Every selected service must have a snapshot entry — mirror the CLI
		// refusal, naming exactly what is missing.
		var missing []string
		for _, svc := range targets {
			if _, ok := msg.snap.Services[svc]; !ok {
				missing = append(missing, svc)
			}
		}
		if len(missing) > 0 {
			slices.Sort(missing)
			m.warning = fmt.Sprintf("no rollback snapshot for: %s", strings.Join(missing, ", "))
			m.unbindGroupedComposer()
			m.fixSvcOffset()
			return m, nil
		}
		// Every selected service must ALSO still exist in the current compose file.
		// Rollback pins images only against the live compose file, so a snapshot
		// entry for a since-removed service must not resurrect it as a minimal
		// image-only override (mirrors the CLI filterLiveTargets named-target
		// refusal — the TUI selection is explicit, so a stale target refuses rather
		// than silently proceeding with a subset). msg.live is the fresh
		// ListServices result captured alongside the snapshot.
		liveSet := make(map[string]bool, len(msg.live))
		for _, svc := range msg.live {
			liveSet[svc] = true
		}
		var removed []string
		for _, svc := range targets {
			if !liveSet[svc] {
				removed = append(removed, svc)
			}
		}
		if len(removed) > 0 {
			slices.Sort(removed)
			m.warning = fmt.Sprintf("no longer in the compose file: %s", strings.Join(removed, ", "))
			m.unbindGroupedComposer()
			m.fixSvcOffset()
			return m, nil
		}
		// Snapshot present for all targets — enter the existing confirm flow with
		// the Rollback op. enterProgress (on confirm) reads m.rollbackSnapshot for
		// the prep.
		m.rollbackSnapshot = msg.snap
		m.pendingOp = runner.Rollback
		m.confirming = true
		// This is the one confirmation armed by a message rather than a key, so
		// the `?` open gate cannot have seen it. Close the overlay here instead:
		// otherwise a user who presses R and then ? before the fetch lands gets
		// the overlay drawn over a live rollback prompt, and the single esc that
		// closes it would leave the prompt armed underneath.
		m.helpOpen = false
		m.fixSvcOffset()
		return m, nil

	case rollbackPreppedMsg:
		// Prep runs only for the Rollback batch that dispatched it. Anything
		// else — the user left screenProgress, cancelled the sequence (esc
		// bumps batchSession), or the sequence has already moved on to the next
		// batch — is a superseded answer: invoke any cleanup so the override
		// file / ExtraComposeFiles don't leak, then drop it. Accepting one
		// would fail, or double-consume the events of, whatever is running now.
		if m.screen != screenProgress || msg.session != m.batchSession || msg.batchIdx != m.batchIdx {
			if msg.cleanup != nil {
				msg.cleanup()
			}
			return m, nil
		}
		if msg.err != nil {
			// Prep failed before the pipeline ran: mark the op failed and surface
			// the error on the progress screen. No cleanup to store — prep aborts
			// before mutating ExtraComposeFiles on error.
			m.failed = true
			m.rollbackErr = msg.err.Error()
			return m, nil
		}
		// Prep succeeded: the pipeline goroutine is already running (launched
		// inside prepareRollbackCmd). Store the cleanup for invocation on leaving
		// the progress screen (NEVER goroutine-deferred — see the race rule) and
		// start consuming pipeline events.
		m.rollbackCleanup = msg.cleanup
		return m, m.waitForEvent()

	case spinner.TickMsg:
		if m.screen == screenProgress && !m.done && !m.failed {
			var cmd tea.Cmd
			m.spinner, cmd = m.spinner.Update(msg)
			return m, cmd
		}
		return m, nil
	}

	return m, nil
}

// tryQuit returns tea.Quit immediately for local sessions.
// For remote connections (disconnectFunc != nil), it sets quitting = true
// to show a confirmation prompt instead.
func (m Model) tryQuit() (tea.Model, tea.Cmd) {
	if m.disconnectFunc != nil {
		m.quitting = true
		return m, nil // defer cleanup until the confirm ("y") actually quits
	}
	// Local session quitting for real: run any pending rollback-prep cleanup
	// (override temp-file removal + ExtraComposeFiles reset) on the main
	// goroutine so a hard exit during a rollback wait doesn't leak the file
	// (the remote /tmp override in particular has no reaper). No-op when no
	// rollback is in flight. Runs synchronously in Update — never
	// goroutine-deferred (the documented rollback cleanup-timing race rule).
	m.runRollbackCleanup()
	return m, tea.Quit
}

// takeSvcReload returns the drilled reload a prompt refused, and clears the
// flag. Nil when nothing is pending — or when there is no composer to reload
// through, which is grouped mode: loadServices dereferences m.composer, and a
// flag that outlived a drill-out must not fire there.
//
// It is the prompt-close half of the pair. The other half is
// containerFetchBatch, which consumes the same flag: a prompt closed by
// CONFIRMING leaves for the progress or exec screen instead of reloading, so
// without that second consumer the flag would sit set until some unrelated
// prompt closed much later.
func (m *Model) takeSvcReload() tea.Cmd {
	if !m.svcReloadPending {
		return nil
	}
	m.svcReloadPending = false
	if m.composer == nil {
		return nil
	}
	return m.loadServices()
}

// runRollbackCleanup invokes and clears the stored rollback-prep cleanup if set.
// Idempotent (nils the field) so a later leave-progress path can't double-invoke.
func (m *Model) runRollbackCleanup() {
	if m.rollbackCleanup != nil {
		m.rollbackCleanup()
		m.rollbackCleanup = nil
	}
}

// confirmPromptArmed reports whether a destructive confirmation prompt is
// drawn on the CURRENT screen, so the `?` intercept can refuse to cover it.
//
// The scoping is load-bearing, not tidiness: `confirming` is armed on the
// container screen and enterProgress does not clear it (only the esc back-nav
// out of screenProgress does), so an unscoped `!m.confirming` gate would keep
// the overlay shut for the entire life of the progress screen.
func (m Model) confirmPromptArmed() bool {
	switch m.screen {
	case screenSelectContainers:
		return m.confirming
	case screenSettingsList:
		return m.settingsDelete
	}
	return false
}

// containerSubStateActive reports whether the container screen is in a sub-state
// the svcErr error view cannot draw: an armed confirmation prompt, or an open
// search bar. Both are handled by intercepts ABOVE the svcErr key swallow in
// handleKey, so a failure landing while one is up would hide it while its keys
// stayed live — the armed-prompt case runs a Deploy/Restart/Stop against an
// invisible selection. It is the one gate on statusMsg's error path.
func (m Model) containerSubStateActive() bool {
	return m.confirming || m.searching
}

// typingInInput reports whether an open text input is capturing raw runes on
// the current screen. Two callers share it: the `?` intercept skips those
// screens so `?` — a regex metacharacter the log filter accepts in RE2 mode —
// lands in the input, and the q->esc rewrite skips them so server names like
// "qa-prod" stay typeable. A new screen that opens a text input needs one
// case here and nothing else.
func (m Model) typingInInput() bool {
	switch m.screen {
	case screenSelectContainers:
		return m.searching
	case screenLogs:
		return m.logFiltering || m.logSearching
	case screenSettingsForm:
		return m.settingsField < 4 // 0-3 are textinputs; 4 is the color picker
	}
	return false
}

func (m Model) handleKey(msg tea.KeyMsg) (tea.Model, tea.Cmd) {
	key := msg.String()

	// Quit confirmation intercept: when quitting is true, handle y/n/esc
	// and swallow all other keys.
	if m.quitting {
		switch key {
		case "y":
			// Confirmed quit on a remote session: run any pending rollback-prep
			// cleanup (remote /tmp override rm -f) before tearing down — the
			// ControlMaster socket is still live here, and Run()'s disconnectFunc
			// (which closes it) only fires after the tea loop exits. Main
			// goroutine, never goroutine-deferred (rollback cleanup race rule).
			m.runRollbackCleanup()
			return m, tea.Quit
		case "n", "esc":
			m.quitting = false
			return m, nil
		}
		return m, nil
	}

	// Key-reference overlay (`?`) intercept. It must precede the open block
	// below, or a `?` pressed while the overlay is open would re-open it and
	// never close it.
	if m.helpOpen {
		switch key {
		case "?", "esc", "q":
			m.helpOpen = false
			return m, nil
		case "ctrl+c":
			// Clear the flag and FALL THROUGH rather than return. That makes
			// each screen's existing ctrl+c semantics apply unchanged: the
			// local quit, the remote disconnect prompt, and the mid-progress
			// no-op. ctrl+c is NOT a hard exit from every screen.
			m.helpOpen = false
		default:
			return m, nil
		}
	}

	// Open the overlay. Skipped while a text input is capturing runes (`?` is
	// a regex metacharacter) and while a destructive confirmation is armed —
	// the overlay would hide the prompt, and the single esc that closes the
	// overlay would leave it armed underneath (confirmPromptArmed is
	// screen-scoped for a reason — see its doc).
	if key == "?" && !m.typingInInput() && !m.confirmPromptArmed() {
		m.helpOpen = true
		return m, nil
	}

	// q acts as a back key inside the app. It quits only when there is
	// no parent screen to navigate to (server-select, or the project /
	// containers screens when standalone). The typingInInput() guard skips
	// the whole rewrite while a text input is open — the container search
	// bar, the log filter/search bars, and the settings-form text fields —
	// so q reaches the input as a literal character (server names like
	// "qa-prod"). screenProgress while running is also excluded so q cannot
	// cancel an in-flight operation.
	if key == "q" && !m.typingInInput() {
		switch m.screen {
		case screenSelectServer:
			return m, tea.Quit
		case screenSelectContainers:
			// The extra !m.confirming term has no canGoBack analogue: an armed
			// prompt takes q as "cancel" (the esc handler clears it) even on the
			// standalone screen, where q would otherwise quit.
			if !m.canGoBack() && !m.confirming {
				return m, tea.Quit
			}
			key = "esc"
		case screenProgress:
			// A running pipeline swallows q: an in-flight operation must not be
			// cancelled by the back key. An OPEN HEALTH GATE does not — the
			// gate's esc STOPS (it never starts the next batch), and m.waiting
			// is its own terminal-enough state. Without the !m.waiting term a
			// mid-sequence gate (which opens with done and failed both false)
			// left q inert for up to one wait timeout per batch while the `?`
			// overlay's WAIT group still advertised it.
			if !m.done && !m.failed && !m.waiting {
				return m, nil
			}
			key = "esc"
		default:
			key = "esc"
		}
	}

	switch m.screen {
	case screenSelectServer:
		switch key {
		case "q", "ctrl+c":
			return m, tea.Quit
		case "up", "k":
			m.serverCursor = prevSelectable(m.serverEntries, m.serverCursor)
		case "down", "j":
			m.serverCursor = nextSelectable(m.serverEntries, m.serverCursor)
		case "enter":
			entry := m.serverEntries[m.serverCursor]
			switch entry.kind {
			case entryLocal:
				m.serverName = ""
				m.serverHost = ""
				m.serverColor = ""
				m.composerFactory = m.localFactory
				m.projectLoader = m.localProjectLoader
				m.disconnectFunc = nil
				m.quitting = false
				// Explicit cleanup for downstream state from any previous
				// server selection — per CLAUDE.md "Backward-navigation state
				// cleanup" discipline. projDir/projName feed the updatesCache
				// key, so leaving stale values would lookup the wrong cache
				// slot. updatesErr left over from a prior remote session
				// would leak into the local view's soft-warning slot.
				m.projDir = ""
				m.projName = ""
				m.updatesErr = ""
				m.rollbackSnapshot = nil
				m.rollbackTargets = nil
				m.rollbackProj = compose.Project{}
				m.rollbackCleanup = nil
				m.clearSearch()
				m.clearWaitState()
				if m.localComposer != nil {
					m.composer = m.localComposer
					// Local fast track: a cwd compose file means one project,
					// so this stays the DRILLED single-group screen it always
					// was rather than the host view. Any rows a previous
					// context left behind go with it — the reload below
					// replaces them, but not until its message arrives.
					m.grouped = false
					m.clearContainerScreen()
					m.bumpFetchSessions()
					m.statsRequested = true
					m.refreshInFlight = true
					// Reset updateInFlight before calling
					// maybeRefreshUpdatesCmd: the session bump above
					// invalidates any pending updatesMsg, so the guard
					// inside maybeRefreshUpdatesCmd must not refuse to fire
					// a fresh fetch just because a now-stale fetch is still
					// in flight.
					m.updateInFlight = false
					// The grouped host view is the parent screen: esc from
					// this drilled fast track drills back out to it.
					m.drilledFromHost = true
					m.screen = screenSelectContainers
					cmd := m.containerFetchBatch(true)
					return m, cmd
				}
				// Hoisted out of the return: the helper has a pointer
				// receiver and mutates the same m the return carries, and Go
				// leaves the evaluation order of a bare operand against a call
				// operand unspecified.
				cmd := m.enterGroupedContainers()
				m.loneAutoDrill = true
				return m, cmd
			case entryServer:
				server := m.servers[entry.serverIdx]
				m.serverName = server.Name
				m.serverHost = server.Host
				m.serverColor = m.resolveServerColor(server)
				connectCmd, factory, loader, disconnect := m.connectCb(server)
				m.composerFactory = factory
				m.projectLoader = loader
				m.disconnectFunc = disconnect
				return m, tea.ExecProcess(connectCmd, func(err error) tea.Msg {
					return connectResultMsg{err: err}
				})
			default:
				panic("unhandled default case")
			}
		case "s":
			if m.config != nil {
				m.screen = screenSettingsList
				m.settingsCursor = 0
				m.settingsDelete = false
				return m, nil
			}
		}

	case screenSelectContainers:
		if m.confirming {
			switch key {
			case "ctrl+c":
				return m.tryQuit()
			case "enter":
				if m.pendingExec {
					return m.enterExec()
				}
				var batches []opBatch
				switch {
				case m.pendingOp == runner.Rollback:
					// Rollback uses the set captured at R-press, not the live
					// selection (which the async fetch let drift). This keeps the
					// pipeline/prep target identical to what was validated and shown
					// in the confirm prompt. Its composer is bound at R-press too,
					// because the snapshot fetch already needed one — which is why
					// startBatch does NOT rebind for a Rollback.
					batches = []opBatch{{proj: m.rollbackProj, services: m.rollbackTargets}}
				case m.grouped:
					// The partition is recomputed rather than captured: the
					// prompt swallows every key that could change it, so this is
					// the same set the prompt named. Each batch binds its own
					// composer as the sequence reaches it; the first one is
					// validated here so a broken factory refuses before the
					// screen changes.
					batches = m.partitionSelection()
					if len(batches) == 0 || !m.bindProjComposer(batches[0].proj) {
						m.confirming = false
						m.fixSvcOffset()
						// Hoisted: pointer receiver, same m as the return.
						cmd := m.takeSvcReload()
						return m, cmd
					}
				default:
					batches = []opBatch{{proj: m.currentProject(), services: m.selectedContainers()}}
				}
				return m.enterProgress(batches)
			case "esc":
				m.confirming = false
				m.pendingExec = false
				// The x prompt is the one confirmation that keeps a bound
				// composer while the user is still on the container screen.
				// Cancelling must drop it, or grouped mode would keep serving
				// one project's composer to the next row's action key.
				m.unbindGroupedComposer()
				m.fixSvcOffset()
				// Hoisted: pointer receiver, same m as the return.
				cmd := m.takeSvcReload()
				return m, cmd
			}
			return m, nil
		}

		if m.searching {
			switch key {
			case "ctrl+c":
				return m.tryQuit()
			case "enter":
				// Commit: keep the query/matches live (highlights + n/N),
				// close the bar. If nothing matched, drop the query so we
				// don't leave a dead highlight/counter behind.
				m.searching = false
				if len(m.searchMatches) == 0 {
					m.clearSearch()
				}
				return m, nil
			case "esc":
				// Cancel: discard the query and restore the cursor to where
				// the user opened search. No back-navigation. Capture the
				// return cursor before clearSearch() (which resets
				// searchReturn) and delegate the field reset so this stays in
				// lockstep if clearSearch() gains a field.
				ret, id := m.searchReturn, m.searchReturnID
				m.clearSearch()
				if i, ok := indexOfRowID(m.svcEntries, m.svcGroups, id); ok {
					ret = i
				}
				m.svcCursor = ret
				m.clampSvcCursor()
				m.fixSvcOffset()
				return m, nil
			default:
				// Set the value-area budget BEFORE Update() so bubbles computes
				// this keystroke's horizontal-scroll offset with the correct width.
				// searchInputWidth() is keystroke-stable (reserves the widest
				// possible counter, not the live one), so the width is already
				// right regardless of how the match count shifts below; setting it
				// AFTER Update() would have bubbles compute the offset with the
				// PREVIOUS width, clipping the newest char/cursor for one frame.
				m.searchInput.Width = m.searchInputWidth()
				var cmd tea.Cmd
				m.searchInput, cmd = m.searchInput.Update(msg)
				m.searchQuery = m.searchInput.Value()
				// A folded group hides its rows, and a hidden row cannot be
				// jumped to — so a match inside one opens it before the row
				// indices are computed.
				if m.unfoldSearchMatches(m.searchQuery) {
					m.svcEntries = rebuildSvcEntries(m.svcGroups)
				}
				m.searchMatches = computeMatches(m.svcEntries, m.searchQuery)
				if len(m.searchMatches) > 0 {
					m.svcCursor = m.searchMatches[0]
					m.fixSvcOffset()
				}
				return m, cmd
			}
		}

		m.warning = ""

		// A load or refresh error replaces the WHOLE list on screen:
		// viewSelectContainers early-returns with the error text and a single
		// `q back` / `q quit` line, so the rows, the checkboxes and the cursor
		// are invisible. The groups and the selection behind it are kept on
		// purpose — a transient refresh failure must not throw away fold state
		// or a selection — so every key that acts on a row has to go inert
		// here, or it acts on rows the user cannot see. d/r/s armed a
		// confirmation the error screen has no slot to draw, and the enter that
		// followed ran the operation against that invisible stale selection.
		//
		// esc and ctrl+c are the only keys the error screen advertises; `?`
		// (handled by the intercept above, and never a row action) still opens.
		if m.svcErr != nil && key != "esc" && key != "ctrl+c" {
			m.fixSvcOffset()
			return m, nil
		}

		switch key {
		case "ctrl+c":
			return m.tryQuit()
		case "esc":
			// Two-stage esc: the first esc on a committed search clears the
			// search (highlights + n/N) and stays on the screen; a second esc
			// (no active search) falls through to the existing back-nav.
			if m.searchQuery != "" {
				m.clearSearch()
				m.fixSvcOffset()
				return m, nil
			}
			if m.grouped || m.loneDrilled {
				if m.canGoBack() {
					// Hoisted: pointer receiver, same m as the return.
					cmd := m.backToServerScreen()
					return m, cmd
				}
				return m, nil
			}
			if m.drilledFromHost {
				// Drill out: the grouped host view is the screen above a
				// single project now, so esc goes there rather than to a
				// separate screen. enterGroupedContainers owns the whole
				// reset — composer, project identity, rows, selection, search,
				// wait state and the four session counters — which is exactly
				// the backward-navigation cleanup this site owes.
				//
				// Hoisted: pointer receiver, same m as the return.
				proj := m.projName
				folds := m.groupFoldRestore
				picks := m.groupSelectionRestore
				own := proj == "" && len(m.svcStatus) > 0
				cmd := m.enterGroupedContainers()
				// All AFTER the call, which drops them with the rows they
				// name. The layout and the selection the drill-in captured are
				// what this transition has to carry across its own cleanup.
				m.groupFoldRestore = folds
				m.groupSelectionRestore = picks
				m.loneLandingSkip = own
				// The project's HEADER, never the service row the drilled
				// cursor sat on: the landing can arrive folded — a fresh one
				// always does, a restored one wherever the user left that group
				// closed — so that row need not exist. Where no header is drawn
				// either (a lone group the restore leaves open) the target
				// misses and restoreCursorRow clamps to row 0, which is that
				// project anyway. The entryLocal fast track drills out carrying
				// no name — it never looks one up — so it arms no cursor target
				// rather than an id ok() would refuse to spend.
				if proj != "" {
					m.groupCursorPending = svcRowID{proj: proj, header: true}
				}
				return m, cmd
			}
		case "enter":
			// Drill into the project the cursor ROW belongs to — a header IS
			// its group, and a service row names the same group just as
			// unambiguously. Binding this to headers alone stranded the very
			// common host that runs exactly ONE compose project: a single group
			// emits no header at all (that is the degenerate render the drilled
			// screen depends on), so there was no row to drill from and the
			// screen — with it the never-created services, the automatic update
			// scan and the project breadcrumb — was unreachable.
			// On the drilled screen enter belongs to the confirmation prompt
			// (handled by the intercept above), so it is inert here.
			entry, ok := m.cursorEntry()
			if !m.grouped || !ok {
				m.fixSvcOffset()
				return m, nil
			}
			// Hoisted out of the return: the helper has a pointer receiver and
			// mutates the same m the return carries.
			cmd := m.drillIntoGroup(entry.groupIdx)
			return m, cmd
		case "up", "k":
			if m.svcCursor > 0 {
				m.svcCursor--
			}
			m.fixSvcOffset()
		case "down", "j":
			if m.svcCursor < len(m.svcEntries)-1 {
				m.svcCursor++
			}
			m.fixSvcOffset()
		case "pgup", "pgdown":
			// The step is the WHOLE visible window, so a pgdown from the top
			// of it lands one row past the bottom edge and fixSvcOffset
			// scrolls the window by one.
			page := m.svcVisibleCount()
			if key == "pgup" {
				m.svcCursor -= page
			} else {
				m.svcCursor += page
			}
			m.clampSvcCursor()
			m.fixSvcOffset()
		case " ":
			// Multi-select exists only to feed d/r/s/R. On a read-only composer
			// those are gated, so toggling would arm nothing — and the row
			// checkbox is not rendered either (see viewSelectContainers).
			//
			// Every gated key below re-clamps before returning: the dispatch
			// clears m.warning above, which frees the warning footer line and
			// grows svcVisibleCount() by one, so a scrolled list would keep a
			// too-large svcOffset and render a blank row at the bottom.
			if m.readOnly() {
				m.fixSvcOffset()
				return m, nil
			}
			// space carries two meanings, decided by the ROW under the cursor:
			// a group header folds, a service row selects. Folding is display
			// state only — svcRefs ignores it, so a service selected before its
			// group folded still reaches the operation.
			entry, ok := m.cursorEntry()
			if !ok {
				m.fixSvcOffset()
				return m, nil
			}
			if entry.kind == entrySvcGroupHeader {
				// A deliberate UNFOLD is a request to look at the group, so it
				// earns a cache-first update scan for that group alone. Folding
				// returns false and fetches nothing. Hoisted out of the return:
				// the helper has a pointer receiver and mutates the same m the
				// return carries.
				if !m.toggleGroupFold(entry.groupIdx) {
					return m, nil
				}
				cmd := m.groupUnfoldUpdatesCmd(entry.groupIdx)
				return m, cmd
			}
			// An unmanaged container has no compose project to operate on, so
			// its row draws no checkbox and space must not fill one in.
			if m.groupUnmanaged(entry.groupIdx) {
				m.fixSvcOffset()
				return m, nil
			}
			if key := m.svcKeyAt(m.svcCursor); key != "" {
				m.selected[key] = !m.selected[key]
			}
		case "left", "right":
			// The fold keys act on the cursor's GROUP, from a service row as
			// well as from its header — space folds only from the header, and
			// twenty rows into a project that means scrolling back up to close
			// it. Grouped-only: the drilled screen is one group and draws no
			// header to fold.
			if m.readOnly() || !m.grouped {
				m.fixSvcOffset()
				return m, nil
			}
			gi, ok := m.cursorGroupIdx()
			if !ok {
				m.fixSvcOffset()
				return m, nil
			}
			// Directional, not a toggle: left only ever folds, right only ever
			// unfolds, so a held key settles instead of oscillating. That is
			// also what makes the unfold update scan directional for free: ←
			// passes folded == true and can never report an unfold, and a → on
			// an already open group changes nothing and reports none. Hoisted
			// out of the return for the reason the space handler above names.
			if !m.foldGroupAt(gi, key == "left") {
				return m, nil
			}
			cmd := m.groupUnfoldUpdatesCmd(gi)
			return m, cmd
		case "z":
			// One key with the shape `a` already uses for the selection: any
			// group still open means fold everything, otherwise unfold.
			if m.readOnly() || !m.grouped {
				m.fixSvcOffset()
				return m, nil
			}
			m.foldAllGroups(m.anyGroupUnfolded())
			return m, nil
		case "a":
			if m.readOnly() {
				m.fixSvcOffset()
				return m, nil
			}
			// Fold-aware: see eachUnfoldedSelectableRef.
			if !m.toggleSelectAll() && m.selectableCount() > 0 {
				m.warning = warnAllSelectableFolded
				m.fixSvcOffset()
				return m, nil
			}
		case "r":
			if m.readOnly() {
				m.fixSvcOffset()
				return m, nil
			}
			m.armOperation(runner.Restart)
		case "d":
			if m.readOnly() {
				m.fixSvcOffset()
				return m, nil
			}
			m.armOperation(runner.Deploy)
		case "s":
			if m.readOnly() {
				m.fixSvcOffset()
				return m, nil
			}
			m.armOperation(runner.StopOnly)
		case "R":
			// Roll the selected services back to the last-deployed digests. Needs
			// the concrete-composer RollbackPreparer capability (ReadSnapshot +
			// PrepareRollback); a mock/composer without it makes R a no-op (mirrors
			// the c/x type-assert guards). Guards mirror the action keys: an empty
			// list is ignored (like l/x), an empty selection warns (like r/d/s).
			// A fresh async ReadSnapshot decides warning vs confirmation.
			// The readOnly gate is explicit rather than relying on the type
			// assertion below (HostContainers is not a RollbackPreparer): an
			// inert key that a help table still names is the failure mode this
			// gate pairs with, so the gate and the table move together.
			if m.readOnly() {
				m.fixSvcOffset()
				return m, nil
			}
			// Grouped mode: a rollback restores ONE project's recorded digests
			// from that project's own snapshot file, so a capture that spans
			// projects is refused outright — before any composer is bound,
			// since there is no single project to bind. Everything below then
			// runs against the one project the capture names, in the same order
			// the drilled screen has always used.
			// The project the capture belongs to. Drilled mode has one and it
			// is the Model's own; grouped mode reads it off the batch, because
			// there the Model carries no project identity at all.
			rbProj := m.currentProject()
			if m.grouped {
				batches := m.partitionSelection()
				if len(batches) > 1 {
					m.warning = warnRollbackCrossProject
					m.fixSvcOffset()
					return m, nil
				}
				if len(batches) == 0 || !m.bindProjComposer(batches[0].proj) {
					m.fixSvcOffset()
					return m, nil
				}
				rbProj = batches[0].proj
			}
			if _, ok := m.composer.(RollbackPreparer); !ok {
				m.unbindGroupedComposer()
				m.fixSvcOffset()
				return m, nil
			}
			if !m.hasServices() {
				m.unbindGroupedComposer()
				m.fixSvcOffset()
				return m, nil
			}
			if m.selectedCount() == 0 {
				m.unbindGroupedComposer()
				m.warning = warnNoSelection
				m.fixSvcOffset()
				return m, nil
			}
			// Capture the selected target set NOW, at press time. The snapshot
			// fetch below is async, so the live multi-select can change or clear
			// before rollbackSnapshotMsg lands; carrying the captured set through
			// the whole flow (validation → confirm → prep → pipeline) prevents a
			// since-cleared selection from becoming an all-service rollback
			// (empty == all in the runner). Non-empty here (selectedCount guard).
			m.rollbackTargets = m.selectedContainers()
			m.rollbackProj = rbProj
			// Bump the fetch session first (invalidating any prior in-flight R
			// fetch) and capture it inside the Cmd for staleness rejection; the
			// same session also guards the captured rollbackTargets.
			m.rollbackFetchSession++
			return m, m.fetchRollbackSnapshot()
		case "n":
			// Cycle to the next match (committed search only; no-op otherwise).
			m.cycleMatch(true)
		case "N":
			// Cycle to the previous match (committed search only; no-op otherwise).
			m.cycleMatch(false)
		case "/":
			// Open the search bar. Guard an empty row list (mirrors l/x). A
			// fresh textinput is constructed on every open so tests that build
			// Model literals directly (bypassing NewModel) still get a live
			// input.
			if len(m.svcEntries) == 0 {
				return m, nil
			}
			// Clear any prior committed search FIRST so reopening starts from a
			// clean slate: without this, the fresh empty input would render
			// alongside stale highlights + a stale counter, and an immediate
			// enter would re-commit the OLD query (searchMatches still non-empty).
			// clearSearch() zeroes searching/searchReturn, so set them AFTER it.
			m.clearSearch()
			m.searchInput = textinput.New()
			m.searching = true
			m.searchReturn = m.svcCursor
			m.searchReturnID = m.cursorRowID()
			// Set Width on this PERSISTED model so bubbles scrolls the value
			// horizontally to keep the cursor visible (a value-receiver set in
			// searchBarLine would be discarded). Width 0 = unbounded when size
			// is unknown (tests).
			m.searchInput.Width = m.searchInputWidth()
			m.searchInput.Focus()
			return m, nil
		case "l":
			if _, ok := m.cursorService(); !ok {
				m.fixSvcOffset()
				return m, nil
			}
			if !m.bindCursorComposer() {
				m.fixSvcOffset()
				return m, nil
			}
			return m.enterLogs()
		case "c":
			// Explicit gate for the same reason as R: HostContainers is not a
			// ConfigProvider, so c already no-ops, but the gate keeps the key's
			// absence from the read-only help table honest.
			if m.readOnly() {
				m.fixSvcOffset()
				return m, nil
			}
			// The unmanaged bucket is refused before the composer is even
			// bound: it has no compose file, so binding it would only produce
			// a composer the assertion below rejects.
			if g, ok := m.cursorGroup(); m.grouped && (!ok || g.proj.Unmanaged) {
				m.fixSvcOffset()
				return m, nil
			}
			if !m.bindCursorComposer() {
				m.fixSvcOffset()
				return m, nil
			}
			if _, ok := m.composer.(ConfigProvider); ok {
				return m.enterConfig()
			}
			m.unbindGroupedComposer()
			m.fixSvcOffset()
		case "i":
			// Deliberately NOT gated on m.readOnly(): inspect is read-only by
			// nature and works identically on both container variants, so it is
			// named in both help tables.
			if _, ok := m.cursorService(); !ok {
				m.fixSvcOffset()
				return m, nil
			}
			if !m.bindCursorComposer() {
				m.fixSvcOffset()
				return m, nil
			}
			if _, ok := m.composer.(Inspector); !ok {
				m.unbindGroupedComposer()
				m.fixSvcOffset()
				return m, nil
			}
			return m.enterInspect()
		case "x":
			if _, ok := m.cursorService(); !ok {
				m.fixSvcOffset()
				return m, nil
			}
			if !m.bindCursorComposer() {
				m.fixSvcOffset()
				return m, nil
			}
			if _, ok := m.composer.(ExecProvider); !ok {
				m.unbindGroupedComposer()
				m.fixSvcOffset()
				return m, nil
			}
			if st, ok := m.svcStatus[m.svcKeyAt(m.svcCursor)]; !ok || !st.Running {
				m.warning = "Container is not running"
				m.unbindGroupedComposer()
				m.fixSvcOffset()
				return m, nil
			}
			// The composer stays bound across the prompt — enterExec runs on
			// the confirming `enter`. Cancelling the prompt unbinds it again.
			m.confirming = true
			m.pendingExec = true
			m.fixSvcOffset()
		case "U":
			// Force-refresh CheckUpdates, bypassing the TTL cache. Matches
			// the periodic-refresh UX of stats: no transient "checking…" —
			// cells just blank until the result arrives. The session is NOT
			// bumped here because the context (project + server) hasn't
			// changed; we just want a fresh result for the same session.
			// Guard against stacking: if a refreshUpdates is already in
			// flight (e.g. the user mashes U or a previous request hasn't
			// completed), the previous response will hydrate the same
			// session. Firing another fetch would only burn registry calls.
			// The detail phase is deliberately NOT gated here — it has its
			// own m.detailsInFlight guard inside updateDetailsCmd, so the
			// verdicts stay force-refreshable while the (much longer) detail
			// batch resolves.
			//
			// The guard is checked before the grouped branch binds anything:
			// a refusal must leave the composer exactly as it found it, and it
			// NAMES the refusal rather than going inert: the dispatch cleared
			// m.warning above the switch, so the line costs svcVisibleCount a
			// row and owes the same re-clamp every other gated container key
			// owes.
			if m.updateInFlight {
				m.warning = warnUpdateScanBusy
				m.fixSvcOffset()
				return m, nil
			}
			if m.grouped {
				// Grouped mode has two update triggers — U here and a
				// deliberate single-group unfold (groupUnfoldUpdatesCmd) — and
				// both scan ONE group. U's is the cursor row's. A host-wide
				// scan would fan out across every project at once, which is the
				// registry cost autoUpdatesAllowed refuses to spend
				// automatically; asking for it by hand does not make it
				// cheaper.
				g, ok := m.cursorGroup()
				if !ok {
					m.unbindGroupedComposer()
					m.fixSvcOffset()
					return m, nil
				}
				return m, m.scanGroupCmd(g.proj)
			}
			if m.composer == nil {
				return m, nil
			}
			m.updateInFlight = true
			return m, m.refreshUpdates()
		}

	case screenLogs:
		// Layered esc ladder (peel inner → outer): (1) typing-search cancel,
		// (2) typing-filter cancel, (3) committed-search clear-only, (4)
		// committed-filter clear-only, (5) leave the screen. Rungs 1–2 live in
		// the two typing intercepts below (they own esc while an input is open);
		// rungs 3–5 live in the main switch's `esc` case (reached only when no
		// input is open). Because filter and search bars are mutually exclusive
		// (only one input can be open at a time), the two intercepts never both
		// run, and by the time control reaches the main switch both logFiltering
		// and logSearching are false — so rungs 3/4 need only test the committed
		// query strings.
		//
		// Typing intercept — MUST be the first statement so that while an input
		// bar is open every keystroke routes to it (mirrors the container-screen
		// `if m.searching` intercept). Without this, typing `w`/`p`/`G`/`f`/`q`
		// into the filter query would fire wrap/pretty/gotobottom/filter/back.
		if m.logFiltering {
			switch key {
			case "ctrl+c":
				return m.tryQuit()
			case "enter":
				// Commit: close the bar, keep the last-good query live. If no
				// valid query was entered, fully clear so no dead filter state
				// (an in-progress bad regex, say) lingers.
				if m.logFilterQuery == "" {
					m.clearLogFilter()
				} else {
					m.logFiltering = false
					m.logFilterInput.Blur()
				}
				return m, nil
			case "esc":
				// Ladder rung 2 (typing-filter cancel): discard the in-progress
				// query and restore the full unfiltered view, staying on the
				// screen (no back-nav).
				m.clearLogFilter()
				m.rederiveLogs()
				return m, nil
			case "ctrl+r":
				// Toggle regex vs. substring matching, then re-evaluate the live
				// query under the new mode.
				m.logFilterIsRegex = !m.logFilterIsRegex
				m.recomputeLogFilter()
				return m, nil
			default:
				// Set the value-area budget BEFORE Update() so bubbles computes
				// this keystroke's horizontal-scroll offset with the correct width
				// (setting it after would use the previous width, clipping the
				// newest char/cursor for one frame). logFilterInputWidth() is
				// keystroke-stable, so it's already right regardless of the count.
				m.logFilterInput.Width = m.logFilterInputWidth()
				var cmd tea.Cmd
				m.logFilterInput, cmd = m.logFilterInput.Update(msg)
				m.recomputeLogFilter()
				return m, cmd
			}
		}

		// Search typing intercept — the filter intercept above has an exact
		// companion here. While the search bar is open every keystroke routes to
		// logSearchInput so q/n/N type literally instead of firing back/cycle.
		if m.logSearching {
			switch key {
			case "ctrl+c":
				return m.tryQuit()
			case "enter":
				// Commit: close the bar, keep highlights + n/N live. An empty
				// query — OR a valid-but-non-matching one — fully clears so no
				// dead search state (a live "(no match)" counter with inert n/N)
				// lingers. Mirrors the container search's zero-match drop.
				if m.logSearchQuery == "" || len(m.logSearchMatches) == 0 {
					m.clearLogSearch()
					m.setLogViewportContent()
				} else {
					m.logSearching = false
					m.logSearchInput.Blur()
				}
				return m, nil
			case "esc":
				// Ladder rung 1 (typing-search cancel): discard the in-progress
				// query and clear the highlight, staying on the screen. Mirrors
				// the container search's esc-while-typing, which discards without
				// leaving; the log view has no cursor to restore (searchReturn),
				// so this simply cancels typing and stays.
				m.clearLogSearch()
				m.setLogViewportContent()
				return m, nil
			case "ctrl+r":
				m.logSearchIsRegex = !m.logSearchIsRegex
				m.recomputeLogSearch()
				return m, nil
			default:
				// Set the value-area budget BEFORE Update() (see the filter
				// intercept above for the ordering rationale).
				m.logSearchInput.Width = m.logSearchInputWidth()
				var cmd tea.Cmd
				m.logSearchInput, cmd = m.logSearchInput.Update(msg)
				m.recomputeLogSearch()
				return m, cmd
			}
		}

		switch key {
		case "ctrl+c":
			return m.tryQuit()
		case "esc":
			// Ladder rungs 3–4 (no input open — both intercepts above returned
			// early, so logFiltering/logSearching are false here). Peel the
			// committed search before the committed filter so that with BOTH
			// live, the first esc clears search only, the second clears filter
			// only, and only the third (rung 5) leaves the screen.
			if m.logSearchQuery != "" {
				// Rung 3 (committed-search clear-only): drop the highlight +
				// n/N, stay on the screen.
				m.clearLogSearch()
				m.setLogViewportContent()
				return m, nil
			}
			if m.logFilterQuery != "" {
				// Rung 4 (committed-filter clear-only): drop the filter,
				// re-derive the full view, stay on the screen.
				m.clearLogFilter()
				m.rederiveLogs()
				return m, nil
			}
			// Rung 5 (leave screen): neither active — cancel the log context,
			// clear all log state, and return to the container screen.
			if m.logsCancel != nil {
				m.logsCancel()
			}
			m.logsService = ""
			m.logsCancel = nil
			m.logsDone = false
			m.logsErr = nil
			m.logsPipeR = nil
			m.logsViewport = viewport.Model{}
			m.logsWrap = false
			m.logsPretty = false
			m.logsRawLines = nil
			m.logsPartial = ""
			m.logsScanned = 0
			m.logsFormatted = ""
			m.logFilterShown = 0
			m.logsErrLine = ""
			m.clearLogFilter()
			m.clearLogSearch()
			m.screen = screenSelectContainers
			// The composer was bound by the action key that opened this screen
			// (grouped mode only); returning to the host view drops it again.
			m.unbindGroupedComposer()
			m.bumpFetchSessions()
			m.statsRequested = true
			m.refreshInFlight = true
			// Reset updateInFlight before calling maybeRefreshUpdatesCmd: the
			// session bump above invalidates any pending updatesMsg, so the
			// guard inside maybeRefreshUpdatesCmd must not refuse to fire a
			// fresh fetch just because a now-stale fetch is still in flight.
			m.updateInFlight = false
			cmd := m.containerFetchBatch(false)
			return m, cmd
		case "w":
			following := m.logsViewport.AtBottom()
			m.logsWrap = !m.logsWrap
			if m.logsWrap {
				m.logsViewport.SetHorizontalStep(0)
			} else {
				m.logsViewport.SetHorizontalStep(4)
			}
			m.fullReformat()
			if following {
				m.logsViewport.GotoBottom()
			}
			return m, nil
		case "p":
			following := m.logsViewport.AtBottom()
			m.logsPretty = !m.logsPretty
			m.fullReformat()
			if following {
				m.logsViewport.GotoBottom()
			}
			return m, nil
		case "G":
			m.logsViewport.GotoBottom()
			return m, nil
		case "f":
			// Open the live filter. Early-return on an empty raw buffer (mirrors
			// the l/x empty-list guards on the container screen). The input is
			// built lazily here — NOT in NewModel — so Model{} test literals stay
			// valid (a zero-value textinput is never rendered while closed).
			if len(m.logsRawLines) == 0 {
				return m, nil
			}
			// Reset any prior committed filter FIRST so reopening starts from a
			// clean slate (mirrors the container `/` clearSearch guard): without
			// this the fresh empty input would render while the view stays
			// narrowed and the bar shows the stale N/M, and an immediate enter
			// would re-commit the OLD query. rederiveLogs restores the full view.
			m.clearLogFilter()
			m.rederiveLogs()
			m.logFilterInput = textinput.New()
			m.logFiltering = true
			// Set Width on this PERSISTED model so bubbles scrolls the value to
			// keep the cursor visible (a value-receiver set in logBarLine would be
			// discarded). Width 0 = unbounded when size is unknown (tests).
			m.logFilterInput.Width = m.logFilterInputWidth()
			m.logFilterInput.Focus()
			return m, nil
		case "/":
			// Open search-within-highlight. Early-return when there is genuinely
			// nothing to search: no folded survivor (logFilterShown == 0), no
			// in-flight partial, and no terminal error. Testing derivedLogContent()
			// == "" instead would wrongly refuse to open over a single kept BLANK
			// survivor (logFilterShown == 1) — an empty rendered string that is
			// still a real searchable physical line. The input is built lazily
			// here — NOT in NewModel — so Model{} test literals stay valid; it is
			// only rendered while logSearching.
			if m.logFilterShown == 0 && m.logsPartial == "" && m.logsErrLine == "" {
				return m, nil
			}
			// Reset any prior committed search FIRST so reopening starts from a
			// clean slate (mirrors the container `/` clearSearch guard): stale
			// highlights + counter would otherwise persist and an immediate enter
			// would re-commit the OLD query. setLogViewportContent drops the stale
			// highlights immediately.
			m.clearLogSearch()
			m.setLogViewportContent()
			m.logSearchInput = textinput.New()
			m.logSearching = true
			// Set Width on the PERSISTED model so bubbles scrolls the value to keep
			// the cursor visible (see the filter-open comment above).
			m.logSearchInput.Width = m.logSearchInputWidth()
			m.logSearchInput.Focus()
			return m, nil
		case "n":
			// Cycle to the next match. No-op without a committed search; the
			// viewport does not bind n/N, so swallowing them when idle is a
			// no-op either way.
			m.cycleLogMatch(true)
			return m, nil
		case "N":
			m.cycleLogMatch(false)
			return m, nil
		default:
			var cmd tea.Cmd
			m.logsViewport, cmd = m.logsViewport.Update(msg)
			return m, cmd
		}

	case screenConfig:
		switch key {
		case "ctrl+c":
			return m.tryQuit()
		case "esc":
			m.configContent = nil
			m.configResolved = nil
			m.configViewport = viewport.Model{}
			m.configShowRes = false
			m.configErr = nil
			m.configValid = nil
			m.configValidMsg = ""
			m.screen = screenSelectContainers
			// Unlike the logs/progress returns this site fires no status
			// refresh of its own (the config screen changes no container
			// state), so grouped mode asks for the host view explicitly —
			// the bound composer it drops here was the only thing that could
			// have answered a per-project refresh.
			if m.grouped {
				m.unbindGroupedComposer()
				return m, m.loadGroups()
			}
			return m, nil
		case "r":
			m.configShowRes = !m.configShowRes
			if m.configShowRes {
				if m.configResolved != nil {
					m.configViewport.SetContent(string(m.configResolved))
				} else {
					return m, m.fetchConfigResolved()
				}
			} else {
				if m.configContent != nil {
					m.configViewport.SetContent(string(m.configContent))
				}
			}
			return m, nil
		case "e":
			cp, ok := m.composer.(ConfigProvider)
			if !ok {
				return m, nil
			}
			cmd, err := cp.EditCommand(m.ctx)
			if err != nil {
				m.configErr = err
				return m, nil
			}
			session := m.configSession
			return m, tea.ExecProcess(cmd, func(err error) tea.Msg {
				return configEditDoneMsg{err: err, session: session}
			})
		default:
			var cmd tea.Cmd
			m.configViewport, cmd = m.configViewport.Update(msg)
			return m, cmd
		}

	case screenInspect:
		switch key {
		case "ctrl+c":
			return m.tryQuit()
		case "esc":
			m.clearInspect()
			// No refreshStatus(): the inspect screen is read-only and changes
			// no container state, so it returns like screenConfig rather than
			// like screenLogs/screenProgress.
			m.screen = screenSelectContainers
			if m.grouped {
				m.unbindGroupedComposer()
				return m, m.loadGroups()
			}
			return m, nil
		case "r":
			// Two-way toggle over two buffers already in hand — no refetch,
			// unlike screenConfig's r, whose resolved half is lazily fetched.
			// The gate reads the TARGET buffer, not just the raw one: a failed
			// FETCH leaves neither buffer and a failed PARSE leaves the raw
			// bytes but no summary, so in both states the toggle would only
			// flip the footer's own label over an empty pane. viewInspect drops
			// the token from the same predicate, so the key and the footer
			// cannot disagree.
			if !m.inspectToggleAvailable() {
				return m, nil
			}
			m.inspectShowRaw = !m.inspectShowRaw
			m.setInspectContent()
			m.inspectViewport.GotoTop()
			return m, nil
		default:
			// up/down/pgup/pgdown reach the viewport here, matching screenConfig.
			var cmd tea.Cmd
			m.inspectViewport, cmd = m.inspectViewport.Update(msg)
			return m, cmd
		}

	case screenSettingsList:
		if m.settingsDelete {
			switch key {
			case "y":
				idx := m.settingsCursor
				newServers := slices.Clone(m.config.Servers)
				newServers = slices.Delete(newServers, idx, idx+1)

				// Clean up orphaned groups
				newGroups := cleanOrphanedGroups(m.config.Groups, newServers)

				tmpCfg := &config.Config{Groups: newGroups, Servers: newServers}
				if err := tmpCfg.Save(m.configPath); err != nil {
					m.settingsErr = fmt.Sprintf("save failed: %v", err)
					m.settingsDelete = false
					return m, nil
				}
				m.config.Groups = newGroups
				m.config.Servers = newServers
				m.servers = m.config.Servers
				m.serverEntries = buildServerEntries(m.servers)
				if m.settingsCursor >= len(m.config.Servers) && m.settingsCursor > 0 {
					m.settingsCursor--
				}
				m.fixServerCursor()
				m.settingsDelete = false
				m.settingsErr = ""
			case "n", "esc":
				m.settingsDelete = false
			}
			return m, nil
		}

		switch key {
		case "ctrl+c":
			return m.tryQuit()
		case "esc":
			m.screen = screenSelectServer
			m.settingsErr = ""
			return m, nil
		case "up", "k":
			if m.settingsCursor > 0 {
				m.settingsCursor--
			}
		case "down", "j":
			if m.settingsCursor < len(m.config.Servers)-1 {
				m.settingsCursor++
			}
		case "a":
			m.settingsEditing = -1
			m.settingsField = 0
			m.settingsColor = ""
			m.settingsErr = ""
			m.settingsInputs = initSettingsInputs()
			m.settingsInputs[0].Focus()
			m.screen = screenSettingsForm
			return m, nil
		case "enter", "e":
			if len(m.config.Servers) == 0 {
				return m, nil
			}
			srv := m.config.Servers[m.settingsCursor]
			m.settingsEditing = m.settingsCursor
			m.settingsField = 0
			if srv.Group != "" {
				m.settingsColor = m.config.GroupColor(srv.Group)
			} else {
				m.settingsColor = srv.Color
			}
			m.settingsErr = ""
			m.settingsInputs = initSettingsInputs()
			m.settingsInputs[0].SetValue(srv.Name)
			m.settingsInputs[1].SetValue(srv.Host)
			m.settingsInputs[2].SetValue(srv.ProjectDir)
			m.settingsInputs[3].SetValue(srv.Group)
			m.settingsInputs[0].Focus()
			m.screen = screenSettingsForm
			return m, nil
		case "d":
			if len(m.config.Servers) > 0 {
				m.settingsDelete = true
			}
		}

	case screenSettingsForm:
		switch key {
		case "ctrl+c":
			return m.tryQuit()
		case "esc":
			m.screen = screenSettingsList
			m.settingsErr = ""
			return m, nil
		case "tab", "down":
			if m.settingsField < 4 {
				m.settingsInputs[m.settingsField].Blur()
			}
			m.settingsField = (m.settingsField + 1) % 5
			if m.settingsField < 4 {
				m.settingsInputs[m.settingsField].Focus()
			}
		case "shift+tab", "up":
			if m.settingsField < 4 {
				m.settingsInputs[m.settingsField].Blur()
			}
			m.settingsField = (m.settingsField + 4) % 5
			if m.settingsField < 4 {
				m.settingsInputs[m.settingsField].Focus()
			}
		case "left":
			if m.settingsField == 4 {
				m.settingsColor = cycleColor(m.settingsColor, -1)
			} else {
				var cmd tea.Cmd
				m.settingsInputs[m.settingsField], cmd = m.settingsInputs[m.settingsField].Update(msg)
				return m, cmd
			}
		case "right":
			if m.settingsField == 4 {
				m.settingsColor = cycleColor(m.settingsColor, 1)
			} else {
				var cmd tea.Cmd
				m.settingsInputs[m.settingsField], cmd = m.settingsInputs[m.settingsField].Update(msg)
				return m, cmd
			}
		case "enter":
			srvGroup := strings.TrimSpace(m.settingsInputs[3].Value())
			srv := config.Server{
				Name:       strings.TrimSpace(m.settingsInputs[0].Value()),
				Host:       strings.TrimSpace(m.settingsInputs[1].Value()),
				ProjectDir: strings.TrimSpace(m.settingsInputs[2].Value()),
				Group:      srvGroup,
			}
			// Grouped servers have no per-server color; ungrouped keep it
			if srvGroup == "" {
				srv.Color = m.settingsColor
			}

			// Build temporary config for validation and save
			tmpServers := slices.Clone(m.config.Servers)
			if m.settingsEditing < 0 {
				tmpServers = append(tmpServers, srv)
			} else {
				tmpServers[m.settingsEditing] = srv
			}
			tmpGroups := slices.Clone(m.config.Groups)
			// Auto-create group if server references a new group name
			if srvGroup != "" {
				found := false
				for i, g := range tmpGroups {
					if g.Name == srvGroup {
						found = true
						// Apply settingsColor to the group
						tmpGroups[i].Color = m.settingsColor
						break
					}
				}
				if !found {
					tmpGroups = append(tmpGroups, config.Group{Name: srvGroup, Color: m.settingsColor})
				}
			}
			// Clean up orphaned groups
			tmpGroups = cleanOrphanedGroups(tmpGroups, tmpServers)
			tmpCfg := &config.Config{Groups: tmpGroups, Servers: tmpServers}
			if err := tmpCfg.Validate(); err != nil {
				m.settingsErr = err.Error()
				return m, nil
			}

			// Save first, only mutate live state on success
			if err := tmpCfg.Save(m.configPath); err != nil {
				m.settingsErr = fmt.Sprintf("save failed: %v", err)
				return m, nil
			}
			m.config.Groups = tmpGroups
			m.config.Servers = tmpServers
			m.servers = m.config.Servers
			m.serverEntries = buildServerEntries(m.servers)
			m.fixServerCursor()
			// Fix cursor for add
			if m.settingsEditing < 0 {
				m.settingsCursor = len(m.config.Servers) - 1
			}
			m.settingsErr = ""
			m.screen = screenSettingsList
			return m, nil
		default:
			if m.settingsField < 4 {
				var cmd tea.Cmd
				m.settingsInputs[m.settingsField], cmd = m.settingsInputs[m.settingsField].Update(msg)
				return m, cmd
			}
		}

	case screenProgress:
		switch key {
		case "ctrl+c":
			// Same three-state rule the q rewrite above reads: an open health
			// gate is escapable, a running pipeline is not. tryQuit runs the
			// rollback-prep cleanup on the main goroutine, which is exactly
			// what a hard quit mid-wait owes.
			if m.done || m.failed || m.waiting {
				return m.tryQuit()
			}
		case "enter":
			if m.waiting {
				// enter is the health gate's "skip the wait and carry on": it
				// stops polling, drops the (partial) verdicts and releases the
				// next batch. It exists because esc had to keep meaning "stop"
				// — see the esc case below.
				m.clearWaitState()
				return m, m.batchFinished()
			}
		case "esc":
			if m.waiting {
				// esc at the health gate STOPS. It never starts work.
				//
				// The gate is where a multi-project deploy spends most of its
				// wall clock (one DefaultWaitTimeout per batch), so it is where
				// a user who wants to abort is sitting — and esc is the abort
				// key everywhere else on this screen. Releasing the next batch
				// from it meant the universal abort key launched a whole
				// project's stop → rm → pull → create → start. `enter` above
				// carries that release instead.
				//
				// The stop is spelled the same way a failing gate is
				// (waitPhaseResolved): the batches behind this one say
				// "(skipped)" rather than sitting at ○, and m.failed gives the
				// screen a terminal state so the next esc navigates back. The
				// session bump discards a batchDoneMsg already on its way.
				m.clearWaitState()
				if m.batchIdx+1 < len(m.batches) {
					m.batchSession++
					m.markBatchesSkipped(m.batchIdx + 1)
					m.failed = true
					return m, nil
				}
				// Nothing left to stop: the last (or only) batch's gate is a
				// plain skip, exactly as it has always been. The operation
				// stays "done"; a second esc falls through to the back-nav
				// cleanup below.
				return m, nil
			}
			if m.done || m.failed {
				// Invalidate the update-availability cache for the current
				// project/server on a SUCCESSFUL operation that may have
				// changed image freshness. Deploy pulls a new image (so the
				// previous "update available" glyph is almost certainly
				// stale); Restart picks up a newer image when the user has
				// `pull_policy: always` in compose, and is harmless to
				// invalidate otherwise (worst case: one extra CheckUpdates
				// call). Skipping invalidation on `m.failed` keeps a stale
				// cache rather than spuriously clearing user-visible state
				// after a failed deploy. The key comes from
				// updatesCacheKey(), so the next maybeRefreshUpdatesCmd
				// misses, sees no in-flight fetch, and enqueues a fresh
				// refresh. This block runs
				// BEFORE the m.done/m.failed reset below — otherwise
				// reading m.done after clearing it would always evaluate
				// false and the invalidation would never fire.
				if m.updateCache != nil && (m.pendingOp == runner.Deploy || m.pendingOp == runner.Restart || m.pendingOp == runner.Rollback) {
					// A sequence touches one project per batch, and each keeps
					// its OWN cache entry, so the invalidation walks the batches
					// rather than the current key: grouped mode has no current
					// project, and a sequence runs projects the container screen
					// has since left.
					//
					// It is gated on the BATCH rather than on m.done, which only
					// the LAST batch sets. A sequence where batch 0 deployed and
					// batch 1 failed did change batch 0's image freshness, and
					// keying the whole invalidation off m.done left those glyphs
					// stale for the full 10-minute TTL.
					//
					// The CURRENT batch counts when its own PIPELINE ran to the
					// end — which is what pulled the images — not when the whole
					// operation succeeded. A mid-sequence batch whose health
					// GATE failed pulled its images all the same, so its glyphs
					// are just as stale; a batch that failed or was cancelled
					// mid-pipeline has an unreached step and keeps its cache,
					// which is the "a failed deploy must not clear user-visible
					// state" rule.
					last := m.batchIdx
					if !m.done && !m.currentBatchPipelineRan() {
						last = m.batchIdx - 1
					}
					for i := 0; i <= last && i < len(m.batches); i++ {
						delete(m.updateCache, m.projUpdatesCacheKey(m.batches[i].proj))
					}
				}
				m.screen = screenSelectContainers
				m.clearBatchSequence()
				m.unbindGroupedComposer()
				m.confirming = false
				m.steps = nil
				m.done = false
				m.failed = false
				m.eventCh = nil
				// The final batch's context is otherwise never cancelled:
				// batchDoneMsg cancels each batch as the next takes over
				// m.cancel, but the last one has no successor, so leaving the
				// screen is where it has to be released.
				if m.cancel != nil {
					m.cancel()
				}
				m.cancel = nil
				m.logContent = ""
				m.rollbackErr = ""
				m.rollbackSnapshot = nil
				m.rollbackTargets = nil
				m.rollbackProj = compose.Project{}
				// Invoke the rollback prep cleanup (override-file removal +
				// ExtraComposeFiles reset) NOW, on the main goroutine, AFTER the
				// wait phase — never goroutine-deferred (see the rollback cleanup
				// timing race rule: a concurrent reset would race the wait poll's
				// ContainerStatus read of ExtraComposeFiles). No-op for non-
				// rollback ops (cleanup is nil).
				m.runRollbackCleanup()
				// Clear any resolved-but-not-skipped wait verdicts as we leave
				// the progress screen (esc-skip already cleared them on the
				// prior press; this covers a natural resolution followed by a
				// single esc). Bumps waitSession to invalidate stragglers.
				m.clearWaitState()
				m.bumpFetchSessions()
				m.statsRequested = true
				m.refreshInFlight = true
				// Reset updateInFlight before calling maybeRefreshUpdatesCmd:
				// the session bump above invalidates any pending updatesMsg,
				// so the guard inside maybeRefreshUpdatesCmd must not refuse
				// to fire a fresh fetch just because a now-stale fetch is
				// still in flight.
				m.updateInFlight = false
				cmd := m.containerFetchBatch(false)
				return m, cmd
			}
			if m.cancel != nil {
				m.cancel()
			}
			// The cancelled batch is still going to close its channel, so the
			// pipelineDoneMsg it produces is already on its way. Bump the
			// sequence it names so it cannot advance to the next batch, and say
			// on screen that the remaining batches will not run.
			m.batchSession++
			m.markBatchesSkipped(m.batchIdx + 1)
			// Resolving the screen and stopping the sequence are two different
			// decisions, and the cancel must make BOTH. The session bump above
			// is what invalidates the in-flight pipelineDoneMsg — the one
			// message that used to set m.done — so relying on the runner to
			// emit a StatusFailed event instead leaves a window with
			// done == false && failed == false: esc re-cancels, q is a no-op
			// and ctrl+c falls through to the viewport, and the only way out of
			// the TUI is an external kill. The window opens whenever the last
			// step has already succeeded when esc lands.
			m.failed = true
		}
		var cmd tea.Cmd
		m.logViewport, cmd = m.logViewport.Update(msg)
		return m, cmd
	}

	return m, nil
}

func (m Model) handleStepEvent(event runner.StepEvent) (tea.Model, tea.Cmd) {
	// Resolve the event inside the CURRENT batch's step range. A global name
	// scan would land on the first batch's "Pulling" for every batch, because
	// runner.Steps returns the same five names each time.
	lo, hi := m.currentStepRange()
	for i := lo; i < hi; i++ {
		if m.steps[i].name == event.Step {
			m.steps[i].status = event.Status
			break
		}
	}

	if event.Status == runner.StatusFailed {
		m.failed = true
		// The sequence stops here, so the batches behind this one never run.
		// Their rows must say so rather than sit at ○, which reads as pending.
		m.markBatchesSkipped(m.batchIdx + 1)
		return m, nil
	}

	if event.Status == runner.StatusRunning {
		return m, tea.Batch(m.spinner.Tick, m.waitForEvent())
	}

	return m, m.waitForEvent()
}

// armOperation is the shared d/r/s body: it partitions the selection into
// batches and arms the confirmation prompt over them.
//
// The drilled screen keeps its own "select something first" contract. A
// project's whole service set is one keystroke away there (`a`), so an
// unselected `d` has always meant a mistake rather than "deploy everything",
// and the grouped view is no reason to reinterpret it. Grouped mode is where
// the empty-selection rule earns its keep: the cursor names a project, so `d`
// on a group header is the whole-project operation.
//
// A selection that spans projects is accepted: the progress screen runs one
// pipeline per batch, in screen order, and stops at the first failure.
func (m *Model) armOperation(op runner.Operation) {
	// One refusal, two reasons. Grouped mode reads only the partition (an empty
	// selection there means the cursor's whole group, so a partition of zero
	// means the cursor is on the unmanaged bucket or on no row at all). The
	// drilled screen keeps its long-standing "select something first" contract
	// on top of it: `a` is one keystroke away there, so an unselected `d` has
	// always meant a mistake rather than "deploy everything".
	batches := m.partitionSelection()
	if len(batches) == 0 || (!m.grouped && m.selectedCount() == 0) {
		m.warning = warnNoSelection
		m.fixSvcOffset()
		return
	}
	// Refuse the whole sequence when ANY batch has no compose directory behind
	// it, before the prompt is armed: a mid-sequence bind failure would stop the
	// sequence after the earlier batches had already stopped and recreated
	// containers, which is a worse place to learn about it.
	for _, b := range batches {
		if !m.operableProject(b.proj) {
			m.warning = warnNoComposeDir
			m.fixSvcOffset()
			return
		}
	}
	m.pendingOp = op
	m.confirming = true
	m.fixSvcOffset()
}

// currentStepRange returns the half-open [lo, hi) slice of m.steps that belongs
// to the batch now running. enterProgress always sets batchStepCount to
// len(runner.Steps(op)), which is never zero, so every progress screen has a
// range; a Model that reached this with a zero count was not built by it.
func (m Model) currentStepRange() (int, int) {
	lo := min(m.batchIdx*m.batchStepCount, len(m.steps))
	hi := min(lo+m.batchStepCount, len(m.steps))
	return lo, hi
}

// currentBatchPipelineRan reports whether the batch now running finished its
// whole step list successfully. It is what separates "the images were pulled"
// from "the operation succeeded": a mid-sequence batch that passed every step
// and then failed its health gate did change image freshness, so its update
// cache is stale even though m.done was never set. A batch with any step still
// unreached, running or failed did not, and keeps its cache.
func (m Model) currentBatchPipelineRan() bool {
	lo, hi := m.currentStepRange()
	if hi <= lo {
		return false
	}
	for i := lo; i < hi; i++ {
		if m.steps[i].status != runner.StatusDone {
			return false
		}
	}
	return true
}

// markBatchesSkipped marks every not-yet-started step from batch `from` onward
// as skipped. Only steps still at their zero status are touched, so a running
// or finished row keeps the verdict the pipeline gave it.
//
// A single-batch sequence never reaches the loop (from == len(batches)), which
// is what keeps its rendering byte-identical: an unreached step of the batch
// that FAILED stays ○, exactly as before.
func (m *Model) markBatchesSkipped(from int) {
	if from < 0 || from >= len(m.batches) {
		return
	}
	for i := from * m.batchStepCount; i < len(m.steps); i++ {
		if m.steps[i].status == "" {
			m.steps[i].status = statusSkipped
		}
	}
}

// clearBatchSequence drops the batch bookkeeping and invalidates any
// pipelineDoneMsg still in flight. Every departure from screenProgress calls
// it, so a sequence can never outlive the screen that ran it.
func (m *Model) clearBatchSequence() {
	m.batches = nil
	m.batchIdx = 0
	m.batchStepCount = 0
	m.opContainers = nil
	m.batchSession++
}

// enterProgress opens the progress screen over a batch sequence and launches
// the first batch. The step rows for EVERY batch are built up front, so the
// screen shows the whole plan from the start instead of growing a project at a
// time; only the labels carry the project prefix, and only when there is more
// than one batch, which keeps a single-project run byte-identical to what it
// has always drawn.
func (m *Model) enterProgress(batches []opBatch) (tea.Model, tea.Cmd) {
	op := m.pendingOp
	m.screen = screenProgress
	m.rollbackErr = ""
	// A new sequence starts from a clean verdict. The esc-from-progress
	// departure already resets both, so this is defence in depth — but it is
	// the cheap half of the stale-stepEventMsg fix: a Model that reached here
	// carrying failed = true would render "q back" over a live pipeline and
	// make pipelineDoneMsg return early, so no batch past the first would run.
	m.done = false
	m.failed = false
	// Leaving screenSelectContainers for an operation: search is ephemeral.
	m.clearSearch()

	m.batches = batches
	m.batchIdx = 0

	stepNames := runner.Steps(op)
	m.batchStepCount = len(stepNames)
	m.steps = make([]stepState, 0, len(stepNames)*len(batches))
	for _, b := range batches {
		for _, name := range stepNames {
			label := name
			if len(batches) > 1 {
				// Only a sequence needs the project prefix, which is what keeps
				// a single-project run drawing exactly what it always drew.
				label = b.proj.Name + ": " + name
			}
			m.steps = append(m.steps, stepState{name: name, label: label})
		}
	}

	vpHeight := m.height - len(m.steps) - 8
	if vpHeight < 3 {
		vpHeight = 3
	}
	w := m.width - 4
	if w < 10 {
		w = 40
	}
	m.logViewport = viewport.New(w, vpHeight)

	// Hoisted out of the return statement: startBatch mutates the receiver, and
	// the evaluation order of a return's operands is unspecified.
	cmd := m.startBatch()
	return *m, cmd
}

// startBatch launches the batch at m.batchIdx. Each batch gets its OWN events
// channel, because runner.Run closes the channel it is given — sharing one
// would close it after the first batch and report the whole sequence done.
func (m *Model) startBatch() tea.Cmd {
	if m.batchIdx < 0 || m.batchIdx >= len(m.batches) {
		return nil
	}
	b := m.batches[m.batchIdx]
	op := m.pendingOp

	// Rollback keeps the composer bound at R-press: the snapshot fetch already
	// needed one, and the prep validated the captured targets against it. Every
	// other op binds the batch's project here, which is what lets the sequence
	// walk from one project to the next. bindProjComposer is a no-op in drilled
	// mode, where the screen owns its composer.
	//
	// The one exception is a Rollback that LOST its composer between the R
	// press and the confirm: U, and every l/x/i refusal, unbind grouped mode's
	// action-time composer while the snapshot read is still in flight. Rebind
	// from the batch's own project — which IS m.rollbackProj, captured at
	// R-press, so nothing can have drifted — rather than let the prep fail with
	// "rollback is not supported for this connection", which names the wrong
	// cause entirely.
	if (op != runner.Rollback || m.composer == nil) && !m.bindProjComposer(b.proj) {
		m.failed = true
		m.markBatchesSkipped(m.batchIdx)
		return nil
	}

	ctx, cancel := context.WithCancel(context.Background())
	m.cancel = cancel

	events := make(chan runner.StepEvent, 20)
	m.eventCh = events

	logW := m.logWriter
	if logW == nil {
		logW = io.Discard
	}

	// Remember this batch's target set so pipelineDoneMsg can seed the
	// health-wait reducer without re-deriving it (Rollback in particular does
	// not use the container-screen selection).
	m.opContainers = b.services

	if op == runner.Rollback {
		// Rollback prep (pull missing blobs, generate the override, set
		// ExtraComposeFiles) MUST run before runner.Run. It runs off the UI
		// thread as prepareRollbackCmd, which launches the pipeline goroutine
		// ITSELF only after a successful prep. Do NOT return waitForEvent here:
		// nothing writes to `events` until prep succeeds, so consuming events
		// starts on the rollbackPreppedMsg success path instead.
		return tea.Batch(m.spinner.Tick, m.prepareRollbackCmd(ctx, b.services, logW, events))
	}

	// For a Deploy, snapshot the currently-running image digests FIRST — inside
	// the same goroutine, before runner.Run touches anything (pre-Stop ordering)
	// — so `cdeploy rollback` / the TUI `R` key can restore them. The snapshot
	// is per BATCH: each project keeps its own state file, so a two-project
	// deploy records two. Best-effort: warnings go to the op log writer and
	// never block the pipeline. Composers without the capability (test mocks)
	// skip it entirely. Values are captured into locals so the goroutine never
	// races the returning *Model.
	composer := m.composer
	containers := b.services
	go func() {
		if op == runner.Deploy {
			if s, ok := composer.(Snapshotter); ok {
				recordDeploySnapshot(ctx, s, containers, logW)
			}
		}
		runner.Run(ctx, composer, op, containers, logW, events)
	}()

	return tea.Batch(m.spinner.Tick, m.waitForEvent())
}

// fetchRollbackSnapshot returns a Cmd that reads the host-side deploy snapshot
// and delivers it as a rollbackSnapshotMsg tagged with the current fetch
// session. The read hits the disk (local) or SSH (remote), so it runs off the UI
// thread. The `R` handler asserts RollbackPreparer before calling; the nil guard
// here keeps the helper total for any future caller.
func (m Model) fetchRollbackSnapshot() tea.Cmd {
	p, ok := m.composer.(RollbackPreparer)
	if !ok {
		return nil
	}
	composer := m.composer
	ctx := m.ctx
	session := m.rollbackFetchSession
	return func() tea.Msg {
		snap, err := p.ReadSnapshot(ctx)
		if err != nil {
			return rollbackSnapshotMsg{err: err, session: session}
		}
		// No snapshot to restore — the handler shows the warning; skip the
		// live-service fetch (nothing to intersect), matching the CLI ordering
		// which refuses on a missing snapshot before calling ListServices.
		if snap == nil || len(snap.Services) == 0 {
			return rollbackSnapshotMsg{snap: snap, session: session}
		}
		// Fetch the CURRENT compose service set so the handler can drop any
		// selected target that has since been removed from the compose file
		// (mirrors the CLI filterLiveTargets — a stale snapshot entry must not
		// resurrect a removed service as an image-only override). Runs in the same
		// off-UI goroutine as ReadSnapshot; a ListServices failure fails closed via
		// the shared err path (the handler shows "rollback unavailable: ...").
		live, err := composer.ListServices(ctx)
		if err != nil {
			return rollbackSnapshotMsg{err: fmt.Errorf("listing current compose services: %w", err), session: session}
		}
		return rollbackSnapshotMsg{snap: snap, live: live, session: session}
	}
}

// prepareRollbackCmd runs the rollback prep off the UI thread: it asserts the
// RollbackPreparer capability, calls PrepareRollback with the fetched snapshot
// entries (which sets ExtraComposeFiles), and — ONLY on success — launches the
// Rollback pipeline goroutine. Reading ExtraComposeFiles in runner.Run is
// race-free: the `go` statement happens-after PrepareRollback's write. The
// returned rollbackPreppedMsg carries the cleanup (stored on the Model, invoked
// on leaving screenProgress) or the prep error (op marked failed). ctx is the
// cancelable pipeline context so an esc-cancel aborts an in-flight pull.
//
// The batch index and the batch session are captured HERE, at dispatch, in the
// same way waitForEvent captures them — see rollbackPreppedMsg for what an
// unidentified answer does to the operation that superseded it.
func (m Model) prepareRollbackCmd(ctx context.Context, containers []string, logW io.Writer, events chan runner.StepEvent) tea.Cmd {
	composer := m.composer
	snap := m.rollbackSnapshot
	idx := m.batchIdx
	session := m.batchSession
	return func() tea.Msg {
		p, ok := composer.(RollbackPreparer)
		if !ok {
			return rollbackPreppedMsg{err: fmt.Errorf("rollback is not supported for this connection"), batchIdx: idx, session: session}
		}
		var entries map[string]compose.SnapshotEntry
		if snap != nil {
			entries = snap.Services
		}
		cleanup, err := p.PrepareRollback(ctx, entries, containers, logW)
		if err != nil {
			return rollbackPreppedMsg{err: err, batchIdx: idx, session: session}
		}
		go runner.Run(ctx, composer, runner.Rollback, containers, logW, events)
		return rollbackPreppedMsg{cleanup: cleanup, batchIdx: idx, session: session}
	}
}

// rollbackAgeSuffix formats a compact " to snapshot (3h ago)" hint for the
// rollback confirm prompt using the NEWEST recorded_at among the target services
// (merge keeps per-service ages, so the newest is the most representative "last
// deploy"). Returns "" when no snapshot/age is available so the prompt degrades
// to the plain service list.
func (m Model) rollbackAgeSuffix(targets []string) string {
	if m.rollbackSnapshot == nil {
		return ""
	}
	var newest time.Time
	for _, svc := range targets {
		entry, ok := m.rollbackSnapshot.Services[svc]
		if !ok {
			continue
		}
		if t, err := time.Parse(time.RFC3339, entry.RecordedAt); err == nil && t.After(newest) {
			newest = t
		}
	}
	if newest.IsZero() {
		return ""
	}
	return " to snapshot (" + humanizeAge(time.Since(newest)) + ")"
}

// humanizeAge renders a duration as a compact relative age (e.g. "3h ago",
// "2d ago", "moments ago"). Three callers share it: rollbackAgeSuffix, the
// inspect screen's (checked Nm ago) suffix (formatUpdateVerdict) and its build
// dates (formatTimeWithAge). Week and month tiers are deliberately absent —
// "47d ago" carries more information than "1mo ago" when the reader is choosing
// a rollback target.
func humanizeAge(d time.Duration) string {
	switch {
	case d < time.Minute:
		return "moments ago"
	case d < time.Hour:
		return fmt.Sprintf("%dm ago", int(d.Minutes()))
	case d < 24*time.Hour:
		return fmt.Sprintf("%dh ago", int(d.Hours()))
	default:
		return fmt.Sprintf("%dd ago", int(d.Hours()/24))
	}
}

// recordDeploySnapshot captures the currently-running image digests for the
// targeted services and merge-writes them to the host state file. Strictly
// best-effort (mirrors cmd.recordSnapshot): a capture error, per-service
// warnings, and a write failure are all surfaced to the op log writer without
// ever aborting — a snapshot problem must never block the deploy that follows.
func recordDeploySnapshot(ctx context.Context, s Snapshotter, services []string, warn io.Writer) {
	res, err := s.SnapshotServices(ctx, services)
	if err != nil {
		fmt.Fprintf(warn, "Warning: rollback snapshot skipped: %v\n", err)
		return
	}
	for _, msg := range res.Warnings {
		fmt.Fprintf(warn, "Warning: rollback snapshot: %s\n", msg)
	}
	if err := s.WriteSnapshot(ctx, res.Snapshot); err != nil {
		fmt.Fprintf(warn, "Warning: failed to write rollback snapshot: %v (deploy continues)\n", err)
	}
}

// waitForEvent returns a Cmd that waits for the next StepEvent. The channel
// close is the batch's done signal, so the message it produces carries the
// batch identity captured HERE — the Model may have moved on by the time the
// read completes.
func (m Model) waitForEvent() tea.Cmd {
	ch := m.eventCh
	idx := m.batchIdx
	session := m.batchSession
	return func() tea.Msg {
		event, ok := <-ch
		if !ok {
			return pipelineDoneMsg{batchIdx: idx, session: session}
		}
		return stepEventMsg{event: event, batchIdx: idx, session: session}
	}
}

// startWaitPhase arms the health gate for the batch whose pipeline just
// finished. Every batch of a sequence runs its own, against its own composer:
// batch i must be healthy before batch i+1 touches anything, which is what
// makes a two-project deploy stop at the project that came up broken.
//
// The target set is the batch's own service slice, in BARE form — qualified
// keys never reach the reducer. An EMPTY slice is the runner's "all services",
// which the reducer cannot evaluate, so it is resolved:
//   - drilled mode falls back to the ONE group it holds, this project's own
//     service list;
//   - grouped mode must NOT, because its rows are host-wide — seeding one
//     project's composer with another project's services is a guaranteed
//     timeout — so it asks the batch's composer via ListServices.
func (m *Model) startWaitPhase() tea.Cmd {
	targets := m.opContainers
	if len(targets) == 0 && !m.grouped {
		targets = m.drilledServices()
	}
	if len(targets) == 0 && m.composer == nil {
		return m.batchFinished() // nothing to wait on, and nothing to ask
	}
	m.waiting = true
	m.waitSession++
	m.waitDeadline = time.Now().Add(runner.DefaultWaitTimeout)
	if len(targets) == 0 {
		// The reducer stays empty until waitTargetsMsg names the services; the
		// screen shows the "Waiting for health" header with no rows meanwhile.
		m.waitState = runner.WaitState{}
		return m.resolveWaitTargets()
	}
	m.waitState = runner.NewWaitState(targets)
	return m.pollWaitStatus()
}

// waitPhaseResolved decides what a finished health gate means for the sequence.
// A passing gate releases the next batch; a failing one stops the sequence
// exactly as a failed pipeline step does, so the batches behind it say
// "(skipped)" rather than sitting at ○.
//
// The LAST batch takes neither branch: its verdicts simply stay on screen, with
// m.done already set, which is what the single-project screen has always drawn
// — a failed wait there is a red verdict list plus the rollback hint, not a
// failed operation.
func (m *Model) waitPhaseResolved() tea.Cmd {
	if m.batchIdx+1 >= len(m.batches) {
		return nil
	}
	if m.waitFailed() {
		m.failed = true
		m.markBatchesSkipped(m.batchIdx + 1)
		return nil
	}
	return m.batchFinished()
}

// midSequence reports whether another batch is still to come after the current
// one. It is the single predicate behind the health gate's two-outcome key
// table and its footer: with nothing left to release, esc and enter both simply
// end the wait, and advertising a choice there would be noise.
func (m Model) midSequence() bool {
	return m.batchIdx+1 < len(m.batches)
}

// batchFinished ends the batch at m.batchIdx and returns the Cmd that releases
// its successor. The last batch has nothing left to release, so it returns nil
// — that bound is the ONE place the "is there another batch" question is asked
// on this path.
//
// The message identity is captured HERE, not read in the handler: an esc-cancel
// between the dispatch and the delivery bumps batchSession, and that is exactly
// what the gate must see.
func (m Model) batchFinished() tea.Cmd {
	if m.batchIdx+1 >= len(m.batches) {
		return nil
	}
	idx, session := m.batchIdx, m.batchSession
	return func() tea.Msg {
		return batchDoneMsg{batchIdx: idx, session: session}
	}
}

// resolveWaitTargets returns a Cmd that names a whole-project batch's services
// via ListServices, so the wait reducer has a target set to seed from. Bounded
// by the same wall-clock deadline the polls use, for the same reason: a hung
// daemon must not leave the sequence waiting forever.
func (m Model) resolveWaitTargets() tea.Cmd {
	c := m.composer
	ctx := m.ctx
	deadline := m.waitDeadline
	session := m.waitSession
	return func() tea.Msg {
		listCtx, cancel := context.WithDeadline(ctx, deadline)
		defer cancel()
		svcs, err := c.ListServices(listCtx)
		return waitTargetsMsg{targets: svcs, err: err, session: session}
	}
}

// pollWaitStatus returns a Cmd that fetches one ContainerStatus snapshot and
// delivers it as a waitStatusMsg tagged with the current wait session. It has no
// delay of its own — the poll cadence comes from waitTick between polls.
//
// Each poll is bounded by a context derived from m.waitDeadline (the same wall
// clock the countdown uses), NOT the raw m.ctx: a HUNG Docker daemon or a stalled
// SSH status call would otherwise never return a waitStatusMsg, so the reducer's
// timeout sweep would never run and the progress screen would wait indefinitely.
// With the deadline bound, a hung poll returns a deadline error at ~m.waitDeadline
// and the waitStatusMsg error path (elapsed >= timeout → sweepWaitTimeout) resolves
// the wait as timed out. This mirrors the CLI driver's wait-scoped context (C5/C7).
func (m Model) pollWaitStatus() tea.Cmd {
	ctx := m.ctx
	deadline := m.waitDeadline
	c := m.composer
	session := m.waitSession
	return func() tea.Msg {
		pollCtx, cancel := context.WithDeadline(ctx, deadline)
		defer cancel()
		status, err := c.ContainerStatus(pollCtx)
		return waitStatusMsg{status: status, err: err, session: session}
	}
}

// waitTick returns a Cmd that fires a waitTickMsg after runner.DefaultWaitPoll,
// spacing successive health polls. The session is captured so a tick outliving
// its wait (esc-skip / departure bumped waitSession) is dropped by the handler.
// Tests install waitTickOverride to avoid leaving a real timer goroutine behind.
func (m Model) waitTick() tea.Cmd {
	if m.waitTickOverride != nil {
		return m.waitTickOverride()
	}
	session := m.waitSession
	return tea.Tick(runner.DefaultWaitPoll, func(time.Time) tea.Msg {
		return waitTickMsg{session: session}
	})
}

// clearWaitState resets the health-wait sub-state and bumps waitSession so any
// in-flight poll/tick is invalidated. Called at every departure site and on
// esc-skip. Idempotent — safe to call when no wait is active (it just re-bumps
// the session over already-zero fields).
// It does NOT clear opContainers: that is the BATCH's resolved target set, not
// wait state, and viewProgress's grouped title reads it. Clearing it here made
// an esc-skipped gate re-title a named-service operation "all services".
// clearBatchSequence owns it, at the progress departure.
func (m *Model) clearWaitState() {
	m.waiting = false
	m.waitState = runner.WaitState{}
	m.waitDeadline = time.Time{}
	m.waitSession++
}

// waitElapsed returns the time since the wait began, derived from the deadline
// and the fixed default timeout the TUI always uses (no --wait-timeout in the
// TUI). Fed to EvaluateWait, which owns the grace and timeout rules.
func (m Model) waitElapsed() time.Duration {
	return runner.DefaultWaitTimeout - time.Until(m.waitDeadline)
}

// waitResolved reports whether a wait ran to completion (verdicts present but no
// longer actively polling). Distinct from esc-skip, which clears waitState.
func (m Model) waitResolved() bool {
	return !m.waiting && len(m.waitState.Services) > 0
}

// waitFailed reports whether any targeted service holds a non-passing verdict.
// At resolution no verdict is still pending (the timeout sweep converts pending
// → timed out), so this is an accurate pass/fail signal once waitResolved().
func (m Model) waitFailed() bool {
	for _, svc := range m.waitState.Services {
		if !m.waitState.Verdicts[svc].OK() {
			return true
		}
	}
	return false
}

// sweepWaitTimeout marks every still-pending service as timed out. Used on the
// poll-error path once the deadline passes, so a persistent ContainerStatus
// failure resolves the wait instead of hanging (EvaluateWait can't run without
// a trustworthy status map).
func (m *Model) sweepWaitTimeout() {
	for _, svc := range m.waitState.Services {
		if !m.waitState.Verdicts[svc].Terminal() {
			m.waitState.Verdicts[svc] = runner.VerdictTimedOut
		}
	}
}

// waitVerdictStyle picks the lipgloss style for a verdict: green pass, yellow
// pending, red fail.
func waitVerdictStyle(v runner.WaitVerdict) lipgloss.Style {
	switch {
	case v.OK():
		return waitPassStyle
	case v == runner.VerdictPending:
		return waitPendingStyle
	default:
		return waitFailStyle
	}
}

func (m *Model) enterConfig() (tea.Model, tea.Cmd) {
	m.configSession++
	m.configContent = nil
	m.configResolved = nil
	m.configShowRes = false
	m.configErr = nil
	m.configValid = nil
	m.configValidMsg = ""

	vpHeight := m.height - 6
	if vpHeight < 3 {
		vpHeight = 3
	}
	w := m.width - 4
	if w < 10 {
		w = 40
	}
	m.configViewport = viewport.New(w, vpHeight)

	m.screen = screenConfig
	// Leaving screenSelectContainers for the config screen: search is ephemeral.
	m.clearSearch()
	return *m, m.fetchConfigFile()
}

// inspectViewportSize is the one home for the inspect pane's chrome budget, so
// enterInspect and the WindowSizeMsg branch cannot drift apart. The height uses
// the config sizing (-6), NOT the logs -7, which reserves a row for the log bar
// the inspect screen does not have. Both floors are load-bearing: an unguarded
// width goes negative on a very narrow pane, and buildInspectSummary would then
// wrap to its 80-column fallback for a viewport that renders nothing.
func inspectViewportSize(width, height int) (int, int) {
	w := width - 4
	if w < 10 {
		w = 40
	}
	h := height - 6
	if h < 3 {
		h = 3
	}
	return w, h
}

// enterInspect opens the read-only inspect screen for the service under the
// cursor. Modelled on enterConfig: bump the session, reset every inspect field,
// size the viewport, then return the fetch command.
func (m *Model) enterInspect() (tea.Model, tea.Cmd) {
	svc, ok := m.cursorService()
	if !ok {
		return *m, nil
	}
	m.inspectSession++
	m.inspectService = svc
	m.inspectRaw = nil
	m.inspectSummary = ""
	m.inspectShowRaw = false
	m.inspectErr = nil
	m.inspectImageCreated = time.Time{}

	w, vpHeight := inspectViewportSize(m.width, m.height)
	m.inspectViewport = viewport.New(w, vpHeight)
	// Raw mode is the escape hatch, and real `docker inspect` output carries
	// lines hundreds of columns wide (a LowerDir list, a JSON-escaped probe
	// Output). The viewport hard-cuts at its width with no wrap, so without a
	// horizontal step left/right are inert and everything past the edge is
	// unreachable. 4 is the step enterLogs uses when wrap is off. An offset
	// left behind by a sideways scroll would blank the wrapped summary, so
	// setInspectContent resets it on every buffer change.
	m.inspectViewport.SetHorizontalStep(4)

	m.screen = screenInspect
	// Leaving screenSelectContainers for the inspect screen: search is ephemeral.
	m.clearSearch()
	return *m, m.fetchInspect()
}

func (m *Model) enterExec() (tea.Model, tea.Cmd) {
	// Every refusal below leaves the user on the grouped screen, so each one
	// drops the composer x bound at press time — the success path keeps it
	// until execDoneMsg, which unbinds there.
	//
	// A refusal is also a prompt CLOSE that stays on the container screen, so
	// it owes the same two things the esc branch does: takeSvcReload() settles
	// a drilled reload the armed prompt dropped (containerFetchBatch, the other
	// consumer, is only reached by LEAVING the screen — which a refusal does
	// not do, so the flag would sit set until some later prompt closed), and
	// fixSvcOffset() re-clamps for the footer row the closing prompt frees.
	refuse := func() (tea.Model, tea.Cmd) {
		m.confirming = false
		m.pendingExec = false
		m.unbindGroupedComposer()
		cmd := m.takeSvcReload()
		m.fixSvcOffset()
		return *m, cmd
	}
	ep, ok := m.composer.(ExecProvider)
	if !ok {
		return refuse()
	}
	service, ok := m.cursorService()
	if !ok {
		return refuse()
	}
	cmd, err := ep.ExecCommand(m.ctx, service, nil)
	if err != nil {
		m.warning = fmt.Sprintf("exec failed: %v", err)
		return refuse()
	}
	// Leaving screenSelectContainers to exec into a container: search is
	// ephemeral. Cleared only on the success path (the early-return failure
	// paths above keep the user on the container screen).
	m.clearSearch()
	return *m, tea.ExecProcess(cmd, func(err error) tea.Msg {
		return execDoneMsg{err: err}
	})
}

func (m Model) fetchConfigFile() tea.Cmd {
	cp, ok := m.composer.(ConfigProvider)
	if !ok {
		return nil
	}
	ctx := m.ctx
	session := m.configSession
	return func() tea.Msg {
		data, err := cp.ConfigFile(ctx)
		return configFileMsg{data: data, err: err, session: session}
	}
}

func (m Model) fetchConfigResolved() tea.Cmd {
	cp, ok := m.composer.(ConfigProvider)
	if !ok {
		return nil
	}
	ctx := m.ctx
	session := m.configSession
	return func() tea.Msg {
		data, err := cp.ConfigResolved(ctx)
		return configResolvedMsg{data: data, err: err, session: session}
	}
}

// rebuildInspectSummary re-parses the cached raw bytes and re-renders the
// curated summary at the viewport's current width. A parse failure is surfaced
// in the error slot and leaves the summary empty — the raw bytes are still
// intact, so the `r` toggle remains a working escape hatch.
func (m *Model) rebuildInspectSummary() {
	if len(m.inspectRaw) == 0 {
		m.inspectSummary = ""
		return
	}
	doc, err := compose.ParseInspect(m.inspectRaw)
	if err != nil {
		m.inspectErr = err
		m.inspectSummary = ""
		// The mode is NOT forced here. The fetch handler switches to raw once,
		// on the transition into the error state; this function also runs on
		// every resize, and forcing it there would undo the user's `r`.
		return
	}
	m.inspectErr = nil
	// Not in the container document: probed by the same fetch, so it is merged
	// back on every re-parse or the resize and redraw paths drop the row.
	doc.ImageCreated = m.inspectImageCreated
	m.inspectSummary = buildInspectSummary(doc, m.inspectViewport.Width, m.currentUpdateInfo())
}

// currentUpdateInfo reads the update rows' inputs out of the "⇧" cache for the
// service the inspect screen is showing. It is the SINGLE place that lookup
// happens: every render path (the fetch, a resize, an updatesMsg landing on the
// screen) goes through rebuildInspectSummary, so three copies cannot drift.
//
// The raw map read is deliberate, not the TTL-checked updatesCacheLookup: the
// glyph itself is drawn from m.svcStatus, which keeps the last verdict until a
// refresh replaces it, so an entry aging past its TTL must not blank these rows
// either. The (checked Nm ago) suffix is what tells the user how old it is.
//
// An errored entry yields the zero value — a non-nil CheckUpdates error makes
// the whole verdict map untrusted, so there is nothing here worth drawing.
func (m Model) currentUpdateInfo() inspectUpdateInfo {
	upd := inspectUpdateInfo{now: time.Now()}
	entry, ok := m.updateCache[m.inspectUpdateKey()]
	if !ok || entry.err {
		return upd
	}
	upd.checkedAt = entry.fetchedAt
	if verdict, ok := entry.results[m.inspectService]; ok {
		upd.verdict = &verdict
	}
	// An absent key gives the zero UpdateDetail, which is the "unknown"
	// contract that type already documents — every field is checked on its own
	// by the renderer, so absent and zero draw the same nothing.
	upd.detail = entry.details[m.inspectService]
	// The memo answers when no batch has reported. Its own predicate is the
	// gate, so a reply an updatesMsg superseded mid-visit does not paint; the
	// fallback is STRUCT-level, so the two sources never blend inside one value.
	if upd.detail == (compose.UpdateDetail{}) &&
		m.inspectMemo.answers(m.inspectUpdateKey(), m.inspectService, entry.fetchedAt) {
		upd.detail = m.inspectMemo.detail
	}
	return upd
}

// inspectUpdateKey names the cache entry the inspect screen's update rows come
// from. Drilled mode has one context and one key. Grouped mode has neither: its
// project identity is empty, so updatesCacheKey would resolve to "|<server>" and
// read whichever entry happens to sit there — so the key is taken from the group
// that owns the CURSOR row, which is the row `i` was pressed on.
//
// The cursor cannot move while the inspect screen is up, so reading it here is
// equivalent to capturing it at entry, without a Model field that every
// departure site would have to remember to clear.
func (m Model) inspectUpdateKey() string {
	if m.grouped {
		if g, ok := m.cursorGroup(); ok {
			return m.projUpdatesCacheKey(g.proj)
		}
	}
	return m.updatesCacheKey()
}

// redrawInspectFromCache redraws the inspect summary from the "⇧" cache when
// that screen is up, so the IMAGE update rows can arrive (or leave) without a
// re-entry. A no-op on every other screen, and before the inspect fetch lands.
//
// The viewport write is skipped in RAW mode: the raw buffer is untouched by
// update details, so setInspectContent would change nothing except reset the
// horizontal offset — snapping a user who scrolled sideways through the long
// JSON lines back to column 0 at an arbitrary moment. The summary is still
// rebuilt, so a later `r` back to it shows the new rows.
func (m *Model) redrawInspectFromCache() {
	if m.screen != screenInspect {
		return
	}
	m.rebuildInspectSummary()
	if !m.inspectShowRaw {
		m.setInspectContent()
	}
}

// clearInspect resets every inspect field on departure. The session is NOT
// bumped here — enterInspect bumps it on the way in, which is what invalidates
// an in-flight fetch; the handler's screen check already discards one that
// lands after this.
func (m *Model) clearInspect() {
	m.inspectService = ""
	m.inspectRaw = nil
	m.inspectSummary = ""
	m.inspectShowRaw = false
	m.inspectViewport = viewport.Model{}
	m.inspectErr = nil
	m.inspectImageCreated = time.Time{}
}

// setInspectContent is the single SetContent chokepoint for the inspect
// viewport, so the mode toggle, the fetch handler and the resize branch cannot
// disagree about which buffer is on screen.
func (m *Model) setInspectContent() {
	if m.inspectShowRaw {
		// The raw bytes are filtered, not rewritten: docker's JSON escapes only
		// the C0 block, so DEL and the C1 escape introducers still arrive raw.
		// See sanitizeInspectRaw.
		m.inspectViewport.SetContent(sanitizeInspectRaw(m.inspectRaw))
	} else {
		m.inspectViewport.SetContent(m.inspectSummary)
	}
	// The horizontal offset is reset with every buffer change, and that is
	// load-bearing: SetContent keeps xOffset and GotoTop resets only YOffset,
	// so a sideways scroll through the raw JSON would survive the `r` toggle.
	// The summary is wrapped to the pane, so its longestLineWidth never exceeds
	// the width — visibleLines() would then cut EVERY line at
	// [xOffset, xOffset+width] and render a blank screen with no key that
	// recovers it except an undocumented left. The raw path resets for the
	// same reason on a resize that widens the pane past the longest line.
	m.inspectViewport.SetXOffset(0)
}

// inspectToggleAvailable reports whether the buffer `r` would switch TO holds
// anything. A failed FETCH leaves neither buffer; a failed PARSE leaves the raw
// bytes but no summary. Both the key handler and viewInspect's footer read this
// one predicate, so the screen can never advertise a toggle it then refuses.
func (m Model) inspectToggleAvailable() bool {
	if m.inspectShowRaw {
		return m.inspectSummary != ""
	}
	return len(m.inspectRaw) > 0
}

// fetchInspect runs `docker inspect` for the service being inspected. The
// returned inspectDataMsg carries the session live when the command was built,
// so a response that lands after a departure is dropped by the handler.
func (m Model) fetchInspect() tea.Cmd {
	ins, ok := m.composer.(Inspector)
	if !ok {
		return nil
	}
	prober, _ := m.composer.(ImageInspector)
	ctx := m.ctx
	service := m.inspectService
	session := m.inspectSession
	return func() tea.Msg {
		data, err := ins.Inspect(ctx, service)
		if err != nil {
			return inspectDataMsg{err: err, session: session}
		}
		return inspectDataMsg{
			data:         data,
			imageCreated: probeImageCreated(ctx, prober, data),
			session:      session,
		}
	}
}

// fetchInspectDetail resolves the update rows for the ONE service the inspect
// screen is showing.
//
// It NEVER writes entry.details: refillUpdateDetailsCmd reads a non-nil map as
// "a batch reported", so one service written there strands every other updated
// service of that entry for its full TTL. detailsInFlight is left alone for the
// same reason — it bounds the BATCH phase.
func (m Model) fetchInspectDetail() tea.Cmd {
	if m.inspectService == "" {
		return nil
	}
	d, ok := m.composer.(UpdateDetailer)
	if !ok {
		return nil
	}
	key := m.inspectUpdateKey()
	entry, ok := m.updateCache[key]
	if !ok || entry.err {
		return nil
	}
	if !entry.results[m.inspectService] || entry.details != nil {
		return nil
	}
	svc := m.inspectService
	session := m.inspectSession
	// Replayed, so a repeat visit inside one cache entry costs no round-trip.
	if memo := m.inspectMemo; memo.answers(key, svc, entry.fetchedAt) {
		return func() tea.Msg {
			return inspectDetailMsg{detail: memo.detail, forKey: memo.key, forEntry: memo.entry, session: session}
		}
	}
	ctx := m.ctx
	fetchedAt := entry.fetchedAt
	return func() tea.Msg {
		fetchCtx, cancel := context.WithTimeout(ctx, updateDetailsTimeout)
		defer cancel()
		// Discarded for updateDetailsCmd's reason: a 429 while annotating the
		// signal must not degrade the signal. The rows are simply omitted.
		details, _ := d.UpdateDetails(fetchCtx, []string{svc})
		return inspectDetailMsg{detail: details[svc], forKey: key, forEntry: fetchedAt, session: session}
	}
}

// probeImageCreated resolves the build date of the image the inspected
// container runs. Every failure yields the zero time and is DISCARDED, so the
// `built` row is omitted and the rest of the document still renders.
func probeImageCreated(ctx context.Context, prober ImageInspector, raw []byte) time.Time {
	if prober == nil {
		return time.Time{}
	}
	doc, err := compose.ParseInspect(raw)
	if err != nil {
		return time.Time{}
	}
	ref := doc.ImageRef()
	if ref == "" {
		return time.Time{}
	}
	created, err := prober.ImageCreated(ctx, ref)
	if err != nil {
		return time.Time{}
	}
	return created
}

func (m Model) fetchConfigValidate() tea.Cmd {
	cp, ok := m.composer.(ConfigProvider)
	if !ok {
		return nil
	}
	ctx := m.ctx
	session := m.configSession
	return func() tea.Msg {
		err := cp.ValidateConfig(ctx)
		return configValidateMsg{err: err, session: session}
	}
}

func (m *Model) enterLogs() (tea.Model, tea.Cmd) {
	service, ok := m.cursorService()
	if !ok {
		return *m, nil
	}
	m.logsService = service
	m.logsDone = false
	m.logsErr = nil
	m.logsSession++
	m.logsWrap = true
	m.logsPretty = false
	m.logsRawLines = nil
	m.logsPartial = ""
	m.logsScanned = 0
	m.logsFormatted = ""
	m.logFilterShown = 0
	m.logsErrLine = ""
	m.clearLogFilter()
	m.clearLogSearch()

	// -7 (not -6): one row is reserved below the viewport for the log bar line
	// (blank when idle). The two config sites keep -6 — do NOT unify these.
	vpHeight := m.height - 7
	if vpHeight < 3 {
		vpHeight = 3
	}
	w := m.width - 4
	if w < 10 {
		w = 40
	}
	m.logsViewport = viewport.New(w, vpHeight)
	// Wrap is on by default, so disable horizontal scrolling
	m.logsViewport.SetHorizontalStep(0)

	ctx, cancel := context.WithCancel(m.ctx)
	m.logsCancel = cancel

	pr, pw := io.Pipe()
	m.logsPipeR = pr

	composer := m.composer
	go func() {
		err := composer.Logs(ctx, service, true, 50, pw)
		pw.CloseWithError(err)
	}()

	m.screen = screenLogs
	// Leaving screenSelectContainers for the log viewer: search is ephemeral.
	m.clearSearch()
	return *m, m.readLogChunk()
}

// appendRawChunk splits streamed bytes into complete logical lines — appending
// them to logsRawLines — and retains any trailing bytes with no newline yet in
// logsPartial until a later chunk completes them. Splitting on '\n' only (a
// trailing '\r' stays on the line) preserves the pre-refactor line semantics.
func (m *Model) appendRawChunk(data []byte) {
	s := m.logsPartial + string(data)
	for {
		idx := strings.IndexByte(s, '\n')
		if idx < 0 {
			break
		}
		m.logsRawLines = append(m.logsRawLines, s[:idx])
		s = s[idx+1:]
	}
	m.logsPartial = s
}

// applyLogFormat derives the viewport content from the raw-line buffer. It folds
// only the not-yet-processed tail of logsRawLines (via foldNewRawLines) through
// the filter predicate and the wrap/pretty formatter, appends the result to the
// cached logsFormatted, and advances logsScanned per raw line scanned (NOT per
// survivor — see the survivor-cursor trap in foldNewRawLines). With no filter
// committed a nil (all-pass) predicate is passed, so the behaviour is identical
// to the unfiltered pipeline. Call fullReformat() when the filter, toggles, or
// width change.
func (m *Model) applyLogFormat() {
	delta, newScanned, survivors := foldNewRawLines(m.logsRawLines, m.logsScanned, m.logsViewport.Width, m.logsWrap, m.logsPretty, m.logFilterPred())
	if survivors > 0 {
		// Gate the append on the survivor COUNT, not on delta != "": a KEPT blank
		// raw line (empty / whitespace-only line that passes the filter) formats to
		// an empty delta yet is still a real physical line that must round-trip.
		// Deciding on delta != "" would drop it AND elide the "\n" separator, so the
		// next non-blank line would merge onto its row — making the rendered output
		// (and the search physical-line indices) depend on how the byte stream was
		// chunked. The seed-vs-append choice also can't use logsFormatted == ""
		// (ambiguous: empty both before the first fold and after only blank
		// survivors); logFilterShown — the count of survivors already folded into
		// logsFormatted, read here before the increment below — is the authoritative
		// "have we folded any line yet" signal.
		if m.logFilterShown == 0 {
			m.logsFormatted = delta
		} else {
			m.logsFormatted += "\n" + delta
		}
	}
	m.logsScanned = newScanned
	// Accumulate the survivor count incrementally so logFilterCounts is O(1) per
	// render frame instead of rescanning the whole buffer. fullReformat resets
	// this to 0 before re-accumulating over the full buffer.
	m.logFilterShown += survivors
	m.setLogViewportContent()
}

// derivedLogContent assembles the exact string handed to the log viewport:
// the cached formatted survivors, then the unfiltered in-flight partial line,
// then the filter-exempt terminal error. It is pure over the current Model
// state so tests can assert on the derived content directly.
func (m *Model) derivedLogContent() string {
	content := m.logsFormatted
	// hasContent tracks whether a real physical line already sits in `content`.
	// It CANNOT be derived from content != "": a single kept BLANK survivor folds
	// to logsFormatted == "" yet is a real physical line (logFilterShown == 1), so
	// an empty string is ambiguous. logFilterShown > 0 is the authoritative
	// "have we folded any line" signal; the flag then flips true once the partial
	// is appended so a later error still separates from it correctly (though in
	// practice logDoneMsg flushes logsPartial before setting logsErrLine, so a
	// partial and an error never coexist — the accumulator is the safe superset).
	hasContent := m.logFilterShown > 0
	if m.logsPartial != "" {
		tail := formatLogLines([]string{m.logsPartial}, m.logsViewport.Width, m.logsWrap, m.logsPretty)
		if hasContent {
			content += "\n" + tail
		} else {
			content = tail
		}
		hasContent = true
	}
	if m.logsErrLine != "" {
		errFmt := formatLogLines([]string{m.logsErrLine}, m.logsViewport.Width, m.logsWrap, m.logsPretty)
		if hasContent {
			content += "\n\n" + errFmt // blank line before the terminal error
		} else {
			content = errFmt
		}
	}
	return content
}

// fullReformat re-processes all content from scratch. Used when toggles change
// or the viewport is resized, since width/mode changes affect every line.
func (m *Model) fullReformat() {
	m.logsScanned = 0
	m.logsFormatted = ""
	m.logFilterShown = 0
	m.applyLogFormat()
}

// logFilterPred reconstructs the last-good filter predicate from the committed
// state. logFilterQuery and logFilterCommittedRegex are only ever set together
// (by recomputeLogFilter, when buildMatcher succeeded), so this always
// reproduces a valid predicate. Regex-ness is read from logFilterCommittedRegex,
// NOT from the live logFilterIsRegex — so a mid-type ctrl+r into a *bad* regex
// keeps the last-good matcher rather than silently dropping the filter. Returns
// nil (all-pass) when no filter is committed, degrading the derivation pipeline
// to an unfiltered pass-through. buildMatcher recompiles the regex once per call
// and the returned closure reuses it across every line inside deriveFiltered.
func (m Model) logFilterPred() func(string) bool {
	if m.logFilterQuery == "" {
		return nil
	}
	pred, _, _ := buildMatcher(m.logFilterQuery, m.logFilterCommittedRegex, true)
	return pred
}

// rederiveLogs re-derives the entire viewport content from the full raw buffer
// through the current filter predicate. It is the filter-change analogue of the
// w/p toggle path: capture AtBottom() before and re-pin to the bottom after when
// following, so a live tail stays pinned to the filtered tail across a filter
// change. The raw buffer is never touched — only the derived content narrows.
func (m *Model) rederiveLogs() {
	following := m.logsViewport.AtBottom()
	m.fullReformat()
	if following {
		m.logsViewport.GotoBottom()
	}
}

// recomputeLogFilter rebuilds the committed filter from the live input value and
// the live regex mode, then re-derives. An empty query (or a lone "!") clears the
// filter so every line shows again. A non-empty query that fails to compile as a
// regex is a mid-type error: keep the last-good query/predicate (no thrash) and
// skip the re-derive so the view holds steady. logFilterCommittedRegex records
// whether the last-good query is a regex so logFilterPred can reproduce it.
func (m *Model) recomputeLogFilter() {
	newQuery := m.logFilterInput.Value()
	stripped := newQuery
	if strings.HasPrefix(stripped, "!") {
		stripped = stripped[1:]
	}
	if stripped == "" {
		// Empty (or lone "!") query — clear the filter, reveal everything.
		if m.logFilterQuery != "" {
			m.logFilterQuery = ""
			m.logFilterCommittedRegex = false
			m.rederiveLogs()
		}
		return
	}
	_, re, valid := buildMatcher(newQuery, m.logFilterIsRegex, true)
	if !valid {
		// Bad regex mid-type: keep the last-good predicate, no re-derive.
		return
	}
	m.logFilterQuery = newQuery
	m.logFilterCommittedRegex = re != nil // re non-nil only for a valid regex
	m.rederiveLogs()
}

// clearLogFilter resets every filter field to the no-filter default. Called on
// entry to the log screen and on the esc-to-containers cleanup, and used by the
// typing-cancel path to discard an in-progress query.
func (m *Model) clearLogFilter() {
	m.logFiltering = false
	m.logFilterQuery = ""
	m.logFilterIsRegex = false
	m.logFilterCommittedRegex = false
	m.logFilterInput.SetValue("")
	m.logFilterInput.Blur()
}

// logSearchPred reconstructs the live search predicate from the committed search
// state. It mirrors logFilterPred but with allowNegate=false — search has no "!"
// exclusion (that is a filter-only affordance). Regex-ness is read from
// logSearchCommittedRegex, so a mid-type ctrl+r into a *bad* regex keeps the
// last-good matcher. Returns nil (no highlight) when no query is active.
func (m Model) logSearchPred() func(string) bool {
	if m.logSearchQuery == "" {
		return nil
	}
	pred, _, _ := buildMatcher(m.logSearchQuery, m.logSearchCommittedRegex, false)
	return pred
}

// setLogViewportContent is the single SetContent chokepoint for the log screen.
// It assembles the derived (filtered) content and — when a search is active —
// recomputes logSearchMatches over the PHYSICAL lines and overlays the highlight
// as a SetContent-TIME pass (logsFormatted itself stays UNSTYLED). Routing every
// content write through here means live streaming (applyLogFormat), filter
// re-derivation (rederiveLogs), and w/p/resize reformats all pick up the search
// highlight and fresh match set without duplicating the split/compute/highlight
// logic. Search runs over the filtered survivors: a line hidden by the filter
// is absent from derivedLogContent, so it can never be a match.
func (m *Model) setLogViewportContent() {
	content := m.derivedLogContent()
	// Zero-match placeholder: a committed filter with ZERO survivors
	// (logFilterShown == 0) and no in-flight partial / terminal error to show
	// would otherwise leave a blank viewport. Gate on the survivor COUNT, not on
	// content == "": a filter that keeps exactly one BLANK line has an empty
	// rendered string yet a real searchable physical line (logFilterShown == 1),
	// so content == "" would wrongly show the placeholder and suppress search over
	// that blank line. When zero survivors there is nothing to search, so skip the
	// highlight pass.
	if m.logFilterShown == 0 && m.logFilterQuery != "" && m.logsPartial == "" && m.logsErrLine == "" {
		m.logSearchMatches = nil
		m.logsViewport.SetContent(descStyle.Render("  (no lines match filter)"))
		return
	}
	pred := m.logSearchPred()
	if pred == nil {
		m.logSearchMatches = nil
		m.logsViewport.SetContent(content)
		return
	}
	physical := strings.Split(content, "\n")
	m.logSearchMatches = logComputeMatches(physical, pred)
	// Keep the current-match cursor in range. Append-only streaming preserves
	// existing indices (the prefix is stable), so a committed cursor holds; a
	// filter/toggle/resize that shrinks the set clamps back to the first match.
	if m.logSearchCur >= len(m.logSearchMatches) {
		m.logSearchCur = 0
	}
	cur := -1
	if len(m.logSearchMatches) > 0 {
		cur = m.logSearchMatches[m.logSearchCur]
	}
	m.logsViewport.SetContent(strings.Join(highlightMatches(physical, m.logSearchMatches, cur), "\n"))
}

// recomputeLogSearch rebuilds the live search from the input value and regex
// mode, re-highlights, and live-jumps to the first match. An empty query clears
// the highlight; a bad regex mid-type keeps the last-good matcher (no thrash),
// mirroring recomputeLogFilter. Called on every keystroke while the search bar
// is open and on ctrl+r.
func (m *Model) recomputeLogSearch() {
	newQuery := m.logSearchInput.Value()
	if newQuery == "" {
		m.logSearchQuery = ""
		m.logSearchCommittedRegex = false
		m.logSearchCur = 0
		m.setLogViewportContent() // clears matches + highlight
		return
	}
	_, re, valid := buildMatcher(newQuery, m.logSearchIsRegex, false)
	if !valid {
		return // bad regex mid-type: keep last-good, no re-highlight
	}
	m.logSearchQuery = newQuery
	m.logSearchCommittedRegex = re != nil // re non-nil only for a valid regex
	m.logSearchCur = 0
	m.setLogViewportContent() // recomputes logSearchMatches
	if len(m.logSearchMatches) > 0 {
		m.scrollLogMatchIntoView(m.logSearchMatches[0])
	}
}

// cycleLogMatch moves the current match forward (n) or backward (N) through
// logSearchMatches with wrap-around, scrolls the new match into view, and
// re-highlights so the bold "current" style follows. No-op when no search is
// committed or there are no matches. Mirrors cycleMatch (container search) but
// over physical log-line indices with a dedicated logSearchCur cursor.
func (m *Model) cycleLogMatch(forward bool) {
	n := len(m.logSearchMatches)
	if m.logSearchQuery == "" || n == 0 {
		return
	}
	if forward {
		m.logSearchCur = (m.logSearchCur + 1) % n
	} else {
		m.logSearchCur = (m.logSearchCur - 1 + n) % n
	}
	m.scrollLogMatchIntoView(m.logSearchMatches[m.logSearchCur])
	m.setLogViewportContent()
}

// scrollLogMatchIntoView scrolls the log viewport so the given physical line is
// visible: a no-op when it already sits within the visible window, otherwise it
// pins the line to the top. Scrolling up off the bottom auto-pauses follow (the
// AtBottom heuristic); G resumes. SetYOffset clamps into range, so a match near
// the bottom lands visible without over-scrolling.
func (m *Model) scrollLogMatchIntoView(line int) {
	top := m.logsViewport.YOffset
	h := m.logsViewport.Height
	if line < top || line >= top+h {
		m.logsViewport.SetYOffset(line)
	}
}

// logSearchCounter renders the "(i/N)" position indicator for the search bar
// (logBarLine renders the bar; this keeps the counter logic beside the state).
// "(no match)" when the query matched nothing; i is 1-based (logSearchCur+1).
func (m Model) logSearchCounter() string {
	n := len(m.logSearchMatches)
	if n == 0 {
		return "(no match)"
	}
	return fmt.Sprintf("(%d/%d)", m.logSearchCur+1, n)
}

// logModeTag renders the active match-mode tag for the log bar: "[rx]" for regex,
// "[literal]" for substring. Shown while an input is open so ctrl+r's toggle is
// visible; the committed summary uses a compact "[rx]"-only form (omitted for
// literal) instead.
func logModeTag(isRegex bool) string {
	if isRegex {
		return "[rx]"
	}
	return "[literal]"
}

// logModeTagMaxWidth is the display width of the widest mode tag ("[literal]"),
// reserved by the log-input width budgets so a ctrl+r toggle never shrinks the
// input's horizontal-scroll window (mirrors searchInputWidth reserving the widest
// counter, not the live one).
var logModeTagMaxWidth = ansi.StringWidth(logModeTag(false))

// logInputWidth is the arithmetic core of the log-bar input width budgets — the
// analogue of searchInputWidth. It returns m.width minus the 4-col bar prefix
// ("  / " or "  f "), the textinput's own 2-col prompt ("> "), and a
// keystroke-stable reservation for everything the bar renders AFTER the value
// (suffixWidth). Setting the returned value as textinput.Width on the PERSISTED
// model lets bubbles scroll the value horizontally to keep the cursor visible.
// Returns 0 (bubbles' "unbounded") when m.width <= 0 (unknown size, e.g. tests).
func (m Model) logInputWidth(suffixWidth int) int {
	if m.width <= 0 {
		return 0
	}
	const prefixWidth = 4 // "  / " or "  f "
	const promptWidth = 2 // textinput default prompt "> "
	budget := m.width - prefixWidth - promptWidth - suffixWidth
	if budget < 1 {
		budget = 1
	}
	return budget
}

// logSearchInputWidth returns the horizontal-scroll budget for the open log
// SEARCH input. The suffix reserves " <modeTag> <counter>" at its WIDEST stable
// form — the widest mode tag plus the widest counter for the current raw-line
// count. Magnitudes use len(logsRawLines) (stable per keystroke) rather than the
// live match count so the budget — and thus bubbles' scroll offset — doesn't
// fluctuate as matches change while typing (same rationale as maxCounterWidth).
func (m Model) logSearchInputWidth() int {
	n := len(m.logsRawLines)
	counter := ansi.StringWidth("(no match)")
	if c := ansi.StringWidth(fmt.Sprintf("(%d/%d)", n, n)); c > counter {
		counter = c
	}
	suffix := 1 + logModeTagMaxWidth + 1 + counter // " " modeTag " " counter
	return m.logInputWidth(suffix)
}

// logFilterInputWidth mirrors logSearchInputWidth for the open log FILTER input.
// The suffix reserves the widest of " <modeTag> · N/M shown" (counts at their
// len(logsRawLines) maximum) and " <modeTag> (bad regex)".
func (m Model) logFilterInputWidth() int {
	n := len(m.logsRawLines)
	trailing := ansi.StringWidth(fmt.Sprintf(" · %d/%d shown", n, n))
	if b := ansi.StringWidth(" (bad regex)"); b > trailing {
		trailing = b
	}
	suffix := 1 + logModeTagMaxWidth + trailing // " " modeTag <trailing>
	return m.logInputWidth(suffix)
}

// logFilterCounts returns the survivor and total RAW-line counts for the current
// committed filter predicate. Drives the "N/M shown" segment of the log bar. It
// counts raw logical lines (not pretty-expanded physical lines), matching how
// the filter runs (before pretty-expansion). The survivor count is read from the
// logFilterShown cache (maintained incrementally by applyLogFormat/fullReformat)
// so this is O(1) per render frame rather than an O(buffered lines) rescan. With
// no filter committed every line passes, so survivors == total (and the possibly
// stale cache is never read).
func (m Model) logFilterCounts() (survivors, total int) {
	total = len(m.logsRawLines)
	if m.logFilterQuery == "" {
		return total, total
	}
	return m.logFilterShown, total
}

// logFilterBadRegex reports whether the LIVE filter input is in regex mode with a
// non-empty query that fails to compile — the "(bad regex)" state the typing bar
// surfaces while recomputeLogFilter holds the last-good predicate. A lone "!" (or
// empty input) is not "bad", just incomplete.
func (m Model) logFilterBadRegex() bool {
	if !m.logFilterIsRegex {
		return false
	}
	q := m.logFilterInput.Value()
	if strings.TrimPrefix(q, "!") == "" {
		return false
	}
	_, _, ok := buildMatcher(q, true, true)
	return !ok
}

// logBarLine renders the reserved one-physical-line bar shown below the log
// viewport (the log analogue of the container searchBarLine). Content precedence:
//
//	typing search  → "/ <q> [mode] (i/N)"                (or "(no match)")
//	typing filter  → "f <q> [mode] · N/M shown"          (or "(bad regex)")
//	committed      → "filter: <q> [rx] · N/M · search: <q> (i/N)"  (whichever active)
//	idle           → "  "                                 (blank, line still reserved)
//
// Filter and search inputs are mutually exclusive (only one open at a time), so
// the two typing cases never both apply. Both typing cases render the input's
// .View() so bubbles scrolls a long query within the input (keeping the cursor +
// newest chars visible) rather than right-clipping them; the input's Width is set
// on the persisted model at the open/typing/resize sites (see logSearchInputWidth
// / logFilterInputWidth), mirroring searchBarLine's two mechanisms. The
// unconditional final clampToWidth is the hard guarantee of the one-physical-line
// invariant at any width — a long query, long service name, or dual summary is
// right-truncated rather than wrapped. clampToWidth is a no-op at m.width <= 0
// (unknown test size).
func (m Model) logBarLine() string {
	var line string
	switch {
	case m.logSearching:
		// Typing search — show the live query + mode + live (i/N) counter. Render
		// the input's .View() (not .Value()) so bubbles scrolls the value to keep
		// the cursor + newest chars visible; its Width is set on the PERSISTED
		// model in the '/' open + typing-intercept + resize paths (mirrors
		// searchBarLine — a value-receiver set here would be discarded).
		line = fmt.Sprintf("  / %s %s %s",
			m.logSearchInput.View(), logModeTag(m.logSearchIsRegex), m.logSearchCounter())
	case m.logFiltering:
		// Render .View() for the same reason as the search branch above.
		q := m.logFilterInput.View()
		if m.logFilterBadRegex() {
			line = fmt.Sprintf("  f %s %s (bad regex)", q, logModeTag(true))
		} else {
			survivors, total := m.logFilterCounts()
			line = fmt.Sprintf("  f %s %s · %d/%d shown",
				q, logModeTag(m.logFilterIsRegex), survivors, total)
		}
	case m.logFilterQuery != "" || m.logSearchQuery != "":
		// Committed summary — a compact recap of whichever is active. "[rx]" is
		// appended only in regex mode (omitted for the common literal case).
		var parts []string
		if m.logFilterQuery != "" {
			survivors, total := m.logFilterCounts()
			seg := "filter: " + m.logFilterQuery
			if m.logFilterCommittedRegex {
				seg += " [rx]"
			}
			seg += fmt.Sprintf(" · %d/%d", survivors, total)
			parts = append(parts, seg)
		}
		if m.logSearchQuery != "" {
			seg := "search: " + m.logSearchQuery
			if m.logSearchCommittedRegex {
				seg += " [rx]"
			}
			seg += " " + m.logSearchCounter()
			parts = append(parts, seg)
		}
		line = "  " + strings.Join(parts, " · ")
	default:
		line = "  "
	}
	return clampToWidth(line, m.width)
}

// clearLogSearch resets every search field to the no-search default. Called on
// entry to the log screen and on the esc-to-containers cleanup, and used by the
// typing-cancel path to discard an in-progress query.
func (m *Model) clearLogSearch() {
	m.logSearching = false
	m.logSearchQuery = ""
	m.logSearchIsRegex = false
	m.logSearchCommittedRegex = false
	m.logSearchMatches = nil
	m.logSearchCur = 0
	m.logSearchInput.SetValue("")
	m.logSearchInput.Blur()
}

func (m Model) readLogChunk() tea.Cmd {
	reader := m.logsPipeR
	session := m.logsSession
	return func() tea.Msg {
		buf := make([]byte, 4096)
		n, err := reader.Read(buf)
		if n > 0 {
			data := make([]byte, n)
			copy(data, buf[:n])
			return logChunkMsg{data: data, session: session}
		}
		if err != nil {
			if err == io.EOF {
				return logDoneMsg{err: nil, session: session}
			}
			return logDoneMsg{err: err, session: session}
		}
		return logDoneMsg{err: nil, session: session}
	}
}

func (m Model) refreshStatus() tea.Cmd {
	ctx := m.ctx
	c := m.composer
	session := m.statusSession
	return func() tea.Msg {
		status, err := c.ContainerStatus(ctx)
		return statusMsg{status: status, err: err, session: session}
	}
}

func (m Model) refreshStats() tea.Cmd {
	ctx := m.ctx
	c := m.composer
	session := m.statsSession
	return func() tea.Msg {
		stats, err := c.ContainerStats(ctx)
		return statsMsg{stats: stats, err: err, session: session}
	}
}

// hostGrouper resolves the grouped host-view seam from the active factory. The
// synthetic unmanaged project is the address of the host-wide composer — the
// factory already branches on Unmanaged to build a *compose.HostContainers, so
// the grouped screen reuses that branch instead of adding a signature.
//
// It returns nil when there is no factory, when the factory returns nothing, or
// when what it returns is not a HostGrouper (a test mock). Callers treat nil as
// "no host data": the projects the loader found still render.
func (m Model) hostGrouper() HostGrouper {
	if m.composerFactory == nil {
		return nil
	}
	hg, ok := m.composerFactory(compose.Project{Unmanaged: true}).(HostGrouper)
	if !ok {
		return nil
	}
	return hg
}

// loadGroups is the grouped screen's ROW fetch: the ProjectLoader for the
// project list and ORDER, plus one host-wide GroupHostStatus for every
// container's state. It reuses statusSession because it is loadServices'
// grouped counterpart — same lifecycle, same context changes, same staleness
// rule.
//
// It does NOT fetch CPU/memory. The listing GroupHostStatus made rides along in
// hostEntries, with the seam that produced it, and the servicesMsg handler
// chains groupedStatsCmd off the pair — see groupedStatsCmd for why the halves
// are chained rather than batched.
//
// A loader failure and a host-ps failure both land in svcErr: neither leaves a
// usable screen, so both are the primary error. The stats half fails
// independently into statsErr, on its own message.
//
// A factory with no HostGrouper behind it (a test mock) reports no host data
// rather than an error: the projects the loader found still render.
//
// EVERY return — the failures included — carries groupedPayload. The flag is
// the message's SHAPE, not its success, and this message is where the grouped
// refreshInFlight guard is settled: it clears the flag before the screen check
// and re-arms it only when it chains the stats half. An error return that
// dropped the flag never reached that clear, latching the guard true for the
// rest of the visit and silencing the 5-second refresh, so a single
// `docker compose ls` hiccup froze the host view on its error line with no
// self-heal path.
func (m Model) loadGroups() tea.Cmd {
	ctx := m.ctx
	loader := m.projectLoader
	hg := m.hostGrouper()
	session := m.statusSession
	return func() tea.Msg {
		if loader == nil {
			return servicesMsg{groupedPayload: true, err: fmt.Errorf("no project loader configured"), session: session}
		}
		projects, err := loader(ctx)
		if err != nil {
			return servicesMsg{groupedPayload: true, err: err, session: session}
		}
		if hg == nil {
			return servicesMsg{groupedPayload: true, projects: projects, session: session}
		}
		snap, err := hg.GroupHostStatus(ctx)
		if err != nil {
			return servicesMsg{groupedPayload: true, err: err, session: session}
		}
		return servicesMsg{
			groupedPayload: true,
			projects:       projects,
			hostStatus:     snap.Status,
			hostEntries:    snap.Entries,
			hostGrouper:    hg,
			session:        session,
		}
	}
}

// groupedStatsCmd is the second half of the grouped fetch: the host-wide
// CPU/memory join over the listing loadGroups already made.
//
// It is CHAINED off the grouped servicesMsg rather than batched beside
// loadGroups because it consumes that listing, and that shape is the whole
// point: the pair stays at one `docker ps` per refresh, while the rows paint as
// soon as the listing returns instead of behind `docker stats --no-stream`,
// which dominates the cycle by more than an order of magnitude (measured in
// docs/architecture/tui-multi-project.md) and, batched in, sat in front of the
// first painted row and every 5-second reload.
//
// Both the seam and the listing come from the ARRIVAL, never from a second
// m.hostGrouper() resolution: the two are not forced to agree, and a chain that
// resolved a seam the payload never used would hand it an unstamped handle.
// entries.Listed() is therefore the gate — an unstamped handle is what every
// loadGroups failure path carries, and compose.GroupHostStats refuses it.
//
// It rides statsSession, the counter the drilled refreshStats uses: it is the
// same fetch in the other mode, and every context change bumps both counters
// together (bumpFetchSessions), so a status message that passed its
// statusSession gate cannot chain a stats fetch under a stale statsSession.
//
// The fetch runs under groupedStatsTimeout rather than the bare m.ctx. The
// arrival that chains this re-arms refreshInFlight, so this message is the only
// thing that can clear the guard again — an unbounded call would make that
// pairing a promise the transport can break.
//
// nil when there is no seam or no listing. The caller reads that nil as "the
// cycle ends here" and keeps the refreshInFlight clear.
func (m Model) groupedStatsCmd(hg HostGrouper, entries compose.HostEntries) tea.Cmd {
	if hg == nil || !entries.Listed() {
		return nil
	}
	ctx := m.ctx
	session := m.statsSession
	return func() tea.Msg {
		fetchCtx, cancel := context.WithTimeout(ctx, groupedStatsTimeout)
		defer cancel()
		stats, err := hg.GroupHostStats(fetchCtx, entries)
		return statsMsg{groupedPayload: true, hostStats: stats, err: err, session: session}
	}
}

// statusRefreshCmd and statsRefreshCmd are the mode-aware fetch pair every
// container-screen entry and the periodic tick dispatch. Drilled mode keeps the
// exact per-project calls it always made.
//
// Grouped mode has no single composer to ask, so it goes host-wide — and
// statsRefreshCmd returns nil there: the stats half needs the listing the
// status half returns, so it is chained off the arrival (see groupedStatsCmd).
// Every call site batches the pair, and tea.Batch drops a nil, so no site needs
// to know which mode it is in.
func (m Model) statusRefreshCmd() tea.Cmd {
	if m.grouped {
		return m.loadGroups()
	}
	return m.refreshStatus()
}

func (m Model) statsRefreshCmd() tea.Cmd {
	if m.grouped {
		return nil
	}
	return m.refreshStats()
}

// containerFetchBatch is the fetch fan-out every container-screen ENTRY makes:
// the mode-aware status/list command, the mode-aware stats command and — when
// the cache says so — an update refresh. Six sites built this by hand; one
// helper is what keeps them from drifting apart on the next mode added.
//
// initial picks the drilled half: an entry that must also DISCOVER the service
// list goes through loadServices, a plain refresh through ContainerStatus.
// Grouped mode makes no distinction — loadGroups is both — and contributes no
// stats command at all; see groupedStatsCmd.
//
// Pointer receiver: maybeRefreshUpdatesCmd mutates updatesErr and
// updateInFlight, and every caller owns the same Model this writes to.
func (m *Model) containerFetchBatch(initial bool) tea.Cmd {
	load := m.statusRefreshCmd()
	// svcReloadPending is the second trigger: a drilled loadServices payload
	// that an armed prompt dropped is owed a re-dispatch, and a prompt closed
	// by CONFIRMING leaves the screen rather than reloading — so the return
	// from progress/exec/logs is where that debt is settled.
	if !m.grouped && (initial || m.svcReloadPending) {
		load = m.loadServices()
	}
	m.svcReloadPending = false
	cmds := []tea.Cmd{load, m.statsRefreshCmd()}
	if c := m.maybeRefreshUpdatesCmd(); c != nil {
		cmds = append(cmds, c)
	}
	return tea.Batch(cmds...)
}

// refreshUpdates fires CheckUpdates for the active composer with an empty
// services slice (= "all services"). The returned updatesMsg carries the
// current updatesSession so a stale response from a previous project/server
// context is dropped by the handler.
//
// It returns as soon as the verdicts are in hand. The inspect screen's detail
// rows are fetched by updateDetailsCmd, which the handler enqueues after the
// cache write — same trigger, same key, same TTL, one message later. The
// enqueue itself sits behind THIS message's session check; the detail message
// carries no session of its own (see updateDetailsMsg).
func (m Model) refreshUpdates() tea.Cmd {
	return m.refreshUpdatesFor(m.composer, m.updatesCacheKey())
}

// refreshUpdatesFor is refreshUpdates with the composer and the cache key
// passed in rather than read off the Model. Grouped mode needs both: it holds
// no composer between actions, and its cache key belongs to the CURSOR row's
// group rather than to the Model's own (empty) project identity.
//
// Capturing the key here rather than deriving it in the handler is what makes a
// grouped scan safe against a cursor move — see updatesMsg.forKey.
func (m Model) refreshUpdatesFor(c runner.Composer, key string) tea.Cmd {
	ctx := m.ctx
	session := m.updatesSession
	return func() tea.Msg {
		fetchCtx, cancel := context.WithTimeout(ctx, updatesScanTimeout)
		defer cancel()
		results, err := c.CheckUpdates(fetchCtx, nil)
		// An expiry arrives here as a nil error beside a partial map — see
		// updatesScanTimeout — so it is synthesised into a real one. Without
		// it the timeout makes things WORSE than the stall it bounds: the hole
		// would be cached as a success for the full updatesCacheTTL, with no
		// warning and nothing queued to refill it.
		//
		// DeadlineExceeded specifically, not a bare ctx.Err(): a parent cancel
		// is cdeploy shutting down, and it would otherwise be reported to the
		// user as a timeout that never happened.
		if err == nil && errors.Is(fetchCtx.Err(), context.DeadlineExceeded) {
			err = fmt.Errorf("update check timed out after %s", updatesScanTimeout)
		}
		return updatesMsg{results: results, err: err, session: session, forKey: key}
	}
}

// updateDetailsCmd resolves the inspect screen's extra IMAGE rows for the
// services whose verdict came back true, and reports them against the cache
// entry those verdicts just wrote. It returns nil when there is nothing to
// fetch, so the handler enqueues no Cmd at all in the common case.
//
// It is only ever built on the SUCCESS path: a non-nil CheckUpdates error makes
// the whole verdict map untrusted per the Composer contract, so no verdict is
// worth following up and the three registry round-trips per image would be
// spent on a path that is already broken.
//
// The m.detailsInFlight guard bounds the phase to ONE batch at a time, and it
// has to live here rather than on the U key: U must stay live while the details
// resolve, but its refresh would otherwise enqueue a second batch on top of the
// running one, and repeated presses would stack without bound at three registry
// round-trips per updated image.
//
// A refusal here is a DEFERRAL, not a loss, and nothing is queued to make it
// one: the entry the verdicts just wrote keeps details == nil, and
// refillUpdateDetailsCmd re-dispatches from that fact alone.
//
// The fetch runs under updateDetailsTimeout rather than the bare m.ctx. The
// guard's only clear is the arrival, so the arrival must be guaranteed — see
// the constant for why an expiry is a degraded result rather than an error.
//
// The whole entry is taken rather than its parts, so results and fetchedAt can
// never come from two different entries — that pairing is exactly what the
// forKey/forEntry identity guards against.
func (m *Model) updateDetailsCmd(entry updateEntry, key string) tea.Cmd {
	d, ok := m.composer.(UpdateDetailer)
	if !ok {
		return nil
	}
	svcs := servicesWithUpdate(entry.results)
	if len(svcs) == 0 {
		return nil
	}
	if m.detailsInFlight {
		return nil
	}
	ctx := m.ctx
	forEntry := entry.fetchedAt
	m.detailsInFlight = true
	return func() tea.Msg {
		fetchCtx, cancel := context.WithTimeout(ctx, updateDetailsTimeout)
		defer cancel()
		// The error is DISCARDED, and that is load-bearing rather than lazy.
		// Each updated image costs three registry round-trips, and a Docker Hub
		// 429 reads as "too many requests" — which looksLikeNetworkErr matches.
		// Letting it reach updatesMsg.err would trip the registry cascade,
		// blank the whole "⇧" column and shorten the cache entry to the
		// 30-second error TTL, so a detail-phase rate limit would degrade the
		// very signal it was meant to annotate. A PARTIAL map (what
		// scanUpdateDetails returns alongside a transport abort) is kept for
		// the same reason: the rows resolved before the abort are correct.
		details, _ := d.UpdateDetails(fetchCtx, svcs)
		return updateDetailsMsg{details: details, forKey: key, forEntry: forEntry}
	}
}

// detailsCmdFor picks the detail fetch a fresh set of verdicts earns. Grouped
// mode gets NO batch: it holds no composer of its own, and one an armed exec
// prompt left bound belongs to whichever row the cursor was on, so a batch built
// from it would resolve the wrong project's images. The entry keeps
// details == nil, which is what refillUpdateDetailsCmd fills on the drill-in.
//
// The inspect screen is the exception, because nothing on it binds U: its own
// document is one call against CheckUpdates' many, so it almost always arrives
// on a cold entry and dispatches nothing. This arrival is its second trigger.
func (m *Model) detailsCmdFor(entry updateEntry, key string) tea.Cmd {
	if !m.grouped {
		return m.updateDetailsCmd(entry, key)
	}
	if m.screen == screenInspect && key == m.inspectUpdateKey() {
		return m.fetchInspectDetail()
	}
	return nil
}

// refillUpdateDetailsCmd re-dispatches the detail batch for the CURRENT
// context's cache entry when no batch has ever reported for it. It is the detail
// phase's ONE self-healing path.
//
// Losing a batch is otherwise PERMANENT. The entry the verdicts wrote is a fresh
// SUCCESS, so maybeRefreshUpdatesCmd and the statusMsg self-heal both skip it,
// and the inspect screen fetches only the ONE service it renders and writes no
// cache back — so every OTHER updated service is absent for the full 10-minute
// TTL, with nothing on screen explaining why.
// The retry therefore keys off the ENTRY'S OWN STATE, not off any mechanism:
// however a batch goes missing, the entry still says "no batch reported" and the
// next trigger refills it.
//
// It cannot loop. A dispatch fills the entry it names (details becomes non-nil
// even when the batch resolved nothing — see updateEntry.details), so the same
// entry is never fetched twice; a mismatched arrival only re-dispatches for an
// entry a KEYSTROKE created in the meantime. Every other refusal — no true
// verdict, a composer without UpdateDetailer, a batch already in flight — makes
// updateDetailsCmd return nil without touching anything.
func (m *Model) refillUpdateDetailsCmd() tea.Cmd {
	// Grouped mode owns neither the single cache key this reads nor the single
	// composer the fetch would run through — the same reason
	// maybeRefreshUpdatesCmd returns before its own call. updatesCacheKey()
	// resolves to the degenerate "\x00|<server>" there, so a refill would fetch
	// one project's details into another project's entry (and raise
	// detailsInFlight for it) whenever any composer happened to be bound. The
	// guard lives HERE rather than at the call sites so the arrival tail, which
	// runs on every updateDetailsMsg regardless of screen, cannot miss it.
	if m.grouped {
		return nil
	}
	entry, fresh := m.updatesCacheLookup()
	if !fresh || entry.err || entry.details != nil {
		return nil
	}
	return m.updateDetailsCmd(entry, m.updatesCacheKey())
}

// servicesWithUpdate returns the names of the services whose verdict is true.
//
// The empty return is load-bearing, not an optimisation: filterServices reads
// an empty services slice as "ALL services", so calling through with no true
// verdicts would spend four round-trips on every service in the project.
//
// The order is sorted so the argument is deterministic and the mock-driven
// tests can assert it. The visit-order guarantee a transport abort depends on
// belongs to scanUpdateDetails, which sorts the image map's keys itself — this
// sort cannot provide it, because filterServices turns the slice back into a
// map on the way down.
func servicesWithUpdate(results map[string]bool) []string {
	var svcs []string
	for svc, avail := range results {
		if avail {
			svcs = append(svcs, svc)
		}
	}
	slices.Sort(svcs)
	return svcs
}

// updatesCacheKey returns the cache key for the current context. The format is
// projDir + NUL + projName + "|" + serverName, prefixed with "unmanaged|" for
// the synthetic unmanaged row. Empty serverName means local. For the
// local-fast-track entry both project halves are empty, so the key is "\x00|".
//
// The prefix is load-bearing: the unmanaged row has an empty ConfigDir, so a
// local unmanaged view would key "|" as well — a direct collision with the
// fast-track slot. A fresh entry from either context would then suppress the
// other's CheckUpdates for the full TTL, and hydrateUpdates would write one
// context's verdicts onto any colliding service name (the phantom guard drops
// only unknown names, not colliding ones).
//
// The prefix is derived from m.readOnly() rather than a parallel bool field:
// the composer IS the context the cache describes, it is assigned and nil'd at
// exactly the sites that would have had to clear such a field, and CLAUDE.md's
// back-navigation cleanup discipline is the repo's most fragile invariant —
// one forgotten site would silently mis-key the cache.
func (m Model) updatesCacheKey() string {
	return m.projUpdatesCacheKey(m.currentProject())
}

// projUpdatesCacheKey is updatesCacheKey for a project the Model is not
// currently pointed at. A batch sequence runs projects the container screen has
// since left, and the grouped host view holds several at once, so neither can
// go through the current-context key alone. updatesCacheKey is now this
// function applied to currentProject(), which is what keeps the grouped and
// drilled views sharing one entry per project.
// BOTH project halves are in the key, and neither alone would do. The config
// directory does not identify a project: `docker compose -p a` and
// `docker compose -p b` in one directory are two projects with two container
// sets, shown as two groups, and on ConfigDir alone they shared one entry — so
// one project's verdicts were painted onto the other's rows and its own scan
// was suppressed for the whole 10m TTL. The name does not identify one either:
// a group buildSvcGroups synthesised from the host status map has no ConfigDir
// at all, and two hosts can run the same project name from different trees.
//
// NUL is the separator because no filesystem path and no docker project name
// can contain it, so no (dir, name) pair can spell another pair's key.
func (m Model) projUpdatesCacheKey(proj compose.Project) string {
	key := proj.ConfigDir + "\x00" + proj.Name + "|" + m.serverName
	if proj.Unmanaged {
		return "unmanaged|" + key
	}
	return key
}

// hydrateUpdates writes the verdicts from results into m.svcStatus, mutating
// each entry's UpdateAvailable field. Services absent from results retain
// the tri-state nil (unknown). Called only when results is non-nil and the
// user is on screenSelectContainers.
//
// Verdicts for services absent from svcStatus are dropped silently;
// compose config and ContainerStatus may transiently disagree during a
// refresh (e.g. a service added to compose.yml between the two fetches).
// Synthesising a phantom zero-valued svcStatus entry would (a) make any
// future iterator over svcStatus see a fake service, and (b) leak memory
// across project switches if the verdict referenced a service that no
// longer exists in the active project.
//
// results arrives from CheckUpdates with BARE names, so each verdict is
// qualified here before the lookup — the skip-unknown-name rule then measures
// the same key space the map is stored under.
func (m *Model) hydrateUpdates(results map[string]bool) {
	m.hydrateUpdatesFor(m.ownerProjName(), results)
}

// hydrateUpdatesFor is hydrateUpdates with the owning project named rather than
// inferred. Grouped mode needs it: several projects' verdicts live in svcStatus
// at once, each under its own cache entry, so the owner comes from the group
// being replayed instead of from the Model's single project identity.
func (m *Model) hydrateUpdatesFor(projName string, results map[string]bool) {
	if m.svcStatus == nil {
		return
	}
	for svc, avail := range results {
		key := svcKey(projName, svc)
		st, ok := m.svcStatus[key]
		if !ok {
			continue
		}
		v := avail
		st.UpdateAvailable = &v
		m.svcStatus[key] = st
	}
}

// reapplyUpdateVerdicts rewrites the whole UpdateAvailable column from scratch:
// every verdict is cleared first, so one the latest scan no longer reports
// (build-only this time, a failed lookup, a service dropped from compose) loses
// its stale glyph rather than lingering.
//
// The two modes differ in WHERE the replacement comes from. Drilled mode has one
// project and one scan, so the message's own results are the whole truth.
// Grouped mode holds several projects at once and U scans exactly one of them,
// so the message alone would blank every group it did not cover — the verdicts
// are re-read from the cache, per group.
func (m *Model) reapplyUpdateVerdicts(results map[string]bool) {
	for svc, st := range m.svcStatus {
		st.UpdateAvailable = nil
		m.svcStatus[svc] = st
	}
	if m.grouped {
		m.hydrateGroupedUpdates()
		return
	}
	m.hydrateUpdates(results)
}

// hydrateGroupedUpdates replays the cached verdicts of EVERY visible group into
// svcStatus. It is the grouped twin of the servicesMsg/statusMsg cache replay
// and the only hydration path grouped mode has.
//
// The cache reads are RAW — deliberately not the TTL-checked updatesCacheLookup.
// Grouped mode never refetches on its own — U and a deliberate single-group
// unfold are the only triggers, and both need a keypress — so a TTL-gated replay
// would blank the glyph column ten minutes after a scan with nothing queued to
// bring it back; the age of the check is reported on the inspect screen instead.
// Error entries are skipped: their results map is nil and their verdicts are
// untrusted by contract.
func (m *Model) hydrateGroupedUpdates() {
	if m.svcStatus == nil || m.updateCache == nil {
		return
	}
	for _, g := range m.svcGroups {
		entry, ok := m.updateCache[m.projUpdatesCacheKey(g.proj)]
		if !ok || entry.err {
			continue
		}
		m.hydrateUpdatesFor(g.proj.Name, entry.results)
	}
}

// syncGroupedUpdatesErr re-derives the soft update warning from the visible
// groups' cache entries. It both DROPS a warning whose failure entry has expired
// and RESTORES one the current group list still justifies.
//
// The restore half is not symmetry for its own sake — it is the cache-hit rule
// every other path already keeps (see updatesCacheLookup's callers). Grouped
// mode never refetches verdicts on its own: U and a deliberate single-group
// unfold are its only two triggers, and both need a keypress. Meanwhile the
// three landing sites (enterGroupedContainers, drillIntoGroup and
// backToServerScreen) all blank m.updatesErr on the way through. Without a
// restore, drilling into one group and pressing esc erased the warning a failed
// U had raised for another, leaving that group's glyph column blank with nothing
// on screen explaining why and no path able to bring either back for the whole
// 30-second error TTL. An early return on an already-empty field is exactly what made the
// old expire-only form unable to do it.
func (m *Model) syncGroupedUpdatesErr() {
	m.updatesErr = m.groupedUpdatesErr()
}

// groupedUpdatesErr returns the soft update warning the VISIBLE groups justify:
// the message of the first group whose cached entry is a still-unexpired
// failure, or "" when none is.
//
// It is the single derivation behind both the expiry on the periodic reload and
// the clear a successful scan performs. A scan covers one group, so a flat
// `updatesErr = ""` on success erased a warning that belonged to a different
// one — and nothing in grouped mode would ever put it back, since every trigger
// there needs a keypress.
func (m Model) groupedUpdatesErr() string {
	if m.updateCache == nil {
		return ""
	}
	for _, g := range m.svcGroups {
		// Through updatesCacheLookupFor, not a hand-rolled window: the two-TTL
		// rule is that helper's alone, and a grouped unfold runs both readers in
		// one keypress.
		if entry, fresh := m.updatesCacheLookupFor(m.projUpdatesCacheKey(g.proj)); fresh && entry.err {
			return entry.errMsg
		}
	}
	return ""
}

// updatesCacheLookup returns the cached entry for the current context and a
// freshness flag. Fresh means the entry exists and is still within its TTL.
// Failure entries (entry.err == true) use the shorter updatesErrorTTL window
// so a persistent fault doesn't drive a 5-second refetch loop via the
// statusMsg self-heal; success entries use the longer updatesCacheTTL. A
// fresh failure entry suppresses refetches but also fails to hydrate (its
// results map is nil), so cached failures show as blank glyphs alongside
// the updatesErr warning.
func (m Model) updatesCacheLookup() (updateEntry, bool) {
	return m.updatesCacheLookupFor(m.updatesCacheKey())
}

// updatesCacheLookupFor is updatesCacheLookup for a key the Model is not
// currently pointed at — the grouped host view's unfold scan needs one, the way
// projUpdatesCacheKey is the addressed twin of updatesCacheKey. The two-TTL rule
// lives here alone, so the addressed reader cannot drift from the current-context
// one.
func (m Model) updatesCacheLookupFor(key string) (updateEntry, bool) {
	if m.updateCache == nil {
		return updateEntry{}, false
	}
	entry, ok := m.updateCache[key]
	if !ok {
		return updateEntry{}, false
	}
	ttl := updatesCacheTTL
	if entry.err {
		ttl = updatesErrorTTL
	}
	fresh := time.Since(entry.fetchedAt) < ttl
	return entry, fresh
}

// maybeRefreshUpdatesCmd returns refreshUpdates() and marks updateInFlight
// when the cache is stale or missing; otherwise returns nil, or — on a fresh
// SUCCESS entry that no detail batch has reported for — refillUpdateDetailsCmd()
// (see there for why a missing detail set has to be a refetch trigger, and the
// fresh-success branch below for why that refill is NOT gated on
// autoUpdatesAllowed while the fetch is). The caller is expected to compose
// this into the screen-entry batch alongside refreshStatus / refreshStats /
// loadServices. Cache hits surface via the
// post-overwrite hydration in servicesMsg/statusMsg handlers — no synthetic msg
// needed.
//
// Cache hits on SUCCESS entries clear updatesErr (the stored success is the
// latest ground truth, so any stale warning from before is no longer valid).
// Cache hits on FAILURE entries leave updatesErr alone — the warning was
// itself produced by the cached failure, and we don't want to clear it just
// because we're skipping the refetch during the error TTL window.
//
// A cache miss (no entry, or stale entry past its TTL) with no in-flight
// fetch enqueues a fresh refresh. Failure entries use the much shorter
// updatesErrorTTL window (~30s) vs success's updatesCacheTTL (10m) — see
// updateEntry doc — so retries happen reasonably soon while the screen
// activity isn't pinned to a 5-second refetch loop.
//
// In-flight guard: when a previous refreshUpdates is still pending
// (updateInFlight == true), returns nil rather than stacking another fetch.
// The pending response's session check will drop it if it's stale (context
// changed), so we avoid burning extra registry calls — same rationale as
// refreshTickMsg's refreshInFlight gate. The U keypress already has its
// own equivalent guard; this is defense-in-depth for all call sites.
//
// Invariant for context-change callers: every site that bumps
// updatesSession (project pick, execDone, esc back from progress/logs,
// entryLocal fast-track) must reset m.updateInFlight = false BEFORE
// calling this helper. Skipping the reset would let a stale in-flight
// fetch from a previous context block the new context's fresh fetch
// (the stale response would still arrive and clear the flag, but the
// new context's fetch would have been dropped at the bump site —
// resulting in no glyphs until the next periodic tick).
func (m *Model) maybeRefreshUpdatesCmd() tea.Cmd {
	// The grouped branch runs BEFORE the in-flight guard. It schedules nothing,
	// so the guard has nothing to protect here — and behind the guard the one
	// thing this branch does do (age out the soft warning) was skipped for the
	// whole life of a U scan.
	if m.grouped {
		// Grouped mode owns neither the single cache key this helper looks up
		// nor the single composer a refill would fetch through — updatesCacheKey
		// would resolve to whichever project was drilled last. Nothing is
		// scheduled from here until U scopes a scan to one group. Re-deriving
		// the warning from the visible groups is the one thing this branch does.
		m.syncGroupedUpdatesErr()
		return nil
	}
	if m.updateInFlight {
		return nil
	}
	entry, fresh := m.updatesCacheLookup()
	if fresh {
		if entry.err {
			// Restore the warning text from the cached failure: navigating
			// away clears m.updatesErr, but the cached failure is still the
			// latest ground truth within the error TTL, so re-entry should
			// surface the same warning rather than showing blank glyphs
			// with no explanation.
			m.updatesErr = entry.errMsg
			return nil
		}
		m.updatesErr = ""
		// The verdicts are fresh, but the entry may still be missing the
		// inspect screen's detail rows — a batch was refused while another was
		// running, or one finished under a key the user had already left. This
		// is the second half of that self-heal: refillUpdateDetailsCmd returns
		// nil unless the entry genuinely has no reported batch, so on the
		// ordinary cache hit this is one map read and no fetch.
		//
		// It is deliberately NOT behind autoUpdatesAllowed(), for the same
		// reason the arrival tail is not: the refill can only fire for an entry
		// that already exists under the CURRENT key, and on a read-only key no
		// automatic path can create one — the stale branch below refuses, and
		// so do the statusMsg self-heal and Init(). U is the only thing that
		// can, so a refill here completes that U rather than starting a fetch
		// of its own. Gating it would strand the rows U asked for for the whole
		// 10-minute TTL whenever its batch lost the race with another one.
		return m.refillUpdateDetailsCmd()
	}
	if !m.autoUpdatesAllowed() {
		// Same reasoning as the statusMsg branch: the cached failure has
		// expired and U is the only thing that can refresh it, so the stale
		// warning must not survive into the new visit.
		m.updatesErr = ""
		return nil
	}
	m.updateInFlight = true
	return m.refreshUpdates()
}

// groupUnfoldUpdatesCmd answers a DELIBERATE unfold of one group in the host
// view: a cache-first update scan for that group and nothing else.
//
// It is a SIBLING of maybeRefreshUpdatesCmd rather than a widening of it.
// That helper reads updatesCacheKey() and m.composer — the current context's
// key, degenerate in grouped mode, and the composer grouped mode holds as nil
// by design. Parameterising both would make its three automatic callers
// (containerFetchBatch, the statusMsg self-heal, Init()) each responsible for
// refusing in grouped mode, turning one structural refusal into three that hold
// only by argument.
//
// The trigger deliberately bypasses autoUpdatesAllowed(). That predicate asks
// whether a scan may fire for the CURRENT context with no target named; this
// call names its target.
//
// The guard order below IS the specification:
//
//  1. grouped only, and NOT merely defensive: the ←/→ site is grouped-gated,
//     but the space site is gated on readOnly() ALONE, and a drilled lone
//     group still draws a foldable header, so space DOES reach here off the
//     grouped screen — this guard is what refuses it;
//  2. the group must exist;
//  3. the unmanaged bucket is refused SILENTLY — its cost is unbounded (every
//     leftover container on the host is a distinct image) and unfolding it is an
//     ordinary display action, so a warning would refuse nothing the user asked
//     for. U keeps its manual behaviour there;
//  4. a group with no compose directory is refused SILENTLY, and ABOVE the bind:
//     bindProjComposer raises warnNoComposeDir, which a key pressed only to look
//     at rows must not do;
//  5. the cache FIRST — a fresh entry costs zero network. A success replays that
//     ONE group's verdicts (hydrateUpdatesFor, never hydrateGroupedUpdates, which
//     would touch every other group's column); a failure re-derives the soft
//     warning from the visible groups, and re-clamps: settleFold already clamped
//     one row earlier with m.updatesErr as it found it, and a restored warning
//     costs svcVisibleCount the same footer row m.warning does. The success
//     branch owes nothing — a verdict changes no line count (hasStatusColumns
//     ignores UpdateAvailable on purpose);
//  6. only THEN the scan itself, through scanGroupCmd — whose in-flight guard
//     therefore lands BELOW the cache lookup, inverting maybeRefreshUpdatesCmd's
//     guard-then-lookup order: a cache hit refuses nothing, so it must not warn.
//
// No detail batch follows: detailsCmdFor refuses in grouped mode, so
// detailsInFlight is untouched here.
func (m *Model) groupUnfoldUpdatesCmd(gi int) tea.Cmd {
	if !m.grouped {
		return nil
	}
	if gi < 0 || gi >= len(m.svcGroups) {
		return nil
	}
	g := m.svcGroups[gi]
	if g.proj.Unmanaged {
		return nil
	}
	if !m.operableProject(g.proj) {
		return nil
	}
	if entry, fresh := m.updatesCacheLookupFor(m.projUpdatesCacheKey(g.proj)); fresh {
		if entry.err {
			m.syncGroupedUpdatesErr()
			m.fixSvcOffset()
			return nil
		}
		m.hydrateUpdatesFor(g.proj.Name, entry.results)
		return nil
	}
	return m.scanGroupCmd(g.proj)
}

// scanGroupCmd dispatches an update scan for ONE named group and is the shared
// tail of both grouped triggers: U on the cursor row's group, and
// groupUnfoldUpdatesCmd on a deliberate unfold. Sharing it is structural, not
// tidiness — the sequence carries three obligations no caller should have to
// remember (name the refusal, unbind before staying on the grouped screen, and
// capture the cache key at DISPATCH so a cursor move cannot re-address the
// verdicts), and each was already written out twice.
//
// The in-flight refusal NAMES itself: see warnUpdateScanBusy. U checks the same
// flag one line earlier, ABOVE its grouped branch, so the drilled screen refuses
// through that copy and this one is unreachable from U — the unfold path has no
// such caller-side guard and relies on this one.
//
// The composer is bound, read out and unbound within the call, so grouped mode
// is never left holding one project's composer while the cursor sits on
// another's row.
func (m *Model) scanGroupCmd(proj compose.Project) tea.Cmd {
	if m.updateInFlight {
		m.warning = warnUpdateScanBusy
		m.fixSvcOffset()
		return nil
	}
	// Before the bind, so a failed bind cannot leave a half-addressed key —
	// and it is the key drilled mode uses for the same project, so a scan
	// started here still counts once the user drills in.
	key := m.projUpdatesCacheKey(proj)
	if !m.bindProjComposer(proj) {
		m.unbindGroupedComposer()
		// bindProjComposer names warnNoComposeDir in the warning slot, and that
		// line costs svcVisibleCount a row — every other gated container key
		// re-clamps for the same reason.
		m.fixSvcOffset()
		return nil
	}
	c := m.composer
	m.unbindGroupedComposer()
	m.updateInFlight = true
	return m.refreshUpdatesFor(c, key)
}

// autoUpdatesAllowed reports whether the update check may fire on its own.
// It is false on a read-only composer, where U is the only trigger.
//
// A compose project bounds the check to one service list the user is actively
// managing. The unmanaged view has no such bound: it is derived from
// `docker ps -a`, so every leftover container on the host contributes a
// distinct image, and every image costs one local inspect plus one REGISTRY
// manifest request, run sequentially. Firing that on screen entry would spend
// dozens of round-trips per visit and can exhaust the anonymous Docker Hub
// manifest quota, which then breaks a real docker pull from the same host.
//
// The CLI reaches the same conclusion for the same reason — `list --updates`
// is opt-in — so the read-only screen matches it: the glyph column stays blank
// until the user asks for it, and the `?` overlay already advertises
// `U check updates`.
//
// Grouped mode is refused for the same reason and one more: it has no single
// composer and no single cache key, so an automatic scan there would fan out
// across every project on the host at once.
//
// TWO helpers bypass this predicate, and both do it by naming their target: U's
// grouped branch and groupUnfoldUpdatesCmd. What the predicate answers is
// whether a scan may fire for the CURRENT context with nothing named — so a
// scoped scan is not the case it refuses. Anything ADDED here that fires without
// naming a group is.
func (m Model) autoUpdatesAllowed() bool {
	return !m.readOnly() && !m.grouped
}

// refreshTick returns a Cmd that fires a refreshTickMsg after
// statsRefreshInterval. The handler always reschedules another tick so this
// runs forever as a singleton — there is never more than one pending tick
// because every fired tick is replaced by exactly one new one.
//
// In tests, callers can set m.tickCmdOverride to substitute a non-blocking Cmd
// (avoids leaving a real 5s tea.Tick goroutine running for each test). Production
// code never sets this field — it always falls through to tea.Tick below.
func (m Model) refreshTick() tea.Cmd {
	if m.tickCmdOverride != nil {
		return m.tickCmdOverride()
	}
	return tea.Tick(statsRefreshInterval, func(time.Time) tea.Msg {
		return refreshTickMsg{}
	})
}

func (m Model) loadServices() tea.Cmd {
	ctx := m.ctx
	c := m.composer
	session := m.statusSession
	return func() tea.Msg {
		services, err := c.ListServices(ctx)
		if err != nil {
			return servicesMsg{err: err, session: session}
		}
		status, err := c.ContainerStatus(ctx)
		if err != nil {
			return servicesMsg{err: err, session: session}
		}
		return servicesMsg{services: services, status: status, session: session}
	}
}

// allVisibleSelected reports whether every UNFOLDED selectable row is ticked. It
// is the toggle DIRECTION for `a`, so it walks exactly what that key writes.
//
// Fold every group and the walk yields nothing, so this returns false. That
// costs nothing: the `a` handler runs the same empty walk and refuses with
// warnAllSelectableFolded instead of writing.
func (m Model) allVisibleSelected() bool {
	any, all := false, true
	m.eachUnfoldedSelectableRef(func(r svcRef) bool {
		any = true
		if !m.selected[r.key] {
			all = false
			return false
		}
		return true
	})
	return any && all
}

// selectedContainers returns the selection as BARE service names. It is the
// boundary: the qualified keys the Model stores never reach runner or compose,
// which address services by the name docker compose knows them by.
func (m Model) selectedContainers() []string {
	var result []string
	m.eachSelectableRef(func(r svcRef) bool {
		if m.selected[r.key] {
			result = append(result, r.name)
		}
		return true
	})
	return result
}

func (m Model) selectedCount() int {
	count := 0
	m.eachSelectableRef(func(r svcRef) bool {
		if m.selected[r.key] {
			count++
		}
		return true
	})
	return count
}

// selectableCount is the title's denominator: how many rows carry a checkbox.
func (m Model) selectableCount() int {
	n := 0
	m.eachSelectableRef(func(svcRef) bool {
		n++
		return true
	})
	return n
}

// clearSearch resets all container-search state back to its zero value. Called
// on every transition that leaves screenSelectContainers, so a committed search
// can never carry stale indices into svcEntries.
func (m *Model) clearSearch() {
	m.searching = false
	m.searchQuery = ""
	m.searchMatches = nil
	m.searchReturn = 0
	m.searchReturnID = svcRowID{}
	m.searchInput.SetValue("")
	m.searchInput.Blur()
}

// cycleMatch moves svcCursor to the next (forward) or previous (!forward) match
// in m.searchMatches, wrapping around at the boundaries. It is a no-op when there
// is no committed search (searchQuery == "" or no matches). searchMatches is kept
// in ascending index order by computeMatches, which this relies on.
//
// Two cases:
//   - on-match: the cursor currently sits on a match — step ±1 through the match
//     list with wrap-around (last→first for forward, first→last for backward).
//   - off-match: the cursor sits between matches (after a manual j/k) — forward
//     jumps to the first match STRICTLY AFTER the cursor (wrapping to the first
//     match when the cursor is past all matches), backward to the first match
//     STRICTLY BEFORE (wrapping to the last match when the cursor is before all).
func (m *Model) cycleMatch(forward bool) {
	if m.searchQuery == "" || len(m.searchMatches) == 0 {
		return
	}

	// Locate the cursor within the (ascending) match list.
	pos := -1
	for i, idx := range m.searchMatches {
		if idx == m.svcCursor {
			pos = i
			break
		}
	}

	n := len(m.searchMatches)
	if pos >= 0 {
		// On a match: step ±1 with wrap-around.
		if forward {
			pos = (pos + 1) % n
		} else {
			pos = (pos - 1 + n) % n
		}
		m.svcCursor = m.searchMatches[pos]
		m.fixSvcOffset()
		return
	}

	// Off-match: find the neighbouring match relative to the cursor.
	if forward {
		// First match strictly after the cursor; wrap to the first match.
		for _, idx := range m.searchMatches {
			if idx > m.svcCursor {
				m.svcCursor = idx
				m.fixSvcOffset()
				return
			}
		}
		m.svcCursor = m.searchMatches[0]
	} else {
		// First match strictly before the cursor; wrap to the last match.
		for i := n - 1; i >= 0; i-- {
			if m.searchMatches[i] < m.svcCursor {
				m.svcCursor = m.searchMatches[i]
				m.fixSvcOffset()
				return
			}
		}
		m.svcCursor = m.searchMatches[n-1]
	}
	m.fixSvcOffset()
}

// searchCounter renders the "(i/N)" match position for the search bar. When the
// cursor sits on a match, i is its 1-based position within searchMatches; when
// the cursor is off all matches (after a manual j/k), it shows "(N matches)"
// (or the singular "(1 match)" when exactly one match exists) instead of a bogus
// index. Returns "(no match)" when the query matched nothing.
func (m Model) searchCounter() string {
	n := len(m.searchMatches)
	if n == 0 {
		return "(no match)"
	}
	for pos, idx := range m.searchMatches {
		if idx == m.svcCursor {
			return fmt.Sprintf("(%d/%d)", pos+1, n)
		}
	}
	if n == 1 {
		return "(1 match)"
	}
	return fmt.Sprintf("(%d matches)", n)
}

// computeMatches returns the ROW indices of the service entries whose names
// contain query as a case-insensitive substring, in ascending order (cycleMatch
// relies on that ordering). Group headers never match: search jumps between
// services, and a header carries no service to jump to. An empty query returns
// nil so callers can treat "no query" and "no matches" distinctly. Pure — used
// by the container-screen search (search & jump).
func computeMatches(entries []svcEntry, query string) []int {
	if query == "" {
		return nil
	}
	q := strings.ToLower(query)
	var matches []int
	for i, e := range entries {
		if e.kind != entryService {
			continue
		}
		if strings.Contains(strings.ToLower(e.name), q) {
			matches = append(matches, i)
		}
	}
	return matches
}

// unfoldSearchMatches opens every folded group that owns a service matching the
// query, and reports whether any fold changed.
//
// A folded group contributes no service ROW, and computeMatches walks rows — so
// without this a `/db` over a folded group reports "(no match)" for a service
// that is plainly on the host, with no signal that the query was scoped to the
// open groups. Search is a jump, so the row it jumps to has to exist.
//
// The unfold is NOT undone when the search is cancelled: the user asked to see
// that row, and re-hiding it under them would be the more surprising move.
func (m *Model) unfoldSearchMatches(query string) bool {
	if query == "" {
		return false
	}
	q := strings.ToLower(query)
	changed := false
	for gi := range m.svcGroups {
		if !m.svcGroups[gi].folded {
			continue
		}
		for _, name := range m.svcGroups[gi].services {
			if strings.Contains(strings.ToLower(name), q) {
				m.svcGroups[gi].folded = false
				changed = true
				break
			}
		}
	}
	return changed
}

// hasStatusColumns returns true if any service in any group has non-empty Created, Uptime,
// Ports, or stats data, OR if stats have been requested for the current container-screen
// entry. The statsRequested short-circuit ensures CPU/Mem column captions render from the
// first frame instead of popping in a call later, when the host-wide docker stats returns.
// The stats branch must match the render predicate in viewSelectContainers
// (map-presence + running) so svcVisibleCount and the captions row stay in sync.
func (m Model) hasStatusColumns() bool {
	if m.statsRequested {
		return true
	}
	found := false
	m.eachSvcRef(func(r svcRef) bool {
		if st, ok := m.svcStatus[r.key]; ok {
			if st.Created != "" || st.Uptime != "" || len(st.Ports) > 0 {
				found = true
				return false
			}
			// An available update on its own should not change the header-line
			// count (it's rendered inline next to the name, not as a separate
			// column). The Service captions row is governed by the other
			// columns; if none of those are present, no captions row is shown.
		}
		if _, ok := m.stats[r.key]; ok && m.svcStatus[r.key].Running {
			found = true
			return false
		}
		return true
	})
	return found
}

// hasServices reports whether any group owns at least one service. Fold state is
// irrelevant: a folded group still owns its services.
func (m Model) hasServices() bool {
	any := false
	m.eachSvcRef(func(svcRef) bool {
		any = true
		return false
	})
	return any
}

// svcVisibleCount returns the number of services that fit in the terminal.
// Header: breadcrumb + titleStyle MarginBottom blank + gap/indicator = 3 lines,
// plus 1 more when column captions are shown.
// Footer: 3 lines with a one-line help text, 4 when it wraps to two — the same
// count in every search state and while confirming (containerFooter decides it).
// Warning adds 1 extra line; an active stats/updates soft-warning adds 1 more.
// The count is in ROWS (svcEntries), so a group header consumes one just like a
// service does.
// When m.height is 0 (no WindowSizeMsg received), returns len(m.svcEntries) for backward compat.
func (m Model) svcVisibleCount() int {
	if m.height == 0 {
		return len(m.svcEntries)
	}

	// headerLines: breadcrumb (1) + titleStyle MarginBottom space-line (1) + gap/indicator (1) = 3
	// +1 when column captions (Created/Uptime) are displayed
	headerLines := 3
	if m.hasStatusColumns() {
		headerLines++
	}

	// Footer layout (both branches): gap-or-indicator (1) + helpStyle MarginTop
	// space-line (1) + footer text (1) = 3. The reserved search-bar line does
	// NOT add a physical row: it is written as `gap + searchBarLine()` with no
	// trailing newline immediately before `helpStyle.Render(...)`, and
	// helpStyle's MarginTop(1) prepends a full-width blank — the bar content and
	// that blank land on the SAME physical line (empirically verified against a
	// windowed 30-service render; the footer occupies 3 rows: indicator, the
	// merged bar+margin line, and the help text). Counting the bar separately
	// over-reserved one row versus the pre-search baseline and left a blank line
	// of slack at the bottom of the terminal. The list height stays constant
	// across search-idle / searching / committed / confirming for two reasons:
	// the merged bar+margin line is present in every state (blank while
	// confirming, with the confirm prompt taking the footer-text slot), and the
	// footer-text slot itself is always containerFooterLines() — which is
	// derived from the idle footer alone and padded out in the other states.
	var footerLines int
	if m.confirming {
		// gap-or-indicator (1) + helpStyle MarginTop space-line (1) + the confirm
		// prompt, padded by the renderer to the same line count the help footer
		// would occupy at this width. Reading that count from
		// containerFooterLines() keeps the confirm state the same height as the
		// idle one: hard-coding 3 here shows one row MORE than idle at every
		// width where the footer wraps.
		footerLines = 2 + m.containerFooterLines()
	} else {
		// gap-or-indicator (1) + helpStyle MarginTop space-line (1) + the help
		// text itself (1 when it fits on one line, 2 when it wraps). The count
		// comes from containerFooterLines(), which containerFooter() also pads
		// every state out to, so the reservation always matches what is drawn.
		footerLines = 2 + m.containerFooterLines()
		if m.warning != "" {
			footerLines++ // warning line
		}
		// Soft-warning slot priority: svcErr > statsErr > updatesErr. svcErr
		// early-returns from the renderer so it doesn't appear here; statsErr
		// and updatesErr are mutually exclusive in the renderer too, so the
		// footer reserves at most one line for the active warning.
		if m.statsErr != nil || m.updatesErr != "" {
			footerLines++ // soft-fail warning line
		}
	}

	visible := m.height - headerLines - footerLines
	if visible < 1 {
		visible = 1
	}
	if visible > len(m.svcEntries) {
		visible = len(m.svcEntries)
	}
	return visible
}

// fixServerCursor clamps serverCursor to a valid selectable entry after
// serverEntries has been rebuilt (e.g. after settings add/edit/delete).
func (m *Model) fixServerCursor() {
	if len(m.serverEntries) == 0 {
		m.serverCursor = 0
		return
	}
	if m.serverCursor >= len(m.serverEntries) {
		m.serverCursor = len(m.serverEntries) - 1
	}
	// If cursor landed on a group header, move to nearest selectable
	if m.serverEntries[m.serverCursor].kind == entryGroupHeader {
		// Try forward first
		next := nextSelectable(m.serverEntries, m.serverCursor)
		if next != m.serverCursor {
			m.serverCursor = next
		} else {
			m.serverCursor = prevSelectable(m.serverEntries, m.serverCursor)
		}
	}
}

// fixSvcOffset adjusts svcOffset so that svcCursor is within the visible window.
//
// Every gated container key calls it before returning: the dispatch clears
// m.warning above the switch, which frees a footer row and changes how many
// service rows fit.
func (m *Model) fixSvcOffset() {
	visible := m.svcVisibleCount()

	// Cursor moved below visible window
	if m.svcCursor >= m.svcOffset+visible {
		m.svcOffset = m.svcCursor - visible + 1
	}
	// Cursor moved above visible window
	if m.svcCursor < m.svcOffset {
		m.svcOffset = m.svcCursor
	}
	// Clamp offset
	maxOffset := len(m.svcEntries) - visible
	if maxOffset < 0 {
		maxOffset = 0
	}
	if m.svcOffset > maxOffset {
		m.svcOffset = maxOffset
	}
}

// currentProject describes the project the container screen is showing. It is
// the group identity behind the single-group shape: name and config dir come
// from the drill-in (or the local fast track), and Unmanaged mirrors the
// composer, so the synthetic unmanaged bucket is recognisable as a group like
// any other.
func (m Model) currentProject() compose.Project {
	return compose.Project{Name: m.projName, ConfigDir: m.projDir, Unmanaged: m.readOnly()}
}

// setSingleGroup installs services as the one and only group on the container
// screen. It is the single writer of svcGroups/svcEntries on the drilled path:
// the services slice must already be sorted, since the row order is the group's
// order.
//
// A nil slice means "no project loaded" (the screen renders its loading state),
// so it clears the group state instead of installing an empty group. An empty
// but non-nil slice is a real project that owns no services.
//
// The names are sanitized here for the same reason buildSvcGroups sanitizes
// its own: on the unmanaged screen this slice is container names, and on a
// drilled compose project the status map that pairs with it is keyed by the
// service LABEL. One safe form on both sides, matching the qualified keys
// svcKey produces. See sanitizeName.
func (m *Model) setSingleGroup(services []string) {
	if services == nil {
		m.clearSvcGroups()
		return
	}
	safe := make([]string, 0, len(services))
	for _, s := range services {
		safe = append(safe, sanitizeName(s))
	}
	m.svcGroups = []svcGroup{{proj: m.currentProject(), services: safe}}
	m.svcEntries = rebuildSvcEntries(m.svcGroups)
}

// enterGroupedContainers lands on the grouped host view and returns its load
// batch. Every landing site goes through it, so the ONE-TIME reset — cursor,
// selection, search, per-project identity — lives in exactly one place. That
// is what lets the servicesMsg grouped branch PRESERVE the same state on the
// periodic reload, which is the same message arriving every 5 seconds.
func (m *Model) enterGroupedContainers() tea.Cmd {
	m.screen = screenSelectContainers
	m.grouped = true
	// No single composer serves a whole host, so grouped mode holds none. The
	// capability type-asserts (Inspector, ExecProvider, ConfigProvider,
	// RollbackPreparer) all read nil as "not available", which is exactly the
	// inert behaviour the grouped screen wants until an action key binds one
	// from the cursor's group.
	m.composer = nil
	m.projName = ""
	m.projDir = ""
	m.drilledFromHost = false
	m.clearContainerScreen()
	// AFTER the clear above, which drops the flag with the rows it names.
	// See groupFoldPending.
	m.groupFoldPending = true
	m.confirming = false
	m.pendingExec = false
	m.warning = ""
	m.clearSearch()
	m.clearWaitState()
	m.rollbackSnapshot = nil
	m.rollbackTargets = nil
	m.rollbackProj = compose.Project{}
	m.rollbackCleanup = nil
	m.bumpFetchSessions()
	m.statsRequested = true
	m.refreshInFlight = true
	// Reset before the batch below, for the same reason every other
	// context-change site does: the session bump invalidated any pending
	// updatesMsg, and a leaked in-flight flag would refuse the next fetch.
	m.updateInFlight = false
	m.updatesErr = ""
	return m.loadGroups()
}

// bindCursorComposer binds the action-time composer for the cursor row's group
// and reports whether one is now in hand. Grouped mode deliberately holds no
// composer between actions — that nil is what keeps every capability assert
// inert — so the read keys (l, x, i, c) bind one at press time. The ROW decides
// which: two projects on one screen have two different composers, and the
// model's own project identity is empty in grouped mode.
//
// Drilled mode already holds the right composer, so it is a pure pass-through
// there; every caller can therefore call it unconditionally.
func (m *Model) bindCursorComposer() bool {
	if !m.grouped {
		return true
	}
	g, ok := m.cursorGroup()
	if !ok {
		return false
	}
	return m.bindProjComposer(g.proj)
}

// operableProject reports whether a composer may be built for proj at all.
//
// It is a GROUPED-mode rule only. The drilled screen's local fast track
// legitimately runs with an empty ConfigDir — compose finds the file in the
// directory the user launched cdeploy in, which IS the project. A grouped row
// with no ConfigDir is a different thing: buildSvcGroups synthesised it from
// the host status map because the project list did not report it, so there is
// no directory behind it and cwd is somebody else's project. The unmanaged
// bucket is always operable: its composer is the host-wide one, which needs no
// directory.
func (m Model) operableProject(proj compose.Project) bool {
	if !m.grouped || proj.Unmanaged {
		return true
	}
	return proj.ConfigDir != ""
}

// bindProjComposer is bindCursorComposer's addressed twin: it binds the
// action-time composer for a NAMED project rather than the cursor's. The
// operation keys need it because a batch is decided by the SELECTION, which may
// sit in a group the cursor has since left.
//
// It is also the single refusal point for a group with no compose directory:
// every key that acts on a project goes through it, and it names the reason in
// the warning slot rather than going silently inert — an unexplained dead key
// is the failure the footer/overlay rules exist to prevent.
func (m *Model) bindProjComposer(proj compose.Project) bool {
	if !m.grouped {
		return true
	}
	if !m.operableProject(proj) {
		m.warning = warnNoComposeDir
		return false
	}
	if m.composerFactory == nil {
		return false
	}
	c := m.composerFactory(proj)
	if c == nil {
		return false
	}
	m.composer = c
	return true
}

// unbindGroupedComposer drops the action-time composer. Every path that binds
// one and then stays on (or returns to) the grouped screen calls it, so grouped
// mode is never left holding one project's composer while the cursor sits on
// another's row. A no-op in drilled mode, where the composer is the screen's
// own and must survive.
func (m *Model) unbindGroupedComposer() {
	if m.grouped {
		m.composer = nil
	}
}

// drillIntoGroup leaves the grouped host view for the single-project screen.
// The group's own composer replaces the nil grouped mode holds, so the write
// ops, config and rollback all come back, and loadServices replaces the rows
// with the full compose service list — including services that were never
// created, which the host-wide `docker ps` behind the grouped view cannot see.
//
// The group's existing rows are installed first so the screen paints the
// project the user just picked instead of a "Loading services..." frame; the
// reload overwrites them a moment later. svcStatus and stats are kept for the
// same reason: their keys are qualified by project, so the drilled group's
// entries are already correct and the intervening frame carries live data.
func (m *Model) drillIntoGroup(gi int) tea.Cmd {
	if gi < 0 || gi >= len(m.svcGroups) || m.composerFactory == nil {
		return nil
	}
	g := m.svcGroups[gi]
	if !m.operableProject(g.proj) {
		// A group with no compose directory would drill into a screen whose
		// every read runs `docker compose` in cdeploy's own working directory.
		m.warning = warnNoComposeDir
		m.fixSvcOffset()
		return nil
	}
	c := m.composerFactory(g.proj)
	if c == nil {
		return nil
	}
	m.grouped = false
	// This site does not call clearContainerScreen, so it disarms the four
	// grouped-landing one-shots and the two lone-visit fields by hand.
	m.groupFoldPending = false
	m.groupCursorPending = svcRowID{}
	m.loneLandingSkip = false
	m.loneAutoDrill = false
	m.loneDrilled = false
	m.loneHostServices = nil
	// Drill-IN is the only place the host's fold layout can still be read:
	// setSingleGroup below replaces the groups that carry it. See
	// groupFoldRestore.
	m.groupFoldRestore = make(map[string]bool, len(m.svcGroups))
	for _, sg := range m.svcGroups {
		m.groupFoldRestore[sg.proj.Name] = sg.folded
	}
	// The selection is captured here for the narrower reason that the reset
	// below drops it. Its keys are already qualified and sanitized, so they
	// survive the round trip as they are; pruneSelection drops the ones whose
	// service went away while the user was inside a project.
	//
	// CLONED, not aliased: the reset below reassigns m.selected rather than
	// emptying it in place, so an alias would survive today and stop surviving
	// the moment that line becomes clear(m.selected).
	m.groupSelectionRestore = nil
	if len(m.selected) > 0 {
		m.groupSelectionRestore = maps.Clone(m.selected)
	}
	// The grouped view is the parent screen from here on: canGoBack and the
	// footer's back label both read drilledFromHost on the drilled screen.
	m.drilledFromHost = true
	m.composer = c
	m.projName = g.proj.Name
	m.projDir = g.proj.ConfigDir
	m.selected = make(map[string]bool)
	m.svcCursor = 0
	m.svcOffset = 0
	m.confirming = false
	m.pendingExec = false
	m.svcReloadPending = false
	m.warning = ""
	m.svcErr = nil
	m.updatesErr = ""
	m.rollbackSnapshot = nil
	m.rollbackTargets = nil
	m.rollbackProj = compose.Project{}
	// Drilling in is a context change, and search is ephemeral across every one.
	m.clearSearch()
	m.clearWaitState()
	// AFTER the identity above: setSingleGroup derives the group from
	// currentProject(), which reads projName, projDir and the composer.
	m.setSingleGroup(g.services)
	m.bumpFetchSessions()
	m.statsRequested = true
	m.refreshInFlight = true
	// Reset before the batch below, like every other context-change site: the
	// session bump invalidated any pending updatesMsg, and a leaked in-flight
	// flag would refuse the next fetch.
	m.updateInFlight = false
	return m.containerFetchBatch(true)
}

func missingServices(want, listed []string) []string {
	have := make(map[string]bool, len(listed))
	for _, s := range listed {
		have[sanitizeName(s)] = true
	}
	var missing []string
	for _, s := range want {
		if !have[s] {
			missing = append(missing, s)
		}
	}
	return missing
}

// backToServerScreen is the esc body of the grouped host view, the one screen
// that sits directly under the server picker. It restores the local callbacks,
// drops the remote connection and clears every piece of downstream state, per
// the backward-navigation cleanup discipline — a stale closure or a stale
// project identity here is the failure mode that rule exists for. Its one async
// caller is the lone-landing skip in the grouped servicesMsg branch.
func (m *Model) backToServerScreen() tea.Cmd {
	disconnectFn := m.disconnectFunc
	m.screen = screenSelectServer
	m.grouped = false
	m.serverName = ""
	m.serverHost = ""
	m.serverColor = ""
	m.disconnectFunc = nil
	m.quitting = false
	m.projectLoader = m.localProjectLoader
	m.composerFactory = m.localFactory
	m.composer = nil
	m.bumpFetchSessions()
	m.refreshInFlight = false
	m.updateInFlight = false
	m.updatesErr = ""
	m.projName = ""
	m.projDir = ""
	m.drilledFromHost = false
	m.clearContainerScreen()
	m.rollbackSnapshot = nil
	m.rollbackTargets = nil
	m.rollbackProj = compose.Project{}
	m.rollbackCleanup = nil
	m.clearSearch()
	m.clearWaitState()
	if disconnectFn != nil {
		return func() tea.Msg {
			_ = disconnectFn()
			return disconnectDoneMsg{}
		}
	}
	return nil
}

// setGroups installs the grouped host view's row state. It is the grouped twin
// of setSingleGroup and the only writer of svcGroups on that path.
//
// The nil-versus-empty distinction is load-bearing and belongs to svcGroups
// alone: a NIL groups slice means "nothing loaded" (the screen renders its
// loading state), while an EMPTY but non-nil one is a real host with no
// projects and no containers, which must render as an empty list rather than
// claim to still be loading for ever.
func (m *Model) setGroups(groups []svcGroup) {
	if groups == nil {
		m.clearSvcGroups()
		return
	}
	m.svcGroups = groups
	m.svcEntries = rebuildSvcEntries(groups)
}

// bumpFetchSessions invalidates every fetch a previous context left in flight:
// the status/list fetch, the stats fetch, the update scan and the R snapshot
// read. Seven context-change sites owe exactly these four lines.
//
// statusSession and statsSession in particular MUST move together, because the
// grouped cycle CROSSES them: loadGroups' arrival passes its statusSession gate
// and then chains a stats fetch stamped statsSession. A site bumping only one
// has that chained statsMsg dropped at a gate which does NOT clear
// refreshInFlight — the fetch guard latches and the 5-second refresh dies for
// the rest of the visit. One helper makes the pairing structural.
//
// The two lone rollbackFetchSession bumps (the R keypress, the connect-failure
// path) are NOT this: they invalidate one fetch without changing context.
func (m *Model) bumpFetchSessions() {
	m.statsSession++
	m.statusSession++
	m.updatesSession++
	m.rollbackFetchSession++
}

// clearContainerScreen drops every row-derived piece of container-screen state:
// the groups and entries, the status/stats maps keyed off them, the soft stats
// error, the primary error, the selection and the cursor/window position.
//
// It is ONE helper because four departure sites owe exactly these lines, and
// CLAUDE.md names departure-site cleanup as the repo's most fragile invariant —
// four hand-maintained copies is precisely how a new field ends up cleared at
// three of them. Site-specific state (project identity, sessions, callbacks,
// search, wait) stays at the site.
//
// The six one-shots it carries — svcReloadPending, groupFoldPending,
// groupCursorPending, loneLandingSkip, loneAutoDrill and loneHostServices —
// are row-derived like the rest: each names a payload for rows this call just
// dropped. The two drill-in snapshots go with them for a second reason:
// groupFoldRestore and groupSelectionRestore both name ONE host's projects, so
// leaving either standing would apply one host's folds — or one host's ticked
// services — to another's projects of the same name.
//
// enterGroupedContainers re-arms groupFoldPending AFTER calling this, which is
// what makes the landing fold survive its own cleanup; the drill-out site
// carries groupCursorPending and both snapshots over the same way.
func (m *Model) clearContainerScreen() {
	m.clearSvcGroups()
	m.svcReloadPending = false
	m.groupFoldPending = false
	m.groupCursorPending = svcRowID{}
	m.loneLandingSkip = false
	m.loneAutoDrill = false
	m.loneDrilled = false
	m.loneHostServices = nil
	m.groupFoldRestore = nil
	m.groupSelectionRestore = nil
	m.svcStatus = nil
	m.stats = nil
	m.statsErr = nil
	m.svcErr = nil
	m.selected = make(map[string]bool)
	m.svcCursor = 0
	m.svcOffset = 0
}

// clearSvcGroups wipes the container screen's row state. Every departure site
// that drops the service list calls it, so groups and entries can never outlive
// the services they were derived from.
func (m *Model) clearSvcGroups() {
	m.svcGroups = nil
	m.svcEntries = nil
}

// drilledServices is the single drilled group's own service list. Drilled mode
// installs exactly one group, so it is that group's slice; anything else (the
// grouped host view, or no rows at all) has no single project to answer for and
// yields nil.
func (m Model) drilledServices() []string {
	if len(m.svcGroups) != 1 {
		return nil
	}
	return m.svcGroups[0].services
}

// cursorRowID names the row under the cursor by identity, for a caller about to
// rebuild the row list. Paired with restoreCursorRow: capture BEFORE the
// rebuild, restore after.
func (m Model) cursorRowID() svcRowID {
	return rowIDAt(m.svcEntries, m.svcGroups, m.svcCursor)
}

// restoreCursorRow re-anchors the cursor on the row id names, falling back to a
// clamp when that row is gone.
//
// The grouped reload is the 5-second refresh, and its row list is derived from
// a live `docker ps`: a container started or removed ANYWHERE on the host, or a
// project whose last container disappeared, inserts or deletes rows and slides
// every index below it. An index-only survival therefore slid the cursor onto
// another service — or another project's header — without a keystroke, and the
// cursor addresses drill-in, l/i/c/U and (through the empty-selection rule) the
// whole-project d/r/s. Selection and fold state already survive by identity;
// this is the third piece of user state doing the same.
func (m *Model) restoreCursorRow(id svcRowID) {
	if i, ok := indexOfRowID(m.svcEntries, m.svcGroups, id); ok {
		m.svcCursor = i
	}
	m.clampSvcCursor()
}

// clampSvcCursor pulls the cursor back inside svcEntries. The grouped reload is
// also the periodic refresh, so the row count can shrink under a cursor that
// was valid a moment ago — fixSvcOffset only moves the WINDOW, never the
// cursor, so it cannot do this job.
func (m *Model) clampSvcCursor() {
	if m.svcCursor >= len(m.svcEntries) {
		m.svcCursor = len(m.svcEntries) - 1
	}
	if m.svcCursor < 0 {
		m.svcCursor = 0
	}
}

// applyPendingGroupFold spends the landing one-shot and settles the fold layout
// the payload lands under. Only a payload the user actually SAW rows from
// spends it, and the two nearly-identical cases below are the reason that
// distinction matters:
//
//   - a payload carrying ONE group spends the flag. The landing frame the user
//     saw was that group's rows, so a host that later gains a second project
//     must not fold under an ordinary reload. It stays OPEN unless a drill-in
//     snapshot says otherwise — see the two helpers below.
//   - a payload carrying ZERO groups keeps the flag armed, and the snapshot
//     with it. buildSvcGroups always returns a non-nil slice, so an empty one
//     is a real answer — a docker host with nothing up, or a remote box whose
//     containers start a few seconds after the connect. The user saw no rows,
//     so the landing has not happened yet; the first payload that brings rows
//     still folds them.
//
// A drill-out is the ONE landing carrying groupFoldRestore, and the branch asks
// exactly that: was a snapshot TAKEN? A size test asks a different question —
// an empty non-nil map would fall through to the blanket fold, whose lone-group
// carve-out leaves a group OPEN where the snapshot's !seen rule folds it.
func (m *Model) applyPendingGroupFold() {
	if !m.groupFoldPending || len(m.svcGroups) == 0 {
		return
	}
	m.groupFoldPending = false
	restore := m.groupFoldRestore
	m.groupFoldRestore = nil
	if restore != nil {
		m.restoreGroupFold(restore)
		return
	}
	m.foldGroupsForLanding()
}

// restoreGroupFold puts the host view back in the layout the drill-in captured.
// A project the snapshot does not name lands FOLDED: it appeared while the user
// was inside another project, and the host view is compact by default. A LONE
// group honours the snapshot, where the blanket landing fold refuses to close
// one — groupsHaveHeaders keeps a folded lone group's header, so the row that
// unfolds it again is still on screen.
//
// setGroups already built the entries from the unfolded state, so the fold has
// to rebuild them.
func (m *Model) restoreGroupFold(snapshot map[string]bool) {
	for i := range m.svcGroups {
		folded, seen := snapshot[m.svcGroups[i].proj.Name]
		m.svcGroups[i].folded = folded || !seen
	}
	m.svcEntries = rebuildSvcEntries(m.svcGroups)
}

// foldGroupsForLanding folds the whole host view on a landing that carries no
// snapshot. A LONE group is left open: folding it leaves one header and nothing
// else on screen, hiding the whole host to summarise one project.
func (m *Model) foldGroupsForLanding() {
	if len(m.svcGroups) == 1 {
		return
	}
	m.setAllFolded(true)
	m.svcEntries = rebuildSvcEntries(m.svcGroups)
}

// applyPendingGroupSelection puts the host view's ticked services back after a
// drill-out. It is the selection half of applyPendingGroupFold and obeys the
// same zero-group rule for the same reason: a payload with no groups is not the
// landing, so the snapshot survives until rows arrive rather than being eaten
// by a host that was merely slow to answer.
//
// The map is handed over rather than copied — nothing else holds it once the
// field is cleared — and pruneSelection, which runs below the call site, drops
// the keys whose service disappeared while the user was inside a project.
func (m *Model) applyPendingGroupSelection() {
	if m.groupSelectionRestore == nil || len(m.svcGroups) == 0 {
		return
	}
	m.selected = m.groupSelectionRestore
	m.groupSelectionRestore = nil
}

// takePendingGroupCursor spends the one-shot drill-out cursor target and
// reports the row the grouped payload must aim at.
//
// It follows applyPendingGroupFold's zero-group rule: a payload with no groups
// is not the landing — a remote host whose containers appear a few seconds
// after the connect sends one — so the target survives until rows arrive.
func (m *Model) takePendingGroupCursor() (svcRowID, bool) {
	if !m.groupCursorPending.ok() || len(m.svcGroups) == 0 {
		return svcRowID{}, false
	}
	id := m.groupCursorPending
	m.groupCursorPending = svcRowID{}
	return id, true
}

// setAllFolded writes one fold state across every group. It rebuilds nothing:
// both callers settle the row list themselves, and they settle it differently.
func (m *Model) setAllFolded(folded bool) {
	for i := range m.svcGroups {
		m.svcGroups[i].folded = folded
	}
}

// foldGroupAt sets one group's fold state and settles what the rebuild
// invalidates. Every fold key goes through it — space on a header, ← and → —
// so the five-step sequence has one home.
//
// A fold that changes nothing settles nothing: ← and → are directional, so
// they land on an already-folded (already-open) group routinely, and re-aiming
// the cursor at the header there would move it for a keypress that did not
// change the screen.
//
// It reports whether the call OPENED the group, which is what makes the
// deliberate-unfold update scan structural rather than a guard every caller has
// to remember: only space-on-a-header and → reach this function, while every
// path that must stay inert (z, the landing fold, the drill-out restore, the
// search unfold) writes the fold flags without it. A no-op — out of range, or
// the requested state already in place — reports false, so a → on an already
// open group and a fold in either direction fetch nothing.
func (m *Model) foldGroupAt(gi int, folded bool) bool {
	if gi < 0 || gi >= len(m.svcGroups) || m.svcGroups[gi].folded == folded {
		m.fixSvcOffset()
		return false
	}
	m.svcGroups[gi].folded = folded
	m.settleFold(gi)
	return !folded
}

// toggleGroupFold flips one group's fold state and reports whether that OPENED
// it. It exists so no caller has to index svcGroups to read the current state
// and hand back its negation, which would put an unguarded lookup in front of
// foldGroupAt's own bounds check.
func (m *Model) toggleGroupFold(gi int) bool {
	if gi < 0 || gi >= len(m.svcGroups) {
		m.fixSvcOffset()
		return false
	}
	return m.foldGroupAt(gi, !m.svcGroups[gi].folded)
}

// foldAllGroups writes one fold state across every group and settles the rows,
// aiming the cursor at the group it was already in.
func (m *Model) foldAllGroups(folded bool) {
	aim := -1
	if gi, ok := m.cursorGroupIdx(); ok {
		aim = gi
	}
	m.setAllFolded(folded)
	m.settleFold(aim)
}

// toggleSelectAll ticks every unfolded selectable row, or clears them when they
// are already ticked, and reports whether it wrote anything. A false means the
// walk was empty — every selectable row is folded away — which is the caller's
// cue to refuse rather than report a selection it did not make.
func (m *Model) toggleSelectAll() bool {
	selecting := !m.allVisibleSelected()
	wrote := false
	m.eachUnfoldedSelectableRef(func(r svcRef) bool {
		wrote = true
		m.selected[r.key] = selecting
		return true
	})
	return wrote
}

// anyGroupUnfolded reports whether any group is currently open.
func (m Model) anyGroupUnfolded() bool {
	for _, g := range m.svcGroups {
		if !g.folded {
			return true
		}
	}
	return false
}

// settleFold rebuilds the rows a fold renumbered and re-anchors everything that
// indexes them: searchMatches holds ROW indices, and the row under the cursor is
// gone whenever a group closes from one of its service rows.
func (m *Model) settleFold(aimGroup int) {
	m.svcEntries = rebuildSvcEntries(m.svcGroups)
	m.searchMatches = computeMatches(m.svcEntries, m.searchQuery)
	m.aimCursorAtGroupHeader(aimGroup)
	m.clampSvcCursor()
	m.fixSvcOffset()
}

// aimCursorAtGroupHeader puts the cursor on the group's own header, the row the
// user is still looking at once its services are hidden. A miss is a real
// state, not a bug — a lone unfolded group emits no header (groupsHaveHeaders)
// — so the clamp that follows settles it instead.
func (m *Model) aimCursorAtGroupHeader(gi int) {
	for i, e := range m.svcEntries {
		if e.kind == entrySvcGroupHeader && e.groupIdx == gi {
			m.svcCursor = i
			return
		}
	}
}

// pruneSelection drops selected keys whose service no longer exists. The
// grouped reload runs every 5 seconds, so a service removed on the host would
// otherwise stay silently selected and enter the next operation's batch.
func (m *Model) pruneSelection() {
	if len(m.selected) == 0 {
		return
	}
	live := make(map[string]bool, len(m.selected))
	m.eachSvcRef(func(r svcRef) bool {
		live[r.key] = true
		return true
	})
	for key := range m.selected {
		if !live[key] {
			delete(m.selected, key)
		}
	}
}

func sortServices(services []string) []string {
	sorted := slices.Clone(services)
	slices.SortFunc(sorted, func(a, b string) int {
		if cmp := strings.Compare(strings.ToLower(a), strings.ToLower(b)); cmp != 0 {
			return cmp
		}
		return strings.Compare(a, b)
	})
	return sorted
}

func initSettingsInputs() [4]textinput.Model {
	var inputs [4]textinput.Model
	placeholders := [4]string{"server-name", "user@hostname", "/path/to/project", "group-name"}
	limits := [4]int{64, 128, 256, 64}
	for i := range inputs {
		inputs[i] = textinput.New()
		inputs[i].Placeholder = placeholders[i]
		inputs[i].CharLimit = limits[i]
		inputs[i].Width = 40
	}
	return inputs
}

// resolveServerColor returns the effective color for a server: group color
// if the server belongs to a group and m.config is available, otherwise the
// server's own Color field.
func (m Model) resolveServerColor(server config.Server) string {
	if server.Group != "" && m.config != nil {
		return m.config.GroupColor(server.Group)
	}
	return server.Color
}

// cleanOrphanedGroups returns groups that are still referenced by at least one server.
func cleanOrphanedGroups(groups []config.Group, servers []config.Server) []config.Group {
	used := make(map[string]bool)
	for _, s := range servers {
		if s.Group != "" {
			used[s.Group] = true
		}
	}
	var result []config.Group
	for _, g := range groups {
		if used[g.Name] {
			result = append(result, g)
		}
	}
	return result
}

// cycleColor moves through the color options: "" → ValidColors[0..N-1] → "" → ...
func cycleColor(current string, dir int) string {
	all := append([]string{""}, config.ValidColors...)
	idx := 0
	for i, c := range all {
		if c == current {
			idx = i
			break
		}
	}
	idx = (idx + dir + len(all)) % len(all)
	return all[idx]
}

func (m Model) View() string {
	if m.quitting {
		return m.viewQuitConfirm()
	}
	if m.helpOpen {
		return m.viewHelp()
	}

	switch m.screen {
	case screenSelectServer:
		return m.viewSelectServer()
	case screenSelectContainers:
		return m.viewSelectContainers()
	case screenProgress:
		return m.viewProgress()
	case screenLogs:
		return m.viewLogs()
	case screenConfig:
		return m.viewConfig()
	case screenInspect:
		return m.viewInspect()
	case screenSettingsList:
		return m.viewSettingsList()
	case screenSettingsForm:
		return m.viewSettingsForm()
	}
	return ""
}

func (m Model) viewQuitConfirm() string {
	var b strings.Builder
	b.WriteString(titleStyle.Render("cdeploy"))
	b.WriteString("\n\n")
	b.WriteString(warningStyle.Render(fmt.Sprintf("  Disconnect from %s? (y/n)", m.serverName)))
	b.WriteString("\n")
	return b.String()
}

func (m Model) viewSelectServer() string {
	var b strings.Builder
	b.WriteString(titleStyle.Render("cdeploy > select server"))
	b.WriteString("\n\n")

	if m.serverErr != nil {
		b.WriteString(stepFailed.Render(fmt.Sprintf("  Connection failed: %v\n", m.serverErr)))
		b.WriteString("\n")
	}

	// Compute max name width for column alignment
	maxNameLen := len("Local")
	for _, s := range m.servers {
		if len(s.Name) > maxNameLen {
			maxNameLen = len(s.Name)
		}
	}

	for i, entry := range m.serverEntries {
		switch entry.kind {
		case entryGroupHeader:
			b.WriteString("\n")
			b.WriteString(groupHeaderStyle.Render(entry.group))
			b.WriteString("\n")

		case entryLocal:
			cursor := "  "
			style := itemStyle
			if i == m.serverCursor {
				cursor = "> "
				style = selectedItemStyle
			}
			name := fmt.Sprintf("%-*s", maxNameLen, "Local")
			b.WriteString(style.Render(cursor + name))
			b.WriteString("   ")
			b.WriteString(descStyle.Render("(this machine)"))
			b.WriteString("\n")

		case entryServer:
			cursor := "  "
			style := itemStyle
			if i == m.serverCursor {
				cursor = "> "
				style = selectedItemStyle
			}
			srv := m.servers[entry.serverIdx]
			name := fmt.Sprintf("%-*s", maxNameLen, srv.Name)
			b.WriteString(style.Render(cursor + name))
			b.WriteString("   ")
			b.WriteString(descStyle.Render(srv.Host))
			b.WriteString("\n")
		}
	}

	help := "  up/down navigate  •  enter select  •  q quit"
	if m.config != nil {
		help = "  up/down navigate  •  enter select  •  s settings  •  q quit"
	}
	b.WriteString(helpStyle.Render("\n" + help))
	return b.String()
}

func shortenPath(dir string) string {
	if home, err := os.UserHomeDir(); err == nil && strings.HasPrefix(dir, home) {
		return "~" + dir[len(home):]
	}
	return dir
}

func (m Model) breadcrumb() string {
	parts := []string{"cdeploy"}
	if m.serverName != "" {
		parts = append(parts, m.serverBadge())
	}
	if m.projName != "" {
		parts = append(parts, m.projName)
	}
	return strings.Join(parts, " > ")
}

func (m Model) serverBadge() string {
	color := m.serverColor
	if color == "" {
		return m.serverName
	}
	style := serverBadgeStyle(color)
	return style.Render(" " + m.serverName + " ")
}

// healthIndicator returns a fixed-width health icon for the TUI container list.
func healthIndicator(health string) string {
	switch health {
	case "healthy":
		return healthHealthy.Render("♥")
	case "unhealthy":
		return healthUnhealthy.Render("✗")
	case "starting":
		return healthStarting.Render("~")
	default:
		return " "
	}
}

// canGoBack reports whether esc — and the q that rewrites to it — has a parent
// screen to navigate to. It is false on the root screens a standalone run can
// land on, where q QUITS and esc does nothing. The container footer's back
// label and the `?` overlay's LEAVE group both read this one predicate, so
// they cannot contradict each other on the same screen.
func (m Model) canGoBack() bool {
	switch m.screen {
	case screenSelectServer:
		return false
	case screenSelectContainers:
		if m.grouped || m.loneDrilled {
			// The grouped host view is the screen under the server picker, so
			// it carries that position's rule: esc goes back to the server
			// list when there is one, and the screen is
			// a ROOT (q quits, esc does nothing) on a standalone local run.
			return len(m.servers) > 0 || m.config != nil
		}
		return m.drilledFromHost
	}
	return true
}

// readOnly reports whether the active composer refuses every write. It gates
// the write keys, the selection widgets, the footer and the `?` overlay, so
// nothing advertises a no-op. Nil-safe: a Model{} test literal has no composer
// and is not read-only, matching the compose path.
func (m Model) readOnly() bool {
	if m.grouped {
		// The grouped host view holds no composer of its own — an action key
		// binds one from the cursor row's group and the return site drops it
		// again. That binding must not repaint the whole screen: an exec
		// prompt over an unmanaged row keeps its composer for the length of
		// the prompt, and reading the composer here would drop every checkbox
		// and re-flow the list under the user for those few keystrokes.
		//
		// So the answer comes from the GROUP LIST instead, which no action-time
		// bind can change: a host whose only group is the unmanaged bucket has
		// no write key that could do anything, and advertising `d deploy` in
		// its footer and `?` overlay is exactly the no-op the read-only variant
		// exists to prevent.
		return m.allGroupsUnmanaged()
	}
	if m.composer == nil {
		return false
	}
	ro, ok := m.composer.(ReadOnlyComposer)
	return ok && ro.ReadOnlyComposer()
}

// allGroupsUnmanaged reports that every row on the grouped screen belongs to
// the synthetic unmanaged bucket, so no compose pipeline can be run from it at
// all. A host with no groups at all is not read-only: it is still loading, or
// genuinely empty, and must keep the writable chrome the next reload may need.
func (m Model) allGroupsUnmanaged() bool {
	if len(m.svcGroups) == 0 {
		return false
	}
	for _, g := range m.svcGroups {
		if !g.proj.Unmanaged {
			return false
		}
	}
	return true
}

// containerHelpLines returns the IDLE container footer, the pair every other
// footer state is measured against.
//
// A read-only composer gets a different pair: `space toggle` leaves line1
// because multi-select is gated, and line2 swaps the three write-path tokens
// for the two inspection keys that still work. containerFooterLines and
// containerFooter both read this one helper, so the height math and the render
// follow the variant for free.
//
// The grouped host view gets a third pair. space carries two meanings there
// (fold a group, select a service) so the token names both, and the row that
// only grouped mode has — a group header — earns `enter drill in` the slot
// `l logs` holds on the drilled screen. l keeps its home in the `?` overlay.
func (m Model) containerHelpLines() (line1, line2 string) {
	back := "q quit"
	if m.canGoBack() {
		back = "q back"
	}
	if m.readOnly() {
		// enter is NOT gated on readOnly, so a grouped host whose only group is
		// the unmanaged bucket still drills in on it — but the footer is a
		// curated subset (l, a, /, i, c, U, R live in the `?` overlay only) and
		// that drill buys nothing there: a lone group renders no header, so the
		// drilled screen shows the same rows the grouped one already does. The
		// overlay names enter's real meaning; the footer keeps its four tokens.
		return fmt.Sprintf("  %s  •  ? keys", back), "  l logs  •  x exec"
	}
	if m.grouped {
		return fmt.Sprintf("  space fold/select  •  %s  •  ? keys", back),
			"  enter drill in  •  d deploy  •  r restart"
	}
	return fmt.Sprintf("  space toggle  •  %s  •  ? keys", back),
		"  d deploy  •  r restart  •  l logs"
}

// containerFooterLines reports how many physical lines the container footer
// occupies. It is decided from the IDLE footer alone, before any search-state
// substitution, and containerFooter pads the other states out to it:
// svcVisibleCount reserves rows from this count, so a footer that shrank while
// the search bar was open would grow the service list by one row and re-flow it
// under the cursor. The count is therefore state-INDEPENDENT by design; do not
// make it read the substituted footer.
//
// On the write path idle is also the widest variant, so the one-line branch it
// picks always holds the substitutions too. The READ-ONLY pair inverts that:
// its line2 (`l logs • x exec`, 19 cells) is SHORTER than the committed-search
// substitution (`n/N cycle • esc clear`, 25), so the one-line branch chosen at
// widths 43-46 does not hold. containerFooter clamps its rendered string for
// that band rather than widening the count here, which would re-flow the list.
//
// line2[2:] strips its leading indent so the two halves join with a single
// separator. ansi.StringWidth, not len: each • is 3 bytes but one display cell,
// so len() over-counts by 2 per separator and splits a footer that fits.
func (m Model) containerFooterLines() int {
	line1, line2 := m.containerHelpLines()
	if m.width >= ansi.StringWidth(line1+"  •  "+line2[2:])+2 {
		return 1
	}
	return 2
}

// containerFooter renders the container screen's help footer: six tokens —
// `space toggle`, the back key and `? keys` on line1, `d deploy`, `r restart`
// and `l logs` on line2, or the read-only pair containerHelpLines returns for a
// composer that refuses every write. Every other binding on the screen lives
// only in the `?` overlay (help.go).
//
// line1 carries what must stay visible while line2 is replaced: a COMMITTED
// search swaps line2 wholesale, and q and `?` still work in that state. While
// the search input is OPEN neither key works, so the whole footer becomes the
// two that do.
//
// Every rendered line is clamped to m.width, the same never-wrap guarantee
// searchBarLine and logBarLine give. containerFooterLines picks one line or two
// from the IDLE pair alone (it must stay state-independent, or the list
// re-flows), so a substitution WIDER than the idle line2 can overrun a width
// the idle pair fit — the read-only pair does exactly that at widths 43-46.
func (m Model) containerFooter() string {
	line1, line2 := m.containerHelpLines()
	switch {
	case m.searching:
		// The typing intercept binds only enter, esc and ctrl+c; every other
		// key, `space`, q and `?` included, lands in the query as a literal rune.
		line1, line2 = "  enter jump  •  esc cancel", ""
	case m.searchQuery != "":
		line2 = "  n/N cycle  •  esc clear"
	}

	if m.containerFooterLines() == 1 {
		if line2 == "" {
			return helpStyle.Render(clampToWidth(line1, m.width))
		}
		return helpStyle.Render(clampToWidth(line1+"  •  "+line2[2:], m.width))
	}
	// A trailing newline pads the searching footer (line2 == "") out to the two
	// reserved rows; lipgloss renders the empty half as a full-width blank line.
	return helpStyle.Render(clampToWidth(line1, m.width) + "\n" + clampToWidth(line2, m.width))
}

// groupHeaderLine renders the body of a group header row (the cursor prefix is
// the caller's). The fold marker points down on an open group and right on a
// folded one, mirroring the convention every tree view uses.
//
// The aggregates are what make a FOLDED group still worth looking at: `● n up`,
// only when something is actually wrong `✗ n`, and `[x] n/m` only when the group
// holds a selection — folding hides the rows, not the selection, so the header is
// the one place a hidden selection can still be seen. A group that owns no
// services renders a bare header — "0 up" for a project with nothing to run
// reads as a fault it is not.
//
// A single group emits no header at all (rebuildSvcEntries), so this only ever
// draws on the grouped host view.
func (m Model) groupHeaderLine(groupIdx int) string {
	if groupIdx < 0 || groupIdx >= len(m.svcGroups) {
		return ""
	}
	g := m.svcGroups[groupIdx]
	marker := "▼"
	if g.folded {
		marker = "▶"
	}
	line := marker + " " + g.proj.Name
	if len(g.services) == 0 {
		return line
	}
	up, unhealthy, updates := groupCounts(g, m.svcStatus)
	dot := statusStoppedDot.Render("●")
	if up > 0 {
		dot = statusRunningDot.Render("●")
	}
	line += fmt.Sprintf("   %s %d up", dot, up)
	if unhealthy > 0 {
		line += fmt.Sprintf("  %s %d", healthUnhealthy.Render("✗"), unhealthy)
	}
	if updates > 0 {
		line += fmt.Sprintf("  %s %d", updateGlyphStyle.Render(compose.UpdateGlyph), updates)
	}
	// The selection cell is LAST and appears only when the group holds one, so
	// a group with nothing ticked renders exactly as it did before this cell
	// existed and pressing `space` never shifts the aggregates left of it.
	if sel, total := groupSelected(g, m.selected); sel > 0 {
		line += fmt.Sprintf("  %s %d/%d", checkboxOn.Render("[x]"), sel, total)
	}
	return line
}

func (m Model) viewSelectContainers() string {
	var b strings.Builder
	readOnly := m.readOnly()
	title := m.breadcrumb() + " > services"
	if !readOnly {
		// The denominator counts SELECTABLE rows, not every service: the
		// unmanaged bucket draws no checkboxes, so counting its containers
		// would make `a` look like it left rows behind.
		title = fmt.Sprintf("%s (%d/%d selected)", title, m.selectedCount(), m.selectableCount())
	}
	b.WriteString(titleStyle.Render(title))

	if m.svcGroups == nil && m.svcErr == nil {
		b.WriteString("\n\n")
		b.WriteString("  Loading services...\n")
		return b.String()
	}

	if m.svcErr != nil {
		b.WriteString("\n\n")
		b.WriteString(stepFailed.Render(fmt.Sprintf("  Error: %v\n", m.svcErr)))
		if m.canGoBack() {
			b.WriteString(helpStyle.Render("\n  q back"))
		} else {
			b.WriteString(helpStyle.Render("\n  q quit"))
		}
		return b.String()
	}

	// Service rows sit 2 cells in from their group header, so the tree reads as
	// a tree. The offset comes from groupsHaveHeaders, the same predicate that
	// decides whether headers are emitted at all — a host with exactly one
	// project draws neither, and renders byte-identically to the drilled screen.
	indentW := 0
	if groupsHaveHeaders(m.svcGroups) {
		indentW = 2
	}
	indent := strings.Repeat(" ", indentW)

	// Windowed rendering
	visible := m.svcVisibleCount()
	start := m.svcOffset
	end := start + visible
	if end > len(m.svcEntries) {
		end = len(m.svcEntries)
	}

	// Calculate max widths for alignment (across ALL services, not just visible).
	// portsStr caches FormatPorts(...) per service so the render loop below can
	// reuse the formatted strings without re-calling FormatPorts (mirrors the
	// pattern in cmd/list.go formatDots/formatDotsGrouped). cpuStr and memStr
	// cache the formatted CPU/Mem cells per service for the same reason.
	maxName := 0
	maxCreated := 0
	maxUptime := 0
	maxCPU := 0
	maxMem := 0
	maxPorts := 0
	refs := m.svcRefs()
	portsStr := make(map[string]string, len(refs))
	cpuStr := make(map[string]string, len(refs))
	memStr := make(map[string]string, len(refs))
	// Widths come from EVERY service, folded ones included, so folding a group
	// never shifts the columns of the groups that stayed open.
	for _, ref := range refs {
		// The three caches key on the QUALIFIED key, like svcStatus and stats:
		// a bare name would let two projects that both own a "db" read each
		// other's formatted cells.
		key, svc := ref.key, ref.name
		if len(svc) > maxName {
			maxName = len(svc)
		}
		if st, ok := m.svcStatus[key]; ok {
			if len(st.Created) > maxCreated {
				maxCreated = len(st.Created)
			}
			if len(st.Uptime) > maxUptime {
				maxUptime = len(st.Uptime)
			}
			s := compose.FormatPorts(st.Ports)
			portsStr[key] = s
			if w := utf8.RuneCountInString(s); w > maxPorts {
				maxPorts = w
			}
		}
		if stx, ok := m.stats[key]; ok {
			// Only running services get stats cells; stopped containers leave blanks.
			running := m.svcStatus[key].Running
			if running {
				cpu := fmt.Sprintf("%.1f%%", stx.CPUPercent)
				mem := fmt.Sprintf("%s/%s", compose.FormatBytes(stx.MemoryUsed), compose.FormatBytes(stx.MemoryLimit))
				cpuStr[key] = cpu
				memStr[key] = mem
				if w := utf8.RuneCountInString(cpu); w > maxCPU {
					maxCPU = w
				}
				if w := utf8.RuneCountInString(mem); w > maxMem {
					maxMem = w
				}
			}
		}
	}

	// Always reserve 2 trailing cells in the name column for the inline update
	// glyph (leading space + U+21E7). Reserving unconditionally — not gated on
	// "any service currently has the flag" — keeps following columns from
	// shifting when a verdict arrives or clears mid-poll (cache refresh, U
	// force-refresh, error invalidating glyphs). Services without updates pad
	// with plain spaces; services with updates render `name + " " + glyph`.
	maxName += 2

	// Reserve fixed minimum widths for CPU/Mem columns as soon as stats have
	// been requested. Two goals: (a) captions render on the first frame
	// instead of popping in when the docker stats call returns; (b) the
	// columns don't wiggle on every 5s refresh as values fluctuate (e.g. one
	// service briefly hitting 11% CPU shouldn't push every other column 1
	// char to the right). The minimums are sized for the realistic worst case:
	// 6 chars for CPU ("999.9%" covers a single core at 100% or scaled
	// services aggregating across replicas), 11 chars for Mem ("1024M/1024M"
	// covers values that haven't quite rolled over to the next unit).
	const (
		cpuColMin = 6  // len("999.9%")
		memColMin = 11 // len("1024M/1024M")
	)
	if m.statsRequested {
		if maxCPU < cpuColMin {
			maxCPU = cpuColMin
		}
		if maxMem < memColMin {
			maxMem = memColMin
		}
	}

	// Top gap: show scroll-up indicator or blank line
	if start > 0 {
		b.WriteString("\n")
		b.WriteString(descStyle.Render(fmt.Sprintf("  %s▲ %d more", indent, start)))
		b.WriteString("\n")
	} else {
		b.WriteString("\n\n")
	}

	// Column captions row (only when status data exists). Widen each active
	// column to at least its caption width so the caption never overflows and
	// shifts the following columns rightward.
	if maxCreated > 0 || maxUptime > 0 || maxCPU > 0 || maxMem > 0 || maxPorts > 0 {
		if len("Service") > maxName {
			// Ensures the "Service" caption fits when every service name is
			// shorter than the caption — also widens the data rows in lockstep
			// (the same maxName is used in the row builder below).
			maxName = len("Service")
		}
		if maxCreated > 0 && len("Created") > maxCreated {
			maxCreated = len("Created")
		}
		if maxUptime > 0 && len("Uptime") > maxUptime {
			maxUptime = len("Uptime")
		}
		if maxCPU > 0 && len("CPU") > maxCPU {
			maxCPU = len("CPU")
		}
		if maxMem > 0 && len("Mem") > maxMem {
			maxMem = len("Mem")
		}
		if maxPorts > 0 && len("Ports") > maxPorts {
			maxPorts = len("Ports")
		}
		// Left padding: cursor(2) + checkbox(3) + space(1) + health(1) + space(1) + dot(1) + space(1) = 10
		// Read-only drops the checkbox but keeps the space that follows it: 10 - 3 = 7.
		// Then the "Service" caption sits in the same column as service names.
		// Grouped mode adds the service rows' 2-cell indent on top, so the
		// caption keeps sitting exactly above the names.
		namePad := 10
		if readOnly {
			namePad = 7
		}
		namePad += indentW
		header := strings.Repeat(" ", namePad) + fmt.Sprintf("%-*s", maxName, "Service")
		if maxCreated > 0 {
			header += fmt.Sprintf("  %-*s", maxCreated, "Created")
		}
		if maxUptime > 0 {
			header += fmt.Sprintf("  %-*s", maxUptime, "Uptime")
		}
		if maxCPU > 0 {
			// Right-aligned: percent sign anchors at the right edge so the
			// caption visually lines up with the column's rightmost digits.
			header += fmt.Sprintf("  %*s", maxCPU, "CPU")
		}
		if maxMem > 0 {
			header += fmt.Sprintf("  %-*s", maxMem, "Mem")
		}
		if maxPorts > 0 {
			header += fmt.Sprintf("  %-*s", maxPorts, "Ports")
		}
		b.WriteString(descStyle.Render(header))
		b.WriteByte('\n')
	}

	for i := start; i < end; i++ {
		entry := m.svcEntries[i]
		cursor := "  "
		if i == m.svcCursor {
			cursor = "> "
		}
		if entry.kind == entrySvcGroupHeader {
			// Clamped like every other chrome line on this screen: a long
			// project name plus its aggregates would otherwise wrap on a narrow
			// terminal and cost the list a row svcVisibleCount already spent.
			b.WriteString(clampToWidth(cursor+m.groupHeaderLine(entry.groupIdx), m.width))
			b.WriteByte('\n')
			continue
		}
		svc := entry.name
		key := m.svcKeyAt(i)

		// Read-only: no checkbox, and the space that follows it in the line format
		// below keeps the 7-cell caption pad in lockstep.
		checkbox := ""
		if !readOnly {
			switch {
			case m.groupUnmanaged(entry.groupIdx):
				// Unmanaged rows carry no checkbox — they cannot be selected —
				// but they keep its 3 cells so the columns stay aligned with
				// the compose groups above and below them.
				checkbox = "   "
			case m.selected[key]:
				checkbox = checkboxOn.Render("[x]")
			default:
				checkbox = checkboxOff.Render("[ ]")
			}
		}

		st := m.svcStatus[key]
		health := healthIndicator(st.Health)

		dot := statusStoppedDot.Render("●")
		if st.Running {
			dot = statusRunningDot.Render("●")
		}

		// Build line: cursor + checkbox + health + dot + name [+ created] [+ uptime] [+ cpu] [+ mem] [+ ports]
		// nameCell is padded manually rather than via %-*s so styled glyphs
		// (whose ANSI escapes don't count as display width) line up correctly.
		// utf8.RuneCountInString approximates display width for the glyph
		// because it occupies one terminal cell (U+21E7) — matches the +2
		// reservation logic above.
		nameWidth := utf8.RuneCountInString(svc)
		// Highlight matching rows during an active search. Only the RAW name is
		// wrapped in the style so the ANSI escapes don't disturb the width math
		// below (same rationale as the update glyph): the cursor's current match
		// gets the brighter bold style, other matches the plain match style.
		renderedName := svc
		if m.searchQuery != "" && slices.Contains(m.searchMatches, i) {
			if i == m.svcCursor {
				renderedName = searchCurrentStyle.Render(svc)
			} else {
				renderedName = searchMatchStyle.Render(svc)
			}
		}
		nameCell := renderedName
		if st.UpdateAvailable != nil && *st.UpdateAvailable {
			nameCell = renderedName + " " + updateGlyphStyle.Render(compose.UpdateGlyph)
			nameWidth += 2 // space + glyph cell
		}
		if pad := maxName - nameWidth; pad > 0 {
			nameCell += strings.Repeat(" ", pad)
		}
		line := fmt.Sprintf("%s%s%s %s %s %s", cursor, indent, checkbox, health, dot, nameCell)
		if maxCreated > 0 {
			line += fmt.Sprintf("  %-*s", maxCreated, st.Created)
		}
		if maxUptime > 0 {
			line += fmt.Sprintf("  %-*s", maxUptime, st.Uptime)
		}
		if maxCPU > 0 {
			// Right-aligned: percent signs stack vertically across rows so the
			// magnitude of each value is readable at a glance. Mem stays
			// left-aligned because it's a composite "used/limit" string and
			// right-aligning the limit looks worse than left-aligning the used.
			line += fmt.Sprintf("  %*s", maxCPU, cpuStr[key])
		}
		if maxMem > 0 {
			line += fmt.Sprintf("  %-*s", maxMem, memStr[key])
		}
		if maxPorts > 0 {
			line += fmt.Sprintf("  %-*s", maxPorts, portsStr[key])
		}
		b.WriteString(line)
		b.WriteByte('\n')
	}

	// Bottom: scroll-down indicator replaces the blank-line gap before the
	// help/confirm bar so the total line count stays constant.
	below := len(m.svcEntries) - end
	if below > 0 {
		b.WriteString(descStyle.Render(fmt.Sprintf("  %s▼ %d more", indent, below)))
		b.WriteString("\n")
	}

	// The gap slot between the list/indicator and the reserved bar line. When a
	// "▼ N more" indicator was written it already occupies that slot, so skip the
	// leading newline; otherwise emit a blank line (matching the pre-search gap).
	gap := "\n"
	if below > 0 {
		gap = ""
	}

	// Reserved search-bar line — ALWAYS rendered (in both the confirming and
	// non-confirming branches) so the list height never jumps between
	// search-idle / searching / committed / confirming. The footer text below is
	// held to a state-independent line count for the same reason (see
	// containerFooter). While confirming, the bar is suppressed (blank) because
	// the confirm prompt takes precedence and is shown in the footer-text slot
	// below; otherwise the bar shows the search input (typing), the compact
	// committed summary, or a blank placeholder.
	if m.confirming {
		b.WriteString(gap + "  ")
	} else {
		b.WriteString(gap + m.searchBarLine())
	}

	// Confirming: the confirm prompt takes the footer-text slot (no help keys).
	// The reserved bar line above is blank, and the prompt below is padded to the
	// help footer's line count, so the total (gap + bar + helpStyle MarginTop
	// blank + prompt) matches the non-confirming footer exactly at every width.
	if m.confirming {
		var prompt string
		switch {
		case m.pendingExec:
			execTarget, _ := m.cursorService()
			prompt = fmt.Sprintf("  Exec into %s?  enter confirm  •  esc cancel",
				execTarget)
		case m.pendingOp == runner.Rollback:
			// Show the captured target set (what will actually roll back), not the
			// live selection which the async fetch may have let drift.
			containers := m.rollbackTargets
			prompt = fmt.Sprintf("  Rollback %s%s?  enter confirm  •  esc cancel",
				strings.Join(containers, ", "), m.rollbackAgeSuffix(containers))
		default:
			// Grouped mode names the batches ("web (nginx, api) → db (all)"):
			// a bare service list would not say which project each name lives
			// in, and the whole-group case has no names at all.
			target := strings.Join(m.selectedContainers(), ", ")
			if m.grouped {
				target = formatBatchTargets(m.partitionSelection())
			}
			prompt = fmt.Sprintf("  %s %s?  enter confirm  •  esc cancel",
				m.pendingOp.String(), target)
		}
		// One physical line, always: a batch list grows with the number of
		// projects and services it names, and a wrapped prompt would overflow
		// the row containerFooterLines reserved for it.
		prompt = clampToWidth(prompt, m.width)
		// Pad the prompt to however many lines the help footer occupies at this
		// width (containerFooterLines is the single source for that count), so
		// the list does not gain a row the moment the prompt appears.
		if m.containerFooterLines() == 2 {
			prompt += "\n"
		}
		b.WriteString(helpStyle.Render(prompt))
		return b.String()
	}

	if m.warning != "" {
		b.WriteString("\n  " + warningStyle.Render(m.warning))
	}
	// Soft-warning slot priority: svcErr > statsErr > updatesErr.
	// svcErr early-returns from the renderer above, so when both are set
	// svcErr always wins. statsErr and updatesErr are mutually exclusive
	// here — at most one is shown so the line count stays predictable
	// (svcVisibleCount accounts for at most one extra footer line).
	switch {
	case m.statsErr != nil:
		b.WriteString("\n  " + warningStyle.Render(fmt.Sprintf("Stats unavailable: %v", m.statsErr)))
	case m.updatesErr != "":
		b.WriteString("\n  " + warningStyle.Render(fmt.Sprintf("updates: %s", m.updatesErr)))
	}

	// helpStyle's MarginTop supplies the single blank line between the reserved
	// bar (or warning) line and the help text.
	b.WriteString(m.containerFooter())
	return b.String()
}

// searchBarLine renders the reserved footer bar for container search. It ALWAYS
// occupies exactly ONE physical line regardless of width or content — the
// constant-height invariant that svcVisibleCount() relies on (it reserves a
// single row for the bar; a wrapped bar would push the footer past its reserved
// space and let the list overflow the terminal / the cursor scroll off).
//
// Typing mode shows the open input + counter; committed mode shows a compact
// "↳ <name>  (i/N)" + hint when the cursor sits on a match, or
// `search "<query>"  (N matches)` when the cursor has moved off all matches
// (via j/k) so the non-matching row isn't labelled under the ↳ glyph; idle
// renders whitespace so the line is present but empty. Every non-idle mode
// assembles its line then applies ONE final clampToWidth(line, m.width) — the
// unconditional hard guarantee — so a long query, a long service name, the
// committed-mode hint, OR (at absurdly narrow widths) even the counter suffix
// can never push the bar past m.width and wrap onto a second physical line.
func (m Model) searchBarLine() string {
	var line string
	switch {
	case m.searching:
		// Budget the left (prefix + input) segment so the trailing counter stays
		// visible in the common case — reserve exactly the counter's width and
		// truncate the left part to the rest. bubbles' textinput scrolls its own
		// value horizontally to keep the cursor visible; its Width is set on the
		// PERSISTED model in the '/' open + typing-intercept paths (a value-
		// receiver assignment here would be discarded), so this func only READS.
		prefix := "  / "
		suffix := "  " + m.searchCounter()
		if m.width <= 0 {
			// Unknown terminal size (tests): no bounding, full content.
			line = prefix + m.searchInput.View() + suffix
		} else {
			leftBudget := m.width - ansi.StringWidth(suffix)
			if leftBudget < 0 {
				leftBudget = 0
			}
			left := ansi.Truncate(prefix+m.searchInput.View(), leftBudget, "")
			line = left + suffix
		}
	case m.searchQuery != "":
		var bar string
		if name, ok := m.cursorMatchName(); ok {
			// Cursor sits on a match — the ↳ glyph correctly implies "jumped to
			// this match", so name it.
			bar = fmt.Sprintf("  ↳ %s  %s", name, m.searchCounter())
		} else {
			// Cursor is off all matches (moved away with j/k): don't name the
			// non-matching row under a ↳ glyph — show the query + count instead.
			bar = fmt.Sprintf("  search %q  %s", m.searchQuery, m.searchCounter())
		}
		line = searchMatchStyle.Render(bar) + descStyle.Render("   n next · N prev · esc clear")
	default:
		return "  "
	}
	// UNCONDITIONAL final clamp: the per-mode budgeting above keeps the counter
	// visible at normal widths, but at absurdly narrow widths (m.width smaller
	// than the counter suffix, e.g. "  (no match)") the left segment truncates to
	// nothing and the un-truncated suffix would still exceed m.width and WRAP.
	// This last clamp is the hard guarantee of the one-physical-line invariant —
	// if the terminal is that narrow it's acceptable for the counter itself to be
	// clipped; what must NEVER happen is exceeding m.width. Mirrors clampToWidth's
	// m.width<=0 no-op so unknown-size (test) paths return full content.
	return clampToWidth(line, m.width)
}

// searchInputWidth returns the width budget for the search textinput's value
// area — m.width minus the "  / " prefix, the textinput's own 2-col prompt, and
// the trailing "  <counter>" suffix. Setting textinput.Width to this on the
// PERSISTED model (in the '/' open + typing-intercept paths) lets bubbles scroll
// the value horizontally to keep the cursor visible, instead of the outer clamp
// hiding the most-recently-typed characters. Returns 0 (bubbles' "unbounded")
// when m.width <= 0 (unknown terminal size, e.g. tests).
//
// STABLE budget: the suffix width is reserved for the WIDEST counter the bar can
// show for the current service-set size (maxCounterWidth), NOT the volatile
// current-match counter. If it tracked the live counter, the budget — and thus
// the input's horizontal-scroll window — would shrink/grow as the counter
// changed with each keystroke ("(1/1)" → "(no match)" → "(12/34)"), and bubbles
// computes its overflow offset inside Update() using the PREVIOUS Width, so the
// newest typed char/cursor could clip for one keystroke. A fixed budget lets
// Width be set BEFORE Update() with a value that stays correct across keystrokes.
// The render-time clamp in searchBarLine still holds regardless, so a slightly
// conservative budget can never let the bar wrap.
func (m Model) searchInputWidth() int {
	if m.width <= 0 {
		return 0
	}
	const prefixWidth = 4                  // "  / "
	const promptWidth = 2                  // textinput default prompt "> "
	suffixWidth := 2 + m.maxCounterWidth() // "  " + widest counter
	budget := m.width - prefixWidth - promptWidth - suffixWidth
	if budget < 1 {
		budget = 1
	}
	return budget
}

// maxCounterWidth returns the display width of the WIDEST counter searchCounter()
// can produce for the current service set — a keystroke-stable value used by
// searchInputWidth() so the input's Width does not fluctuate as the live counter
// changes. The candidates are: "(no match)" (empty query / zero matches), the
// widest "(i/N)" position form (both i and N at their max of len(svcEntries),
// the most matches possible), and the widest "(N matches)" off-match form.
// Whichever renders widest wins. Uses len(svcEntries) rather than
// len(searchMatches) because the match count varies per keystroke while the row
// count is fixed for the frame — reserving for the theoretical max keeps the
// budget stable.
func (m Model) maxCounterWidth() int {
	n := len(m.svcEntries)
	w := ansi.StringWidth("(no match)")
	if n > 0 {
		if c := ansi.StringWidth(fmt.Sprintf("(%d/%d)", n, n)); c > w {
			w = c
		}
		if c := ansi.StringWidth(fmt.Sprintf("(%d matches)", n)); c > w {
			w = c
		}
	}
	return w
}

// clampToWidth truncates s so its DISPLAY width does not exceed width, in an
// ANSI-aware way (escape sequences are preserved and reset, wide runes counted
// by cell). width <= 0 means "unknown terminal size" (e.g. tests that never set
// m.width) and returns s unchanged, mirroring how svcVisibleCount treats
// m.height == 0. The reserved search bar is the only footer line whose content
// is user-controlled and unbounded, so this guards the constant-height invariant.
func clampToWidth(s string, width int) string {
	if width <= 0 {
		return s
	}
	return ansi.Truncate(s, width, "")
}

// cursorMatchName returns the service name under the cursor and true when the
// cursor sits on a search match; ("", false) when the cursor is off all matches
// (or out of range). Used by searchBarLine to avoid labelling a non-matching row
// with the ↳ "jumped to a match" glyph.
func (m Model) cursorMatchName() (string, bool) {
	svc, ok := m.cursorService()
	if !ok {
		return "", false
	}
	for _, idx := range m.searchMatches {
		if idx == m.svcCursor {
			return svc, true
		}
	}
	return "", false
}

// logTailStatus reports the follow state of the log viewport for the header
// indicator. done (stream ended) → ("", 0): nothing to follow, no indicator.
// At the live bottom → ("following", 0). Otherwise ("paused", N) where N is the
// distance in display rows to the bottom (how far G will jump), clamped at 0.
// Pure: derives everything from viewport geometry, so it needs no Model field
// and stays correct through resize / wrap / pretty reformats.
func logTailStatus(vp viewport.Model, done bool) (label string, below int) {
	if done {
		return "", 0
	}
	if vp.AtBottom() {
		return "following", 0
	}
	below = vp.TotalLineCount() - vp.YOffset - vp.Height
	if below < 0 {
		below = 0
	}
	return "paused", below
}

func (m Model) viewLogs() string {
	var b strings.Builder
	// Render the title with a margin-less copy of titleStyle so the indicator
	// lands on the SAME physical line as the breadcrumb/title. titleStyle's own
	// MarginBottom(1) would otherwise emit a trailing "\n<spaces>" line and push
	// the appended indicator down onto that margin line. lipgloss styles are
	// value types, so this copy does not mutate the shared titleStyle.
	header := titleStyle.UnsetMarginBottom().Render(fmt.Sprintf("%s > logs > %s", m.breadcrumb(), m.logsService))
	if label, below := logTailStatus(m.logsViewport, m.logsDone); label != "" {
		var indicator string
		if label == "following" {
			indicator = logFollowStyle.Render("● following")
		} else {
			indicator = logPauseStyle.Render(fmt.Sprintf("⏸ paused ▲ %d below", below))
		}
		header += "  " + indicator
	}
	b.WriteString(header)
	// Reproduce the vertical spacing that titleStyle's MarginBottom(1) plus the
	// old "\n\n" used to produce: one newline to close the title line, then two
	// more for the margin-equivalent blank line and the separator blank line.
	b.WriteString("\n\n\n")

	b.WriteString(m.logsViewport.View())
	b.WriteString("\n")
	// Reserved one-physical-line bar directly under the viewport (blank when idle
	// so the list height never jumps). The extra "\n" restores the blank
	// separator before the help footer that helpStyle's MarginTop(1) alone used to
	// provide — the net effect is +1 physical line, matching vpHeight's -6→-7.
	b.WriteString(m.logBarLine())
	b.WriteString("\n")

	var help string
	switch {
	case m.logSearching, m.logFiltering:
		// While an input is open, q/n/N type literally — surface only the
		// commit/cancel/regex affordances instead of the action-key legend.
		help = "  enter commit  •  esc cancel  •  ctrl+r regex"
	default:
		help = "  up/down scroll"
		if !m.logsWrap {
			help += "  •  <-/-> scroll"
		}
		help += "  •  G bottom"
		if m.logsWrap {
			help += "  •  w unwrap"
		} else {
			help += "  •  w wrap"
		}
		if m.logsPretty {
			help += "  •  p raw"
		} else {
			help += "  •  p pretty"
		}
		help += "  •  / search  •  f filter"
		if m.logSearchQuery != "" {
			help += "  •  n/N cycle"
		}
		help += "  •  q back"
	}
	b.WriteString(helpStyle.Render(help))
	return b.String()
}

func (m Model) viewConfig() string {
	var b strings.Builder
	b.WriteString(titleStyle.Render(fmt.Sprintf("%s > config", m.breadcrumb())))
	b.WriteString("\n\n")

	if m.configErr != nil {
		b.WriteString(stepFailed.Render(fmt.Sprintf("  Error: %v\n", m.configErr)))
	} else if m.configContent == nil && !m.configShowRes {
		b.WriteString("  Loading...\n")
	} else {
		b.WriteString(m.configViewport.View())
		b.WriteString("\n")
	}

	// Validation status line
	if m.configValid != nil {
		if *m.configValid {
			b.WriteString(stepDone.Render("  Config valid"))
			b.WriteString("\n")
		} else {
			b.WriteString(stepFailed.Render(fmt.Sprintf("  Config error: %s", m.configValidMsg)))
			b.WriteString("\n")
		}
	}

	// Help bar
	help := "  "
	if m.configShowRes {
		help += "r raw"
	} else {
		help += "r resolved"
	}
	help += "  •  e edit  •  up/down scroll  •  q back"
	b.WriteString(helpStyle.Render(help))
	return b.String()
}

func (m Model) viewInspect() string {
	var b strings.Builder
	// Clamped like the error line and the footer below, so all three chrome
	// lines this view owns obey one width rule. It is the deterministic-output
	// half of that rule, not a height fix: measured against the pinned
	// bubbletea v1.3.10, standardRenderer.flush truncates every line at r.width
	// with ansi.Truncate before writing it, so an over-WIDE line cannot add a
	// physical row — only extra NEWLINES can, which is what the error collapse
	// below is for. Clamping here keeps the cut in View, where the width sweeps
	// can see it, and holds titleStyle's MarginBottom line too: lipgloss pads
	// that blank row out to the CONTENT width, so an unclamped 200-cell
	// breadcrumb widens two rows, not one.
	b.WriteString(titleStyle.Render(clampToWidth(fmt.Sprintf("%s > inspect > %s", m.breadcrumb(), m.inspectService), m.width)))
	b.WriteString("\n\n")

	if m.inspectErr != nil {
		// The chrome is budgeted for exactly ONE extra line, but the compose
		// layer feeds raw stderr in here (an SSH banner, a multi-line docker
		// failure), so the message is collapsed to one line. THAT part is
		// load-bearing for the height budget: the renderer splits View() on
		// "\n" and keeps only the last m.height lines, so a second physical
		// line really would cost the title.
		//
		// The collapse is not a sanitiser, though. strings.Fields drops only
		// what unicode.IsSpace covers, so ESC, BEL, DEL and the C1 introducers
		// survive it, and both stepFailed.Render and clampToWidth are
		// ANSI-aware and pass them straight through. withStderr embeds the
		// remote's stderr verbatim, so an SSH banner or a docker failure
		// naming a hostile image ref reaches the terminal — the same
		// attacker-influenceable path the summary already guards. Reuse
		// sanitizeInspectLine so the error slot and the pane cannot disagree
		// about what is safe; it runs AFTER the collapse so a newline reads as
		// a word break instead of gluing two words together.
		oneLine := sanitizeInspectLine(strings.Join(strings.Fields(m.inspectErr.Error()), " "))
		b.WriteString(stepFailed.Render(clampToWidth("  Error: "+oneLine, m.width)))
		b.WriteString("\n")
	}
	switch {
	case len(m.inspectRaw) > 0:
		// A parse failure keeps the raw bytes, so the viewport stays on screen
		// under the error line and r remains a working escape hatch.
		b.WriteString(m.inspectViewport.View())
		b.WriteString("\n")
	case m.inspectErr == nil:
		b.WriteString("  Loading...\n")
	}

	// Footer names only what the screen binds. pgup/pgdown and the esc alias
	// live in the ? overlay, matching viewConfig's shorter legend. The r token
	// is dropped whenever the buffer it would switch TO is empty — a failed
	// fetch leaves neither, a failed parse leaves no summary — because the
	// toggle could then only relabel itself over an empty pane, and this repo
	// does not advertise a no-op.
	help := "  "
	if m.inspectToggleAvailable() {
		if m.inspectShowRaw {
			help += "r summary"
		} else {
			help += "r raw JSON"
		}
		help += "  •  "
	}
	help += "up/down scroll  •  q back"
	// Clamped for the same reason as the title above, and the same way
	// containerFooter does it: the footer is 42 cells, so below 42 columns both
	// it and the helpStyle margin line overrun the pane. See the title comment
	// for what the renderer does with an over-wide line — it truncates, so the
	// clamp is about keeping the cut deterministic and visible to the width
	// sweeps, not about buying back a row.
	b.WriteString(helpStyle.Render(clampToWidth(help, m.width)))
	return b.String()
}

// progressStepWindow decides which slice of m.steps viewProgress draws.
//
// The sequence builds EVERY batch's step rows up front, so a five-project
// deploy emits 25 of them. bubbletea keeps only the LAST m.height lines of a
// View, so an unwindowed render drops the title and the earliest batches off
// the top of the terminal with no way to reach them. The window keeps the batch
// that is actually running on screen, preferring to show as much of the
// finished work above it as fits.
//
// rows is the row budget; total is len(m.steps); hi is the END of the running
// batch's step range. It returns the half-open [start, end) slice to draw.
//
// The window is anchored on hi, the running batch's LAST row, never on its
// first: a batch taller than the budget (a five-step pipeline on a terminal
// with three rows to spare) would otherwise show its head while the step that
// is actually running scrolled off the bottom. Anchoring on the tail shows as
// much of the finished work above it as the budget allows, which is the same
// thing the fitting case has always done.
func progressStepWindow(total, rows, hi int) (int, int) {
	if rows >= total || rows <= 0 {
		return 0, total
	}
	start := 0
	if hi > rows {
		start = hi - rows
	}
	if start > total-rows {
		start = total - rows
	}
	if start < 0 {
		start = 0
	}
	end := start + rows
	if end > total {
		end = total
	}
	return start, end
}

func (m Model) viewProgress() string {
	// The drilled screen's selection IS the target set. Grouped mode's is not:
	// an empty selection there means the cursor's whole project, so the title
	// reads the set the pipeline actually got.
	target := strings.Join(m.selectedContainers(), ", ")
	switch {
	case len(m.batches) > 1:
		// A sequence spans projects, so a bare service list cannot say which
		// "api" is meant. The prompt named the batches; the title repeats them.
		target = formatBatchTargets(m.batches)
	case m.grouped:
		target = strings.Join(m.opContainers, ", ")
		if target == "" {
			target = "all services"
		}
	}

	// One physical line, always. formatBatchTargets grows with every project and
	// service a sequence names, and the row budget below counts head's newlines
	// — a title the TERMINAL wrapped adds rows strings.Count cannot see, so the
	// step window would overflow the screen. Clamp the raw text, then style it,
	// so the escape sequences never enter the width math.
	head := titleStyle.Render(clampToWidth(fmt.Sprintf("%s > %s > %s", m.breadcrumb(), m.pendingOp.String(), target), m.width)) + "\n\n"

	var tb strings.Builder
	// Rollback prep failure: shown when PrepareRollback aborted before any
	// pipeline step ran (so no step carries the ✗). The op is marked failed, so
	// the footer already reads "q back".
	if m.rollbackErr != "" {
		tb.WriteString("\n")
		tb.WriteString(stepFailed.Render("  ✗ rollback prep failed: " + m.rollbackErr))
		tb.WriteString("\n")
	}

	// Health-wait sub-state: live per-service verdicts (while polling) or the
	// final verdicts (after natural resolution). esc-skip clears waitState, so
	// this block is silent once a wait has been skipped.
	if m.waiting || m.waitResolved() {
		tb.WriteString("\n")
		if m.waiting {
			remaining := time.Until(m.waitDeadline).Round(time.Second)
			if remaining < 0 {
				remaining = 0
			}
			tb.WriteString(waitPendingStyle.Render(fmt.Sprintf("  Waiting for health (%s remaining)", remaining)))
		} else {
			tb.WriteString(descStyle.Render("  Health check:"))
		}
		tb.WriteString("\n")

		width := 0
		for _, svc := range m.waitState.Services {
			if len(svc) > width {
				width = len(svc)
			}
		}
		for _, svc := range m.waitState.Services {
			v := m.waitState.Verdicts[svc]
			label := string(v)
			if v == runner.VerdictPending {
				label = "pending"
			}
			style := waitVerdictStyle(v)
			tb.WriteString(fmt.Sprintf("  %s %-*s  %s\n", style.Render(v.Icon()), width, svc, style.Render(label)))
		}

		// Rollback hint on a failed deploy wait only (a restart/rollback failure
		// has no earlier snapshot to fall back to).
		if m.waitResolved() && m.waitFailed() && m.pendingOp == runner.Deploy {
			tb.WriteString(waitHintStyle.Render("  press R on the services screen to roll back"))
			tb.WriteString("\n")
		}
	}

	switch {
	case m.waiting && m.midSequence():
		// The gate binds two outcomes here, and the destructive one is the key
		// that starts the next project — so the footer names both rather than
		// letting "skip" stand for either.
		tb.WriteString(helpStyle.Render("\n" + clampToWidth("  enter skip wait  •  q esc stop", m.width)))
	case m.waiting:
		tb.WriteString(helpStyle.Render("\n  enter q esc skip"))
	case m.done || m.failed:
		tb.WriteString(helpStyle.Render("\n  q back"))
	default:
		tb.WriteString(helpStyle.Render("\n  esc cancel"))
	}
	tail := tb.String()

	// Row budget for the step list: what is left of the terminal once the title
	// block and everything below the steps has taken its share. m.height == 0
	// means "unbounded" (every test literal and the first frame), so the whole
	// plan renders — the same backward-compatible rule svcVisibleCount keeps.
	rows := len(m.steps)
	if m.height > 0 {
		// tail never ends in a newline (the footer is last), so its physical
		// line count is one more than its separator count.
		rows = m.height - strings.Count(head, "\n") - strings.Count(tail, "\n") - 1
		if rows < len(m.steps) {
			// Two rows go to the "N more" markers, which are drawn in both
			// slots (blank when nothing is hidden) so the count stays
			// state-independent as the window moves.
			rows -= 2
		}
		if rows < 1 {
			rows = 1
		}
	}
	_, hi := m.currentStepRange()
	first, last := progressStepWindow(len(m.steps), rows, hi)

	var b strings.Builder
	b.WriteString(head)
	if last-first < len(m.steps) {
		if first > 0 {
			b.WriteString(descStyle.Render(fmt.Sprintf("  ▲ %d more", first)))
		}
		b.WriteByte('\n')
	}
	for _, s := range m.steps[first:last] {
		var icon, label string
		switch s.status {
		case runner.StatusDone:
			icon = stepDone.Render("✓")
			label = stepDone.Render(s.label)
		case runner.StatusRunning:
			icon = m.spinner.View()
			label = stepRunning.Render(s.label)
		case runner.StatusFailed:
			icon = stepFailed.Render("✗")
			label = stepFailed.Render(s.label)
		case statusSkipped:
			icon = stepWaiting.Render("−")
			label = stepWaiting.Render(s.label + " (skipped)")
		default:
			icon = stepWaiting.Render("○")
			label = stepWaiting.Render(s.label)
		}
		b.WriteString(clampToWidth(fmt.Sprintf("  %s %s", icon, label), m.width))
		b.WriteByte('\n')
	}
	if last-first < len(m.steps) {
		if last < len(m.steps) {
			b.WriteString(descStyle.Render(fmt.Sprintf("  ▼ %d more", len(m.steps)-last)))
		}
		b.WriteByte('\n')
	}
	b.WriteString(tail)

	return b.String()
}

func (m Model) viewSettingsList() string {
	var b strings.Builder
	b.WriteString(titleStyle.Render("cdeploy > settings > servers"))
	b.WriteString("\n\n")

	if m.settingsErr != "" {
		b.WriteString(stepFailed.Render("  "+m.settingsErr) + "\n\n")
	}

	if len(m.config.Servers) == 0 {
		b.WriteString(descStyle.Render("  No servers configured. Press 'a' to add one."))
		b.WriteString("\n")
	} else {
		// Compute column widths
		maxName, maxHost, maxGroup := 4, 4, 5 // "Name", "Host", "Group"
		for _, s := range m.config.Servers {
			if len(s.Name) > maxName {
				maxName = len(s.Name)
			}
			if len(s.Host) > maxHost {
				maxHost = len(s.Host)
			}
			if len(s.Group) > maxGroup {
				maxGroup = len(s.Group)
			}
		}

		// Header
		header := fmt.Sprintf("     %-*s  %-*s  %-*s  %s",
			maxName, "Name", maxHost, "Host", maxGroup, "Group", "Color")
		b.WriteString(descStyle.Render(header))
		b.WriteString("\n")

		for i, s := range m.config.Servers {
			cursor := "  "
			style := itemStyle
			if i == m.settingsCursor {
				cursor = "> "
				style = selectedItemStyle
			}

			// Resolve color: group color for grouped servers, server color for ungrouped
			effectiveColor := s.Color
			isGroupColor := false
			if s.Group != "" {
				effectiveColor = m.config.GroupColor(s.Group)
				isGroupColor = true
			}
			colorDisplay := descStyle.Render("-")
			if effectiveColor != "" {
				colorDisplay = serverBadgeStyle(effectiveColor).Render(" " + effectiveColor + " ")
				if isGroupColor {
					colorDisplay += " " + descStyle.Render("(group)")
				}
			}

			groupDisplay := s.Group
			if groupDisplay == "" {
				groupDisplay = "-"
			}

			line := fmt.Sprintf("%s%-*s  %-*s  %-*s  %s",
				cursor, maxName, s.Name, maxHost, s.Host, maxGroup, groupDisplay, colorDisplay)
			b.WriteString(style.Render(line))
			b.WriteString("\n")
		}
	}

	if m.settingsDelete {
		name := m.config.Servers[m.settingsCursor].Name
		b.WriteString("\n")
		b.WriteString(warningStyle.Render(fmt.Sprintf("  Delete server %q? (y/n)", name)))
	}

	b.WriteString(helpStyle.Render("\n  a add  •  enter edit  •  d delete  •  q back"))
	return b.String()
}

func (m Model) viewSettingsForm() string {
	var b strings.Builder

	title := "Add Server"
	if m.settingsEditing >= 0 {
		title = "Edit Server"
	}
	b.WriteString(titleStyle.Render("cdeploy > settings > " + title))
	b.WriteString("\n\n")

	if m.settingsErr != "" {
		b.WriteString(stepFailed.Render("  "+m.settingsErr) + "\n\n")
	}

	labels := [4]string{"Name", "Host", "Project Dir", "Group"}
	for i, label := range labels {
		indicator := "  "
		if i == m.settingsField {
			indicator = "> "
		}
		b.WriteString(fmt.Sprintf("  %s%-12s %s\n", indicator, label+":", m.settingsInputs[i].View()))
	}

	// Color picker
	indicator := "  "
	if m.settingsField == 4 {
		indicator = "> "
	}
	hasGroup := strings.TrimSpace(m.settingsInputs[3].Value()) != ""
	colorVal := "(none)"
	if m.settingsColor != "" {
		colorVal = serverBadgeStyle(m.settingsColor).Render(" " + m.settingsColor + " ")
	}
	if hasGroup {
		if m.settingsColor != "" {
			colorVal += " " + descStyle.Render("(group)")
		} else {
			colorVal = descStyle.Render("(group)")
		}
		b.WriteString(fmt.Sprintf("  %s%-12s %s\n", indicator, "Color:", colorVal))
	} else {
		b.WriteString(fmt.Sprintf("  %s%-12s < %s >\n", indicator, "Color:", colorVal))
	}

	b.WriteString(helpStyle.Render("\n  tab/shift-tab cycle fields  •  ←/→ color  •  enter save  •  esc discard"))
	return b.String()
}

// Run launches the TUI.
func Run(composer runner.Composer, logWriter io.Writer, factory ComposerFactory, servers []config.Server, connectCb ConnectCallback, opts ...Option) error {
	m := NewModel(composer, logWriter, factory, servers, connectCb, opts...)
	p := tea.NewProgram(m, tea.WithAltScreen())
	finalModel, err := p.Run()
	if fm, ok := finalModel.(Model); ok {
		fm.ctxCancel()
		if fm.disconnectFunc != nil {
			_ = fm.disconnectFunc()
		}
	}
	return err
}
