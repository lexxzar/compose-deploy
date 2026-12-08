---
worth: later
where: internal/tui/app.go:2549
added: 2026-12-08
---
# the fast track and the lone auto-drill solve one problem with two models

A one-project host can reach the drilled screen two ways, and each way has its own fix for the same
duplicate grouped frame:

| path | marker | `esc` from the drilled screen | the one-group grouped frame |
| --- | --- | --- | --- |
| `entryLocal` fast track (cwd compose file) | `drilledFromHost = true` | drills OUT to the grouped view | `loneLandingSkip` skips it to the server list from the `servicesMsg` handler |
| lone auto-drill (forward landing, one group) | `loneDrilled = true` | goes to the server list directly | never shown |

Both live in `docs/architecture/tui-multi-project.md` (landing section). The fast track keeps the older
model: it lands on the grouped view for a moment, and a message handler then moves the app off the
container screen. The lone auto-drill never lands there. The result is two one-shots
(`loneLandingSkip`, `loneAutoDrill`), two sets of acting-user guards, and two accepted race paragraphs for
one user-visible rule: "on a one-project host, `esc` from the project goes to the server list".

The candidate is to set `loneDrilled` on the fast track when the drilled status proves the local project
is the host's only one, and delete `loneLandingSkip`. That proof is the hard part. The fast track has no
project name and no host listing at entry (it builds an unnamed `Compose` for the cwd), so it cannot see
whether a second project or unmanaged containers run on the host. The skip answers that question with the
grouped payload it already fetches.

**Unresolved:** what proves "this is the only project" at fast-track entry without a host-wide `docker ps`
on every `Local` pick? Settle that before any code.

Out of scope for the lone auto-drill change (`docs/plans/20261208-lone-auto-drill.md`), which left the fast
track and `loneLandingSkip` unchanged on purpose.
