---
worth: later
where: internal/tui/app.go:3406
added: 2026-12-08
---
# opening `c` before the first drilled load lands drops that load for the visit

A drill-in installs the group's host-`ps` rows and dispatches `loadServices` behind them. Over SSH that
payload lands 1–3 s later. If the user presses `c` in that window, the `servicesMsg` handler's screen guard
(`m.screen != screenSelectContainers`, `internal/tui/app.go:1308`) drops the payload, because the app is on
`screenConfig`.

The config `esc` (`internal/tui/app.go:3388`) then returns to the container screen and re-fetches nothing
in drilled mode: only the grouped branch calls `loadGroups()`. The 5s tick resolves to `refreshStatus`,
which never reloads the service list. The logs, exec and progress returns call
`containerFetchBatch(false)`, which dispatches `loadServices` only when `svcReloadPending` is set, and the
screen guard does not set it. So for the rest of the visit the drilled screen keeps the host-`ps` subset —
no never-created services — and a `loadServices` error is never seen.

The lone auto-drill makes this window easier to hit, because the user lands drilled without a keystroke.
It also disables its two checks on a `loneDrilled` visit: no later drilled `servicesMsg` arrives, so the
failed-load fall-back cannot fire, and `loneHostServices` stays armed and unspent until the visit ends.

The `m.confirming` drop has the same shape and is already fixed by `svcReloadPending`. A candidate here is
to set that flag when the screen guard drops a current-session drilled payload, and to have the config
`esc` call `containerFetchBatch(false)` so the flag is settled on the return.

**Unresolved:** the screen guard also protects the logs, inspect and exec screens. Decide whether every
departure owes a remembered reload, or only `c`, whose return path fires no fetch. Settle that before any
code.

Raised as a pre-existing finding in review of the lone auto-drill change
(`docs/plans/20261208-lone-auto-drill.md`) and kept out of its scope.
