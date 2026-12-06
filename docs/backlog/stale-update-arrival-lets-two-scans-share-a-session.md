---
worth: later
where: internal/tui/app.go:1560
added: 2026-12-06
---
# a stale update arrival lets two scans share a session

`updatesMsg` clears `m.updateInFlight` before the session check, on every arrival. This is deliberate:
CLAUDE.md pins it, and the comment above the clear calls the stacked scan "wasteful but harmless".

The review of the fast-track lone-landing skip says it is not harmless:

1. The user selects Local again while its update scan is pending. The new context starts a new scan.
2. The OLD scan's response arrives during the new scan and clears the guard.
3. A `U` press starts a second scan in the CURRENT session.
4. Both scans pass the session gate. If the first fails after the second succeeds, its error
   overwrites the success in `updateCache` and clears the update glyphs.

Suggested fix from the review: check the session before the clear. That reverses a pinned rule, and the
rule exists because a skipped clear once latched the guard.

**Unresolved:** is the overwrite real enough to change the rule, or does a narrower guard (drop a
current-session failure older than a cached success) fix it without the latch risk? Settle that before
any code.

Raised by the Codex pass of the revmux round `fix-fast-track-lone-landing-skip/01-initial`.
