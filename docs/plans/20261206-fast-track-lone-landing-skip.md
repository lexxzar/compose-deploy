# Fast-track drill-out skips a duplicate host view

## Overview
- On the local fast track (`entryLocal` with a cwd compose file, `servers.yml` present), the first `q`/`esc` drills out to the grouped host view. On a host with ONE compose project and no unmanaged containers, that view renders the same as the drilled screen, so the user needs a second `esc` to reach the server list.
- Fix: `esc` still lands on the grouped view at once. The first grouped payload goes on to the server list when it proves that the grouped view only repeats the drilled screen.
- Hosts with more projects, or with unmanaged containers, keep the grouped view as the fast track's parent.

## Context (from discovery)
- Root cause: commit `b9462b5` ("feat: delete the project picker screen") made the grouped host view the static `esc` parent of the fast track (`m.drilledFromHost = true`, `internal/tui/app.go:2502`). Before it, `esc` opened the project picker.
- Why the grouped view looks identical: `groupsHaveHeaders()` (`internal/tui/entries.go:79`) draws no header for a lone open group; `foldGroupsForLanding()` (`app.go:7026`) leaves a lone group open; the fast track sets `projName = ""`, so both titles read `cdeploy > services`. Only the footer differs.
- Files involved:
  - `internal/tui/app.go`: the drill-out `esc` branch (`2685-2715`), the grouped `servicesMsg` branch (`1289-1396`), `clearContainerScreen()` (`~6890-6913`), `drillIntoGroup()` (clears `groupCursorPending` by hand, `~6748`), `backToServerScreen()` (`6807`), the one-shot field block (`~470-510`).
  - `internal/tui/grouped_test.go`: `TestGroupedOneShots_SettledAtEveryNavigationSite` (`4534`), `localFastTrackModel` (`~4667`), hand-built grouped payloads (`~6030`).
  - `docs/architecture/tui-multi-project.md`, `CLAUDE.md`.
- Patterns: drill-out one-shots (`groupCursorPending`, `groupFoldRestore`, `groupSelectionRestore`) ride `clearContainerScreen()` and are hand-carried across `enterGroupedContainers()` by the drill-out `esc`; the grouped `servicesMsg` branch spends them.
- `ContainerStatus` runs `ps -a`, so a non-empty `m.svcStatus` means the local project has containers and therefore appears in the host listing.

## Development Approach
- **testing approach**: TDD — write the failing tests first, then the code
- complete each task fully before moving to the next
- make small, focused changes
- **CRITICAL: every task MUST include new/updated tests** for code changes in that task
- **CRITICAL: all tests must pass before starting next task** - no exceptions
- **CRITICAL: update this plan file when scope changes during implementation**
- run tests after each change
- no new long comments: a short field declaration note only (user style rule)
- work on a fix branch, never on `main`; commit only when the user asks

## Testing Strategy
- **unit tests**: drive `Update()` with `tea.KeyMsg`, `statusMsg` and `servicesMsg` directly, stdlib `testing` only, in `internal/tui/grouped_test.go`
- **e2e tests**: none in this project

## Progress Tracking
- mark completed items with `[x]` immediately when done
- add newly discovered tasks with ➕ prefix
- document issues/blockers with ⚠️ prefix
- update plan if implementation deviates from original scope

## Solution Overview
- A new one-shot flag, `loneLandingSkip bool`, with ONE arm site and ONE spend site.
- Arm: the drill-out `esc`, only on the fast track (`proj == ""`) and only when the local project has containers (`len(m.svcStatus) > 0`).
- Spend: the FIRST current-session grouped payload always clears it. It calls `backToServerScreen()` only when all of these hold: the flag was set, the payload built exactly one group, and the user has not started to use the grouped frame (`!m.containerSubStateActive() && !m.helpOpen && m.searchQuery == ""`).
- Conservative by design: when the app cannot prove the grouped view is a duplicate, or the user already acts on the grouped frame, it shows the grouped view.
- This is the FIRST message handler that moves the app off the container screen. `backToServerScreen()` was written for a key-handler caller, so the spend site owns the state only a key handler clears: `m.warning` (cleared above the key dispatch) and `m.helpOpen` (refused by the guard above).

## Technical Details
- Field: `loneLandingSkip bool` in the one-shot block beside `groupCursorPending`.
- Clears: `clearContainerScreen()` and `drillIntoGroup()` (by hand, beside `groupCursorPending`).
- Arm site (drill-out `esc`, `app.go:2685-2715`):
  1. Before `enterGroupedContainers()`: `own := proj == "" && len(m.svcStatus) > 0`.
  2. After the call: `m.loneLandingSkip = own`.
- Spend site (grouped `servicesMsg` branch), after the screen, session and `m.confirming` gates:
  1. `skip := m.loneLandingSkip; m.loneLandingSkip = false` — placed ABOVE the `msg.err` return, so an error payload spends it too (no late jump at a 5s reload).
  2. Build first, decide, then install: `groups := buildSvcGroups(msg.projects, msg.hostStatus, m.svcGroups)`; `if skip && len(groups) == 1 && !m.containerSubStateActive() && !m.helpOpen && m.searchQuery == "" { m.warning = ""; cmd := m.backToServerScreen(); return m, cmd }`; else `m.setGroups(groups)` and continue as today. The skip returns BEFORE `groupedStatsCmd`, so it dispatches no host-wide `docker stats` for a screen that is gone.
- `backToServerScreen()` safety: the handler already cleared `refreshInFlight`; the helper sets it false again, calls `bumpFetchSessions()`, and returns nil for a local session (no `disconnectFunc`). `serverCursor` stays on "Local".
- Unchanged: `canGoBack()`, footer `q back`, `?` overlay, standalone run (no `servers.yml`), named-project drill-out, connect paths.

| Case | `own` at `esc` | Payload | Result |
|---|---|---|---|
| one local project, nothing else | true | 1 group | server list |
| local project + other projects/unmanaged | true | 2+ groups | grouped view |
| local project has no containers, 1 other project | false | 1 group | grouped view |
| `esc` before the drilled status arrives | false | any | grouped view |
| grouped fetch fails | true | error | grouped error screen, flag clear |
| named-project drill-out | false | any | no change |
| `?` overlay or `/` input open when the payload arrives | true | 1 group | grouped view (flag spent) |
| status at `esc` is up to 5s old and the local project went away outside cdeploy | true | 1 group (another project) | server list — ACCEPTED race, rare, recorded in the docs |

Behaviour change to record: a user who learned the old two-step back-nav and presses `q` twice now QUITS when the payload already moved the app to the server list (`q` quits there). `esc` twice is safe. Record this in the commit message and the architecture doc.

## What Goes Where
- **Implementation Steps**: code, tests and documents in this repository
- **Post-Completion**: manual TUI check against a real local docker host

## Implementation Steps

### Task 1: Write the failing lone-landing tests

**Files:**
- Modify: `internal/tui/grouped_test.go`

- [x] add helper `fastTrackDrilledOut(t, status map[string]runner.ServiceStatus) Model`: `localFastTrackModel(t)` → `enter` → deliver the DRILLED `servicesMsg{services: ..., status: status, session: m.statusSession}` (the message `loadServices` really sends) → `esc`; assert precondition `m.grouped`
- [x] build the grouped payloads from a `mockGrouper` (`groupedFixture`, `grouped_test.go:397`) so they carry a `hostGrouper` seam and a stamped `hostEntries` listing — a hand-built payload makes `groupedStatsCmd` return nil and hides a skip placed after the stats chain
- [x] add table test `TestFastTrackDrillOut_LoneLandingSkip` with cases: lone project skips (`screenSelectServer`, `!m.grouped`, returned cmd is nil, `!m.refreshInFlight`, `m.warning == ""`); two groups (`shop` + `(unmanaged)`) stay on the grouped view with rows; empty own status + 1 group stays
- [x] add cases: error payload spends the flag, then a second 1-group payload keeps the grouped view; stale-session payload is dropped and a following current 1-group payload still skips
- [x] add cases: `?` pressed during the flash, then a 1-group payload → grouped view, `m.helpOpen` still true, flag spent; `/` pressed and a rune typed during the flash, then a 1-group payload → grouped view, search input still open, flag spent
- [x] add a `wantSkip bool` column to `TestGroupedOneShots_SettledAtEveryNavigationSite`; arm a stale `m.loneLandingSkip = true` in every case that arms the other stale one-shots (expect false); add a row `fast-track drill out with containers` (status delivered before `esc`) expecting `wantSkip: true`; the existing `fast-track drill out` row (no status) expects false
- [x] run `go test ./internal/tui/ -run 'FastTrack|OneShots' -count=1` — confirm the new cases fail for the right reason (compile error on the missing field is the first failure; that is expected until Task 2)
- [x] ➕ finding: the `/` handler returns early while `m.svcEntries` is empty, so the user cannot open search during the flash. The `/` case opens the input by hand; the `searchQuery` guard stays as a defensive check. Record this in the Task 5 docs.

### Task 2: Add the field and its clears

**Files:**
- Modify: `internal/tui/app.go`

- [x] add `loneLandingSkip bool` to the one-shot field block beside `groupCursorPending`, with a one-line declaration note
- [x] clear it in `clearContainerScreen()`; update that comment's "three one-shots" wording to name four
- [x] clear it by hand in `drillIntoGroup()` beside `groupCursorPending`
- [x] run `go test ./internal/tui/ -run 'OneShots' -count=1` — the clearing rows pass; the `with containers` row still fails until Task 3

### Task 3: Arm at the fast-track drill-out and spend at the first grouped payload

**Files:**
- Modify: `internal/tui/app.go`

- [x] in the drill-out `esc` branch, compute `own := proj == "" && len(m.svcStatus) > 0` before `enterGroupedContainers()`, and set `m.loneLandingSkip = own` after it
- [x] in the grouped `servicesMsg` branch, read and clear the flag after the `m.confirming` gate and ABOVE the `msg.err` return
- [x] split `m.setGroups(buildSvcGroups(...))` into build → decide → install; on the skip (flag set, 1 group, `!containerSubStateActive()`, `!helpOpen`, `searchQuery == ""`) clear `m.warning`, call `backToServerScreen()` and return its cmd (hoisted, pointer receiver) BEFORE the fold, cursor, selection and stats chain
- [x] run `go test ./internal/tui/ -run 'FastTrack|OneShots|PendingGroup' -count=1 -v` — all pass
- [x] run `go test ./internal/tui/ -count=1` — no regression

### Task 4: Verify acceptance criteria
- [x] verify the one-project local host reaches the server list with ONE `esc`/`q`, and a multi-project host still lands on the grouped view
- [x] verify every row of the edge-case table has a test (the accepted 5s-old-status race takes the lone-skip path and has no own test; a mutation of `own` to drop `proj == ""` fails the `drill out` row)
- [x] run full test suite: `go test ./... -count=1`
- [x] run `go vet ./...` and `go build -o cdeploy .`

### Task 5: [Final] Update documentation
- [x] `docs/architecture/tui-multi-project.md`: add `loneLandingSkip` to the drill-out one-shots — arm site, spend site, "the first payload always clears it", the `own` condition and why it needs no name lookup
- [x] `docs/architecture/tui-multi-project.md`: record the accepted 5s-old-status race and the `q`-twice behaviour change; update the counts at `:45` ("six one-shot settle sites") and `:51` ("ALL FOUR fields")
- [x] `docs/architecture/tui-help-overlay.md`: the `servicesMsg` skip does not clear `helpOpen` — it REFUSES to navigate while the overlay is open; add one sentence beside "Two message handlers clear `m.helpOpen` themselves" so the next reader does not count a missing clear
- [x] stale comments, short edits only: `backToServerScreen()` doc ("the esc body of the grouped host view", `app.go:~6802`) now has an async caller; `drillIntoGroup()` ("disarms both row-derived one-shots", `app.go:~6745`); `TestGroupedOneShots_SettledAtEveryNavigationSite` ("ALL FOUR fields", `grouped_test.go:~4531`)
- [x] `CLAUDE.md`, "landing, drill-in/out" paragraph: one sentence on the fast-track drill-out arming `loneLandingSkip` and the one-group payload calling `backToServerScreen()` unless the user already acts on the grouped frame
- [ ] move this plan to `docs/plans/completed/`
- [x] ➕ review outcome: the revmux round (`fix-fast-track-lone-landing-skip/01-initial`) found a second stale-status case (a Deploy failed after `rm`, or a Restart failed at `create`, keeps the old `svcStatus` until the refresh). The user accepted it; `tui-multi-project.md` records it beside the 5s race
- [x] ➕ pre-existing (not fixed): a stale `updatesMsg` clears `updateInFlight` and lets two scans share a session; recorded in `docs/backlog/stale-update-arrival-lets-two-scans-share-a-session.md`

## Post-Completion
*Items requiring manual intervention or external systems - no checkboxes, informational only*

**Manual verification:**
- with `servers.yml` present and one compose project running locally, run `cdeploy` from that project directory, pick "Local", press `esc`: expect a short `Loading services...` flash, then the server list
- start a second compose project (or an unmanaged `docker run` container), repeat: expect the grouped view with headers
- stop and remove the local project's containers (`docker compose down`), repeat: expect the grouped view
