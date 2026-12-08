# Open a lone compose project directly

## Overview
- A host can have exactly ONE compose project and no unmanaged containers. On such a host, the grouped host view renders the same as the drilled screen: `groupsHaveHeaders()` (`internal/tui/entries.go:79`) draws no header for a lone open group. The footer advertises `enter drill in`, and that drill only adds a step.
- The case occurs on three forward landings: a remote server connect, the server-list "Local" entry without a cwd compose file, and a standalone run (no `servers.yml`, no cwd compose file).
- Fix: the first grouped payload on a forward landing drills into the lone project automatically. From that drilled screen, `esc`/`q` go to the parent of the grouped view (the server list, or quit on a standalone root).
- The drilled screen keeps what the grouped view cannot show: never-created services from the compose file, the automatic update scan, and the project name in the breadcrumb.

## Context (from discovery)
- Files involved:
  - `internal/tui/app.go`: field block (`drilledFromHost` `:431`, `loneLandingSkip` `:487`), `NewModel` grouped branch (`:1160-1177`), grouped `servicesMsg` branch (`:1332-1345`), `connectResultMsg` success (`:1840`), server-list `entryLocal` (`:2523`), container `esc` (`:2683-2722`), `enterGroupedContainers()` (`:6619`), `drillIntoGroup()` (`:6742`), `backToServerScreen()` (`:6823`), `clearContainerScreen()` (`:6916`), `canGoBack()` (`:7420`).
  - `internal/tui/grouped_test.go`: `groupedFixture` (`:397`, three groups), `TestGroupedOneShots_SettledAtEveryNavigationSite` (`:4534`), `localFastTrackModel` (`:4684`), `fastTrackDrilledOut` (`:4698`), `TestFastTrackDrillOut_LoneLandingSkip` (`:4750`).
  - `internal/tui/app_test.go`: `testServers` (`:1554`), `mockConnectCb` (`:1559`).
  - Docs: `docs/architecture/tui-multi-project.md`, `docs/architecture/tui-help-overlay.md`, `CLAUDE.md`.
- Patterns: `loneLandingSkip` (PR #34) is the twin one-shot. It has one arm site, one spend site in the grouped `servicesMsg` branch, it is cleared by `clearContainerScreen()` and by hand in `drillIntoGroup()`, and the first current payload always spends it.
- `drilledFromHost` has two readers only: the container `esc` handler and `canGoBack()`. The footer back label and the `?` LEAVE group read `canGoBack()`.
- `drillIntoGroup()` already bumps the fetch sessions, sets `refreshInFlight`, resets `updateInFlight` and returns `containerFetchBatch(true)`.

## Development Approach
- **testing approach**: TDD — write the failing tests first, then the code
- complete each task fully before moving to the next
- make small, focused changes
- **CRITICAL: every task MUST include new/updated tests** for code changes in that task
- **CRITICAL: all tests must pass before starting next task** - no exceptions
- **CRITICAL: update this plan file when scope changes during implementation**
- run tests after each change
- no new comments: the new fields carry no declaration note (user decision, 2026-12-08); only the existing one-shot count in the `clearContainerScreen()` comment is updated
- work on a feature branch (`feat/lone-auto-drill`), never on `main`; commit only when the user asks

## Testing Strategy
- **unit tests**: drive `Update()` with `tea.KeyMsg`, `connectResultMsg` and `servicesMsg` directly, stdlib `testing` only, in `internal/tui/grouped_test.go`
- **e2e tests**: none in this project

## Progress Tracking
- mark completed items with `[x]` immediately when done
- add newly discovered tasks with ➕ prefix
- document issues/blockers with ⚠️ prefix
- update plan if implementation deviates from original scope

## Solution Overview
- Two new fields:
  - `loneAutoDrill bool`: a one-shot. The three forward landings arm it. The first current grouped payload spends it.
  - `loneDrilled bool`: a persistent marker for the visit. It tells `esc` and `canGoBack()` that the drilled screen replaced the grouped view, so its parent is the grouped view's parent.
- The drill-out `esc` never arms `loneAutoDrill`. If it did, `esc` would drill straight back in.
- Conservative by design: when the payload does not prove a lone operable project, or the user already acts on the grouped frame, the grouped view stays.

## Technical Details
- Fields:
  - `loneAutoDrill bool` in the one-shot block beside `loneLandingSkip`.
  - `loneDrilled bool` beside `drilledFromHost`.
- Arm sites (`m.loneAutoDrill = true`), each AFTER the reset:
  1. `connectResultMsg` success: after `enterGroupedContainers()`.
  2. Server-list `entryLocal` with `m.localComposer == nil`: after `enterGroupedContainers()`.
  3. `NewModel` grouped branch (no servers, no config, `composer == nil`).
- Clears of `loneAutoDrill`: `clearContainerScreen()`; by hand in `drillIntoGroup()` beside `loneLandingSkip`.
- Spend site (grouped `servicesMsg` branch), beside `loneLandingSkip`:
  1. `drill := m.loneAutoDrill; m.loneAutoDrill = false` — ABOVE the `msg.err` return, so an error payload spends it too.
  2. In the `groupedPayload` branch, after the `loneLandingSkip` check: when `drill && len(groups) == 1 && !groups[0].proj.Unmanaged && groups[0].proj.ConfigDir != "" && !m.containerSubStateActive() && !m.helpOpen && m.searchQuery == ""`:
     - `m.setGroups(groups)`
     - `m.svcStatus = flattenQualified(msg.hostStatus)` (code review: else the first drilled frame shows every service as stopped until `loadServices` arrives)
     - `cmd := m.drillIntoGroup(0)` (hoisted, pointer receiver)
     - if `!m.grouped`: set `m.drilledFromHost = false`, `m.loneDrilled = true`, `m.groupFoldRestore = nil`, `m.groupSelectionRestore = nil`; return `m, cmd` — BEFORE the fold, cursor, selection and `groupedStatsCmd` chain.
     - else (the factory refused): continue the normal grouped path with the installed groups.
  3. The ConfigDir check runs BEFORE the call, so `drillIntoGroup` never sets `warnNoComposeDir` here.
- Clears of `loneDrilled`: `clearContainerScreen()` (covers `enterGroupedContainers()`, `backToServerScreen()`, the fast track, the connect failure path); by hand in `drillIntoGroup()`.
- `canGoBack()`: the grouped condition becomes `m.grouped || m.loneDrilled` (it returns `len(m.servers) > 0 || m.config != nil`); the drilled branch then returns `m.drilledFromHost`.
- Container `esc`, after the search clear: the grouped condition becomes `m.grouped || m.loneDrilled` (code review: the two blocks were identical), BEFORE the `drilledFromHost` branch: `backToServerScreen()` when `canGoBack()`, else no-op.
- Failed drilled load (user decision after code review): in the drilled `servicesMsg` error branch, when `m.loneDrilled`, call `enterGroupedContainers()`, do NOT arm `loneAutoDrill`, and set `m.warning` to `could not open <proj>: <err>` AFTER the landing call. Reason: `ConfigDir != ""` does not prove the compose file is readable (root-owned dir over SSH, deleted dir with live containers). A drilled `statusMsg` (5s refresh) error keeps the normal `svcErr` screen.
- Orphan check (user decision after revmux): the spend site records `loneHostServices` (the lone group's row names) after a successful drill. The drilled `servicesMsg` spends it on every arrival past the screen/session gates; on success, `missingServices` finds row names absent from `config --services`, and a non-empty result falls back like the failed load, with `not in the compose file: <names>`. A first load that a confirm prompt drops also spends the check. Known effect: `config --services` omits inactive-profile services, so a running container of such a service also falls back to the grouped view.
- Unchanged: the fast track and `loneLandingSkip`, the named-project drill-out, `groupsHaveHeaders()`, the footer and `?` tables (they read `canGoBack()`).

| Case | Result |
|---|---|
| one project, nothing else | drilled screen, `loneDrilled` |
| one project + unmanaged (2 groups) | grouped view |
| only `(unmanaged)` | grouped read-only view |
| one project with no `ConfigDir` | grouped view, no `warnNoComposeDir` |
| lone project with zero containers (header kept) | drilled screen |
| error payload | grouped error screen, flag spent |
| stale-session payload | dropped; the next current payload drills |
| `?` or `/` open when the payload arrives | grouped view, flag spent |
| `drillIntoGroup` refuses (factory returns nil) | normal grouped path |
| the drilled `loadServices` fails on a `loneDrilled` visit | grouped view with a `could not open` warning; no re-arm |
| the first drilled load lacks a service the payload rows show (an orphan container) | grouped view with a `not in the compose file` warning; no re-arm (user decision after revmux) |
| a later drilled reload lacks a service | drilled screen stays (only the first load compares) |
| a drilled 5s refresh fails on a `loneDrilled` visit | `svcErr` screen; `esc`/`q` go to the server list |
| drill-out `esc` (fast track or named project) | never arms; no loop |
| `esc`/`q` on `loneDrilled` with servers or config | server list in one step, disconnect runs |
| `esc`/`q` on `loneDrilled`, standalone | `esc` no-op, `q` quits |
| a second project starts while drilled | not seen until the server is opened again — ACCEPTED |

## What Goes Where
- **Implementation Steps**: code, tests and documents in this repository
- **Post-Completion**: manual TUI check against a real remote host with one compose project

## Implementation Steps

### Task 1: Write the failing auto-drill tests

**Files:**
- Modify: `internal/tui/grouped_test.go`

- [x] create branch `feat/lone-auto-drill` from `main`
- [x] add helper `loneGroupedFixture()`: a `mockGrouper` with ONE project (`ConfigDir` set) so the payload carries a `hostGrouper` seam and a stamped `hostEntries` listing (a hand-built payload makes `groupedStatsCmd` return nil and hides a drill placed after the stats chain)
- [x] add helpers for the three landings: connect success (`testServers` + `mockConnectCb`, deliver `connectResultMsg`), server-list "Local" entry with `localComposer == nil`, and `NewModel` standalone (no servers, nil composer)
- [x] add table test `TestLoneAutoDrill` from each landing: lone project drills (`!m.grouped`, `m.projName` set, `m.loneDrilled`, `!m.drilledFromHost`, returned cmd non-nil, `!m.loneAutoDrill`)
- [x] add cases: project + `(unmanaged)` stays grouped; lone `(unmanaged)` stays grouped; lone project with empty `ConfigDir` stays grouped and `m.warning == ""`; lone project with zero services drills
- [x] add cases: error payload spends the flag, then a 1-group payload keeps the grouped view; stale-session payload is dropped and a following current 1-group payload drills
- [x] add cases: `?` open during the flash → grouped view, flag spent; `/` input open during the flash → grouped view, flag spent; factory returning nil → grouped view with rows
- [x] add case: a named-project drill-out `esc` followed by a 1-group payload keeps the grouped view (the drill-out never arms)
- [x] run `go test ./internal/tui/ -run 'LoneAutoDrill' -count=1` — confirm the cases fail for the right reason (compile error on the missing fields first; expected until Task 3)
- ➕ premise fix: `mockConnectCb` returns a plain `mockComposer` factory (no `HostGrouper`), so the connect helper keeps `testServers` but uses its own callback that returns the fixture factory and loader
- ➕ premise fix: the "Local" landing also needs `WithLocalProjectLoader(loader)`, because `entryLocal` resets `m.projectLoader` to `m.localProjectLoader`

### Task 2: Write the failing back-navigation tests

Order change: Task 2 runs after Task 3. The Task 1 and Task 2 tests do not compile until Task 3 adds the fields, so the run pairs Task 1 with Task 3 and Task 2 with Task 4. Each commit then builds and passes.

**Files:**
- Modify: `internal/tui/grouped_test.go`

- [x] add test `TestLoneDrilled_BackNavigation`: after an auto-drill from the connect landing, `esc` → `screenSelectServer`, disconnect callback called; same for `q`
- [x] add case: auto-drill from the "Local" entry, `esc` → `screenSelectServer`
- [x] add case: standalone auto-drill — `esc` keeps `screenSelectContainers`, `q` returns `tea.Quit`
- [x] add footer assertions: `containerHelpLines()` shows `q back` with servers and `q quit` on standalone; `canGoBack()` matches
- [x] extend `TestGroupedOneShots_SettledAtEveryNavigationSite`: arm a stale `loneAutoDrill = true` and `loneDrilled = true` in every case that arms the other stale one-shots, expect both false after each navigation site
- [x] run `go test ./internal/tui/ -run 'LoneDrilled|OneShots' -count=1` — confirm the new cases fail (expected until Task 3 and Task 4)

### Task 3: Add the fields, the arm sites and the spend site

**Files:**
- Modify: `internal/tui/app.go`

- [x] add `loneAutoDrill bool` beside `loneLandingSkip` and `loneDrilled bool` beside `drilledFromHost`, with no declaration note (user decision: no new comments)
- [x] clear both in `clearContainerScreen()`; clear both by hand in `drillIntoGroup()` beside `loneLandingSkip`; update the one-shot count wording in the `clearContainerScreen()` comment
- [x] arm `m.loneAutoDrill = true` after `enterGroupedContainers()` at the `connectResultMsg` success site and the `entryLocal` site, and in the `NewModel` grouped branch
- [x] in the grouped `servicesMsg` branch: read and clear the flag beside `loneLandingSkip` (above the `msg.err` return); after the `loneLandingSkip` check, apply the drill decision from Technical Details and return before the stats chain
- [x] run `go test ./internal/tui/ -run 'LoneAutoDrill|OneShots' -count=1 -v` — all `TestLoneAutoDrill` cases pass

### Task 4: Route back navigation through `loneDrilled`

**Files:**
- Modify: `internal/tui/app.go`

- [x] `canGoBack()` drilled branch: return the grouped rule when `m.loneDrilled`, else `m.drilledFromHost`
- [x] container `esc`: add the `loneDrilled` branch before the `drilledFromHost` branch (`backToServerScreen()` when `canGoBack()`, else no-op)
- [x] run `go test ./internal/tui/ -run 'LoneDrilled|OneShots|FastTrack' -count=1 -v` — all pass
- ➕ deviation: `canGoBack()` uses `if m.grouped || m.loneDrilled` instead of a separate `loneDrilled` branch. The grouped branch already holds the same expression, so it occurs once and cannot drift. The behaviour is the same

### Task 5: Fix the existing tests the auto-drill changes

**Files:**
- Modify: `internal/tui/grouped_test.go`, `internal/tui/app_test.go`, `internal/tui/help_test.go` (only where a test fails)

- [x] run `go test ./internal/tui/ -count=1` and list each failure
- [x] for each failure that sends a one-group payload after a forward landing and asserts the grouped view: decide if the test pins the grouped behaviour on purpose; if yes, give its payload a second group or clear `m.loneAutoDrill` before the payload; if no, assert the drilled screen
- [x] record each changed test and the reason in this plan with ➕
- ➕ `TestGroupedDrillOut_SingleProjectHostSpendsTheTargetItCannotUse` (done early, in the Task 3 commit): `groupedHostModel` builds a standalone `NewModel`, which now arms `loneAutoDrill`. The test pins the grouped drill-out on a one-project host on purpose, so the helper clears `m.loneAutoDrill` beside `m.groupFoldPending = false` ("already landed")
- [x] run `go test ./internal/tui/ -count=1` — all pass

### Task 6: Verify acceptance criteria
- [x] verify a one-project remote host lands on the drilled screen, and `esc` returns to the server list in one step
- [x] verify a multi-project host and a project + unmanaged host still land on the grouped view
- [x] verify every row of the edge-case table has a test; mutate the `len(groups) == 1` check and the drill-out non-arm and confirm a test fails for each
- [x] run full test suite: `go test ./... -count=1`
- [x] run `go vet ./...` and `go build -o cdeploy .`
- ➕ mutation `!groups[0].proj.Unmanaged` removed survived, because `ConfigDir != ""` also refuses `(unmanaged)`: added `TestLoneAutoDrill/*/lone_unmanaged_with_a_compose_dir_stays_grouped`
- ➕ mutation `m.searchQuery == ""` removed survived: added `TestLoneAutoDrill/*/committed_search_query_during_the_flash` (state set by hand; the landing clears the search)
- ➕ mutation `|| m.config != nil` removed from `canGoBack()` survived (a gap the grouped view had before this change): added `TestLoneDrilled_BackNavigation/config_only_{esc,q}`
- ➕ the `len(groups) == 1` mutation uses `>= 1`, because removing the term panics on an empty list

### Task 7: [Final] Update documentation
- ➕ out of scope (house rule 2, revmux pre_existing, major): the CLI always passes a non-nil config to `NewModel` (`config.Load` returns `&Config{}` when `servers.yml` is absent), so the `NewModel` grouped branch and its `loneAutoDrill` arm are unreachable from `cmd/`; a no-`servers.yml` run reaches the auto-drill only through the "Local" entry. Recorded: `docs/backlog/newmodel-grouped-branch-is-unreachable-from-the-cli.md`
- ➕ out of scope (house rule 2, revmux pre_existing): the screen guard drops the first drilled `loadServices` payload while `c` (config) is open, and the config `esc` re-fetches nothing in drilled mode. Recorded: `docs/backlog/config-screen-drops-the-first-drilled-load.md` (on a `loneDrilled` visit the dropped load also leaves `loneHostServices` armed and the failed-load fallback unreachable)
- ➕ out of scope (house rule 2): `m.warning` is rendered unclamped (`app.go` view, `warningStyle.Render(m.warning)`). A multi-line docker error in `could not open`, `exec failed` or `rollback unavailable` can use more than the one row `svcVisibleCount()` reserves. Recorded: the existing `docs/backlog/container-screen-warning-line-is-written-unclamped.md` now names the two new sites
- ➕ out of scope (house rule 2): `TestGroupedUpdates_DrillInReplaysCachedEntry` (`internal/tui/grouped_test.go`) calls `cmd()` on a `tea.Batch`, which returns a `tea.BatchMsg` and runs nothing, so its "no second `CheckUpdates`" check cannot fail. Recorded: `docs/backlog/drill-in-replay-test-runs-no-batched-command.md`
- [x] `docs/architecture/tui-multi-project.md`: add a lone auto-drill section — the three arm sites, the spend site, the conditions, why the drill-out never arms, `loneDrilled` and its two readers, the accepted "new project not seen" limit; update the one-shot counts and the settle-site list
- [x] `docs/architecture/tui-help-overlay.md`: update the `canGoBack()` and `q` root rule for `loneDrilled`
- [x] `CLAUDE.md`: the "landing, drill-in/out" paragraph names `loneAutoDrill` and `loneDrilled`; the `q` back-key paragraph ("drilled `canGoBack()` IS `m.drilledFromHost`") names `loneDrilled`
- [x] record the out-of-scope residual in `docs/backlog/`: unify the fast track (`loneLandingSkip`) with the `loneDrilled` model (`docs/backlog/unify-the-fast-track-with-the-lone-drilled-model.md`)
- [x] move this plan to `docs/plans/completed/`

## Post-Completion
*Items requiring manual intervention or external systems - no checkboxes, informational only*

**Manual verification**:
- connect to a remote server that runs one compose project (for example the jellyfin host): the TUI lands on `jellyfin > jellyfin > services` with no `enter drill in` step; `esc` returns to the server list and the SSH connection closes
- connect to a host with two projects: the grouped view still shows both headers
- select "Local" without a cwd compose file on a one-project local host: the TUI drills in directly
