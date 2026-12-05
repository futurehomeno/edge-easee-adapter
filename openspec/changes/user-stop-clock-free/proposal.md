# A user stop ends on the order of observations, not on clocks

## Why

The end of a user stop compares the hub time of the stop with Easee's observation time (issue 71). A hub clock that
runs fast keeps the stop after the user resumes in the Easee app or unplugs the car, and every later `set_current` is
only kept.

## What Changes

- The stop records no time to compare. It records whether Easee has acted on it: a stopped charger state
  (ready_to_charge, finished, suspended_by_ev) seen after the stop, or already reported when the stop was made.
- Disconnected ends the stop. A change into charging ends it only once Easee has acted on it, so a charging
  observation in flight when the stop was made keeps it.
- Issue 70 is closed as won't-fix: a stop holds, and the cached charging state can be stale (the operator,
  2026-12-05).

## Impact

- `src/internal/db/db.go`, `src/internal/signalr/handler.go`, `src/internal/easee/controller.go`.
- The stop stored by 3.4.2-3.4.4 loads as a stop Easee has not acted on yet.
