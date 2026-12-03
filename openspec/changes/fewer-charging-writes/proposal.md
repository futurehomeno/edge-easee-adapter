# Fewer charging writes

## Why
Energy Guard resends its target current on every balancing tick (about every 38 s). On one hub 556
of 807 such requests became Easee writes of an unchanged 13 A, because the dedup skips a repeat only
inside `offered_current_wait_time` (issue 3). Every repeated sub-minimum value sends
`pause_charging` again, each followed by a re-sync (issue 32). And a slow session resumed by a start
without a mode writes a kept sub-minimum value, below `min_charging_current` (issue 53).

Easee's API reference (`openspec/docs/easee-cloud-api.json`, added by change
`replace-health-probe`): the charger-settings write the adapter uses "will only forward commands to
device if new value != old value" and is "rate limited at max 20 requests per minute"; the dynamic
charger current limit "is always cleared when the charger reboots or the charging cable is
disconnected" (`set_dynamic_charger_current`). A rewrite of an unchanged value therefore only spends
the rate limit, unless the charger dropped the value, which its dynamic-current echo shows.

## What Changes
- An unchanged offered current is skipped until the charger reports a different dynamic current
  (observation 48), not only inside the wait window (the operator, 2026-12-03, issue 3).
- A sub-minimum value while the adapter's own pause holds and the charger does not report charging
  sends nothing; while it reports charging, the pause is sent again (issue 32).
- A `cmd.charge.start` ends the adapter's own pause, so a sub-minimum value after it pauses again
  even before the charger reports charging.
- A start in a slow session is raised to `min_charging_current`, never to the initial current
  (issue 53). A slow start with no slow current configured and a cached value below the minimum
  now starts at the minimum.

## Impact
- Capabilities: `charging-control` (`Offered Current`, `Sub-Minimum Current Pauses`, `Start Charging`).
- Code: `src/internal/easee/controller.go`.
- The `Offered Current` and `Sub-Minimum Current Pauses` deltas build on the text of the pending
  changes `fix-swallowed-errors` and `offered-current-normal-path`: archive those first.
