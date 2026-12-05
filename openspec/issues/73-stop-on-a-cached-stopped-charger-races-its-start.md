# 73: a stop on a charger cached as stopped can be ended by a start already on its way

`StopChargepointCharging` marks the stop as acted on at once when the reported state is ready_to_charge,
suspended_by_ev or finished: such a charger reports no new stopped state, so without the mark a resume from the Easee
app would never end the stop (Energy Guard paused it, then the user stops and resumes in the app).

The cost: when Easee starts charging in the same second the user stops, the charging observation already on its way
arrives as a change into charging and ends the stop. The next `set_current` then resumes the charger.

## Open

Is the window of one observation's delivery acceptable, or should a stop on a stopped charger wait for one more
observation of any state before it counts as acted on?

Found while making the user stop clock-free (change `user-stop-clock-free`).
