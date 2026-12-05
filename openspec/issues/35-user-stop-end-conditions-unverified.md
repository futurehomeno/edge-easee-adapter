# 35: the end of a user stop rests on assumptions not checked on a charger

Found while making a user stop hold until `cmd.charge.start` (issue 33, `configurable-minimum-current`).

- The stop ends by the order of charger states, not by clocks (change `user-stop-clock-free`). Unverified: that Easee
  reports ready_to_charge after a stop, so a later resume from the Easee app ends it.
- A stop Easee accepts but never applies leaves the charger charging while every `set_current` is only stored, so an
  energy manager cannot lower it until a start or an unplugged car. Kept on purpose (the operator, 2026-12-05,
  issue 70).
- Whether a re-plugged car starts by itself is the charger's own setting (observations 42 AUTHORIZATION REQUIRED and
  43 REMOTE START REQUIRED, `openspec/docs/easee-observation-ids.md`). The adapter neither reads nor sets them.
- Energy guard pauses with `cmd.charge.stop` too, so its pause holds the same way and only its `cmd.charge.start`
  resumes the charger.

Reproduce: `cmd.charge.stop`, then `cmd.current_session.set_current 16`: nothing is sent; start charging from the
Easee app: the next value is written.

Closes when measured on a charger: clock skew between hub and Easee timestamps, and a charger that ignores a stop.
