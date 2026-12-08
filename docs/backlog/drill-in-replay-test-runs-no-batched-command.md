---
worth: later
where: internal/tui/grouped_test.go:5311
added: 2026-12-08
---
# the drill-in cache-replay test cannot see a second update scan

`TestGroupedUpdates_DrillInReplaysCachedEntry` asserts that drilling into a project after a grouped `U`
scan reuses the cache entry and does not run `CheckUpdates` again. It calls `cmd()` on the command the
drill-in `enter` returns and then checks `per["shop"].updatesCalls == 1`.

That command is `containerFetchBatch(true)`, which returns `tea.Batch(load, stats, …)`. With two or more
non-nil commands, `tea.Batch` returns a command whose result is a `tea.BatchMsg` — a slice of the inner
commands. Calling it runs none of them. So no `loadServices`, no stats fetch and no update scan executes,
and `updatesCalls` stays at 1 whatever the drill dispatches. The check cannot fail.

The other assertions in the test (the shared cache key, the fresh lookup) still hold and still have teeth.

The fix is to run the inner commands: walk the `tea.BatchMsg` and call each one, the way the
`pumpCmd` helper in the same file does. Then confirm the test fails under a mutation that makes the drill
ignore the cache (for example, a `maybeRefreshUpdatesCmd` that skips the cache lookup).

**Unresolved:** decide whether to call the inner commands only (no message delivery) or to deliver their
messages through `Update()` as `pumpCmd` does. The first pins "no second scan is dispatched"; the second
also pins what the drilled screen does with the replayed entry.

Found during the lone auto-drill change (`docs/plans/20261208-lone-auto-drill.md`), outside its scope.
