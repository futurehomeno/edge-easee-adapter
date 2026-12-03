# 68 - The offered-pause mark is set at dispatch, so every refusal needs its own rollback

Found: 2026-12-03, review rounds on PR #254 (`fix/charging-fewer-writes`, commits 85c6e09 and c94f311).

## What

`offeredPause` in `src/internal/easee/controller.go` marks "the adapter paused this charger for a
below-minimum offered current". PR #254 uses it to skip a repeated below-minimum value (issue 32).
The mark is set when the pause is dispatched, not when Easee accepts it, and a successful write
does not clear it. Each way the mark can disagree with the wire or with the command waiting in the
channel needed its own rollback:

- the immediate send clears it when the pause fails (original PR),
- the deferred send in `sendPending` clears it when the pause fails (85c6e09),
- that rollback is skipped when a command waits or one was sent since (c94f311),
- the skip of a repeated below-minimum value applies only when nothing waits (c94f311).

The review bot found a new sequence in each of three rounds.

## Left open

- A pause sets the mark (`Swap(true)`) just before it takes `pace`. A refusal rollback of an older
  pause can run between those two steps and clear the new pause's mark. The window is a few
  instructions wide.
- A phase bounce's resume has left the channel and the charger has not reported charging yet. A
  below-minimum value arriving then is skipped, because the mark is still set and nothing waits.
  The next below-minimum value after the charging report sends the pause. Before PR #254 that
  pause waited the 20 s pacing window behind the resume, so the charger ran for a comparable time
  (PR #254, discussion_r4787536599).

## Simpler design, not implemented

Set the mark in `send` only when Easee accepts a below-minimum pause, and clear it on any
successful write or start. The skip then means "the last command on the wire was our pause and
nothing waits", both rollbacks go away, and a sent bounce resume ends the skip at once.

## Question

Rewrite the mark this way in a follow-up change, or keep the current form now that the reported
sequences are covered by tests?
