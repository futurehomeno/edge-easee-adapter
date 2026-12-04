# The dynamicChargerCurrent setting is flagged deprecated

Found 2026-12-03 while replacing the removed `/health` probe (change `replace-health-probe`).

## What is known
Measured (Easee's OpenAPI spec, `openspec/docs/easee-cloud-api.json`, downloaded 2026-12-03):
- The schema `Easee_Cloud_API_ChargerSettingDTO` carries `"deprecated": true` on the property
  `dynamicChargerCurrent` only. The operation `POST /api/chargers/{chargerId}/settings` is not
  deprecated. No date is stated anywhere in the spec or the docs.
- `POST /api/chargers/{chargerId}/commands/set_dynamic_charger_current` takes integer `amps` and
  `minutes` (0 = until another limit is set), documents the responses 200, 400 and 404, and says the
  limit is cleared when the charger reboots or the cable is disconnected.

Easee, 2026-12-04: "yes, the command via settings has been deprecated, but you can change it
directly with the DynamicChargerCurrent endpoint here
https://developer.easee.com/reference/charger_set_dynamic_charger_current". No removal date given.

Done (change `dynamic-current-command-endpoint`, 3.4.4): the offered current is written as
`{"amps": <A>, "minutes": 0}` to the command endpoint and succeeds on 200 or 202. The adapter still
relies on any dynamic-current write resuming a paused charger.

## Open: verify on a real charger
- that a `set_dynamic_charger_current` write resumes a paused charger, as the settings write did.
  Expected: `pause_charging` "limits dynamic charger current to 0", and device command 48 says "use 0
  to pause charging" (`openspec/docs/easee-amqp-commands.md`);
- that observation 48 (dynamic charger current) echoes the new value;
- which status it answers (documented 200);
- that after a replug the first value of the new session is written and echoed.

Not answered by Easee: the removal date, whether the command endpoint is rate limited, and whether
the cloud forwards an unchanged value (the settings write did not).

## What would close it
Those checks passing on a hub with the 3.4.4 build.
