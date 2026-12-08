---
worth: later
where: cmd/root.go:178
added: 2026-12-08
---
# the `NewModel` grouped branch, and its lone auto-drill arm, cannot run from `cdeploy`

`NewModel` has three start branches: servers or a config → the server picker; no composer → the grouped
container screen; otherwise the drilled fast track. `cmd/root.go` always appends `tui.WithConfig(cfg)`, and
`config.Load` returns `&Config{}` — never nil — when `~/.cdeploy/servers.yml` is absent
(`internal/config/config.go:63`). So `m.config != nil` always holds, the first branch always wins, and a
launched `cdeploy` always opens on the server picker.

`docs/architecture/tui-multi-project.md` already records this as deliberate for the settings editor
(`c34f337`, "settings reachable with empty config"). The consequence for the grouped branch is wider than
that paragraph says:

- the grouped branch's `groupFoldPending` arm and its new `loneAutoDrill` arm (`internal/tui/app.go:1174`)
  are reached only by a Model built without `WithConfig` — tests and library use;
- the `standalone` landing in `TestLoneAutoDrill`, and the standalone rows of
  `TestLoneDrilled_BackNavigation` (`esc` no-op, `q` quits), pin behaviour no user can reach;
- a run with no `servers.yml` reaches the lone auto-drill only through the `Local` entry.

**Unresolved:** is the grouped branch a supported library entry, or dead code to delete with its arms and
pins? If it is supported, say so in the architecture doc; if not, the standalone landing and the
standalone `canGoBack()` root go with it. Settle that before any code.

Raised as a pre-existing finding in review of the lone auto-drill change
(`docs/plans/20261208-lone-auto-drill.md`) and kept out of its scope.
