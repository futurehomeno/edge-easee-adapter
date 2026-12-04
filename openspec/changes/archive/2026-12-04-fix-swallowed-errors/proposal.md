# Log the errors and missed echoes that were dropped silently

## Why
The 2026-11-28 adapter error scan found three places where a failure leaves no trace in the log:
- Thing creation keeps the stored grid type or max current when the charger config or site refresh
  fails, and says nothing, so a charger created from stale topology looks healthy in the log.
- `connector.Ping` turns token errors (not logged in, backoff) and transport errors into a failed
  ping with no log; only non-2xx answers are logged by the HTTP client.
- `SetChargepointMaxCurrent` ignores whether the charger echoed the new max current, and
  `SetChargepointOfferedCurrent` drops the same flag, so a write the charger never applied answers
  success with nothing logged. The start path already logs it.

## What Changes
- A config or site refresh that fails while the stored state already holds that data is logged as a
  warning with the charger ID; the stored data is still kept.
- A failed ping health check is logged as a warning with the charger ID and the error.
- A max-current write not echoed within `current_wait_duration` is logged as a warning; an
  offered-current write sent at once and not echoed in that time is logged at info, like the start.

## Impact
- Affected specs: `charger-discovery`, `reporting`, `charging-control`
- Affected code: `src/internal/easee/controller.go`, `src/internal/easee/connector.go`
