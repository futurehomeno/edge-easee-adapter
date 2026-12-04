# 32: every sub-minimum offered current sends pause_charging again

Found while adding `min_charging_current` (`configurable-minimum-current`).

A sub-minimum value is not deduplicated: an energy manager resending 0 A on every balancing tick (about every 38 s,
issue 3) sends `pause_charging` once per `offered_current_wait_time` window, each followed by a re-sync. Chosen
because it fails safe - the charger stays paused even if something else resumed it - and it mirrors issue 3, where an
unchanged current is rewritten once the window passes.

Unknown: what Easee answers to `pause_charging` on a charger already paused. If it is an error, the routing divert
leaves the message to cliffhanger, which then answers with its own "at least 6A" error.

Also changed alongside: `initial_charging_current` had no FIMP route on Easee; it now has get/set routes and a setter
(6–32 A, never below the minimum). The test configs under `testdata/` carry neither current setting, as before.

Closes when measured on a charger (answer to a repeated `pause_charging`) and the operator decides whether repeats
within the adapter's own pause should be skipped.

Update (2026-11-23): under a user stop a sub-minimum value sends nothing (issue 33), so the repeat happens only within
the adapter's own pause.

## Outcome (2026-12-03)
Decided by the operator: repeats within the adapter's own pause are skipped (change `fewer-charging-writes`). While the
pause holds, a further sub-minimum value sends nothing, neither a pause nor a re-sync, unless the cached reported state
is charging: then the pause is sent again, the fail-safe for a charger resumed elsewhere. The cached state is read
directly, so a lost stream does not skip a needed pause. A `cmd.charge.start` now clears the pause memory, so a
sub-minimum value right after a start pauses again before the charger reports charging. Easee's answer to
`pause_charging` on a paused charger is still not measured; it is now sent only to a charger that reports charging.
