# Design

## An unchanged value waits for a different echo (issue 3)

Decided by the operator (2026-12-03): an unchanged offered current is skipped for longer, until the
charger reports a different value. Inside `offered_current_wait_time` the requested value alone
decides, as before: the echo may not have landed yet. After it, the charger's dynamic current
(observation 48) decides. What resets the dedup:

- a reboot or an unplug: Easee clears the dynamic limit and the charger reports another value;
- a stream outage: a reboot during it reaches the cache only with the replay after the reconnect,
  so while the charger is not connected the value is rewritten once per window, as before;
- a session end: the handler clears the requested value to 0, so the next session's first value
  differs and is written;
- a pause: Easee sets the dynamic current to 0 on a stop, and the adapter's own resume and every
  start bypass the dedup anyway.

A value Easee clamps below the request (a circuit limit, for example) never echoes equal, so it is
rewritten once per window as before.

## A repeated pause reads the cached state (issue 32)

The repeat is skipped while the adapter's own pause holds and the cached reported state
(`cache.ReportedState`, charging also when a power reading is not older than the state) is not
charging. The state report method is not used: it fails when the stream is down, which would read as
"not charging" and skip a pause that is needed. A charger resumed elsewhere reports charging, so the
pause is sent again, as before.

The pause memory used to survive a `cmd.charge.start`. With the skip, a sub-minimum value right after
a start, before the charger reports charging, would have been dropped and the start would have won
although it came first (The Last Command Always Wins). A start now clears the memory once Easee
accepted or stored it; a failed start keeps it.

## The slow-session floor is the minimum (issue 53)

A slow session stays exempt from `initial_charging_current` (issue 44), but a current below
`min_charging_current` is raised to the minimum: the minimum is the point below which the adapter
pauses, so writing less contradicts it. This also covers a start in mode `slow` with no slow current
configured. A configured `slowChargingCurrentInAmperes` is still used as it is.
