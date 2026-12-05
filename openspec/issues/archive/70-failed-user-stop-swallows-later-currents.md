# A failed user stop swallows every later offered current

`StopChargepointCharging` (`src/internal/easee/controller.go`) stores the user stop before `dispatch` and keeps it when
the stop fails, at once or deferred in `sendPending`. While it is stored, `SetChargepointOfferedCurrent` only caches the
value and answers success. Energy Guard's own pause uses `cmd.charge.stop` as well.

## Repro

- The charger charges at 16 A. `cmd.charge.stop` gets a 5xx or a timeout, or Easee accepts it and the charger keeps
  charging.
- Energy Guard sends `set_current 6` to protect the main fuse. The adapter answers success and sends nothing.
- The charger stays at 16 A until the car is unplugged, a new change into charging, or a `cmd.charge.start`.

The stop is stamped on the attempt on purpose: a stop that timed out may still have reached Easee, and rolling it back
would let the next `set_current` resume a charger the user stopped.

## Open

Roll the stop back when Easee refused it (4xx/5xx) but keep it on a timeout? Or keep sending lower currents (never
higher) while the charger is still seen charging under a user stop?

Found by /code-review on PR #222.

## Closed: won't fix

The operator, 2026-12-05: a stop holds once it is stopped, and the cached charging state can be stale, so sending
currents because the charger is still "seen charging" would break the stop.
