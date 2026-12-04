# Write the offered current through `set_dynamic_charger_current`

## Why
Easee flags the `dynamicChargerCurrent` property of `POST /api/chargers/{id}/settings` deprecated
(`openspec/docs/easee-cloud-api.json`, issue 59) and confirmed on 2026-12-04: "the command via
settings has been deprecated, but you can change it directly with the DynamicChargerCurrent
endpoint" (`charger_set_dynamic_charger_current`). No removal date is given. The adapter writes
every offered current through that property: each Energy Guard value, each start and resume, and the
resume half of a phase-mode restart. Once Easee drops it, load balancing and every start stop.

Easee's reference also says of the settings write that "frequent use of this endpoint is not
recommend, as these settings are not designed to be changed often".

## What Changes
- The offered current is written as `POST /api/chargers/{id}/commands/set_dynamic_charger_current`
  with `{"amps": <A>, "minutes": 0}`. `minutes` 0 keeps the limit until the next write, a reboot or
  an unplug, as the settings write did. A time to live is not used: when it runs out the limit is
  cleared, and the charger rises to its max current.
- The write succeeds on 200 or 202. Easee documents 200; set-phase-mode and cable-lock, the same
  command family, have answered both.
- The max current stays on `POST /api/chargers/{id}/settings`: `maxChargerCurrent` is not deprecated.
- Version 3.4.4.

Pacing, the dedup on the dynamic-current echo (observation 48) and the echo wait do not change.

## Impact
- Capabilities: `charging-control` (`Easee HTTP Requests`, `Command Response Codes`).
- Code: `src/internal/api/http.go`, `src/internal/api/model.go`.
- The open changes `replace-health-probe` (`Easee HTTP Requests`) and `fewer-charging-writes`
  (`Offered Current`) are aligned, so their archive does not bring the settings write back.
- Not verified on a charger yet (issue 59): that the command write resumes a paused charger as the
  settings write did. `pause_charging` "limits dynamic charger current to 0" and Easee's device
  command 48 says "use 0 to pause charging" (`openspec/docs/easee-amqp-commands.md`), so a write
  above zero is expected to resume.
