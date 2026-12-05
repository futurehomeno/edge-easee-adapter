# A 0 A current under a user stop forgets the slow session

Under a user stop `SetChargepointOfferedCurrent` (`src/internal/easee/controller.go`) caches any value with the time it
arrived. `forgetEndedSlowSession` reads a cached value of 0 or less stamped after `slowSince` as a session end and forgets
the slow start.

## Repro

- The user starts in slow mode (10 A), then stops.
- Energy Guard sends `set_current 0`, which is cached.
- A `cmd.charge.start` without a mode (a load balancer resuming, or the hub) finds no slow session and a cached 0, falls
  into the `startCurrent <= 0` case and starts at the max current, 32 A.

## Open

Skip caching values of 0 or less under a user stop, or keep the session-end marker apart from the requested current?

Found by /code-review on PR #222.
