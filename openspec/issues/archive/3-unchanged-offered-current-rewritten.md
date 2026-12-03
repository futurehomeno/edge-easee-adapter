# An unchanged offered current is rewritten once the wait window passes

Found while fixing the repeated clamp warning (change `clamp-warn-once`).

On one hub Energy Guard sent `set_current 20` 807 times in 8.5 hours (about every 38 s) while the
charger's max was 13 A; 556 of them became Easee writes of an unchanged 13 A.

`setOfferedCurrent` clamps first and then dedups, so the dedup compares the clamped value: it is not
comparing the pre-clamp 20 A. It skips a repeat only while `clock.Since(lastSet) <
offered_current_wait_time` (30 s), which is what the `Offered Current` requirement says. Requests
spaced more than 30 s apart therefore reach Easee every time, even when the value is unchanged.

Open question: is that rewrite meant as a refresh (for example in case Easee or the charger drops the
dynamic current), or should an unchanged value be skipped for longer, until the charger reports a
different offered current or a session starts? Neither the spec nor the code states the reason.

## Outcome (2026-12-03)
Decided by the operator: an unchanged value is skipped for longer, until the charger reports a different one
(change `fewer-charging-writes`). Past `offered_current_wait_time` the dedup compares with the charger's dynamic
current (observation 48): a value the charger still reports is not written again. A reboot or an unplug, which clear
the dynamic limit on Easee, and a session end, which clears the requested value, let the next value through. Easee's
settings write forwards only a changed value and is rate limited to 20 requests per minute
(`openspec/docs/easee-cloud-api.json`), so the rewrites only spent that budget.
