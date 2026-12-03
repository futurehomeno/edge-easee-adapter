# The dynamicChargerCurrent setting is flagged deprecated

Found 2026-12-03 while replacing the removed `/health` probe (change `replace-health-probe`).

## What is known
Measured (Easee's OpenAPI spec, `openspec/docs/easee-cloud-api.json`, downloaded 2026-12-03):
- The schema `Easee_Cloud_API_ChargerSettingDTO` carries `"deprecated": true` on the property
  `dynamicChargerCurrent` only. The operation `POST /api/chargers/{chargerId}/settings` is not
  deprecated. No date and no replacement is stated anywhere in the spec or the docs.
- `POST /api/chargers/{chargerId}/commands/set_dynamic_charger_current` takes integer `amps` and
  `minutes` (0 = until another limit is set), documents the responses 200, 400 and 404, and says the
  limit is cleared when the charger reboots or the cable is disconnected.

Measured (code): the adapter writes the offered current as `{"dynamicChargerCurrent": <A>}` to
`POST /api/chargers/{id}/settings` (`UpdateDynamicCurrent`, `src/internal/api/http.go`), accepts only
202 for it, and relies on any dynamic-current write resuming a paused charger.

Assumed: the command endpoint is the intended successor; Easee has not said so.

## Open before any migration
Verify on a real charger:
- that a `set_dynamic_charger_current` write resumes a paused charger, as the settings write does;
- that observation 48 (dynamic charger current) echoes the new value;
- which status it answers (documented 200, the settings write answers 202);
- what the clearing on reboot or cable disconnect means for an offered current set before a car is
  plugged in, and that whole amps are enough (the settings write takes a double).

## What would close it
A change moving the offered-current write to the command endpoint after those checks, or a recorded
decision to stay on the settings write while Easee keeps accepting it.
