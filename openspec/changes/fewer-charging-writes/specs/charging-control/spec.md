## MODIFIED Requirements

### Requirement: Offered Current
`cmd.current_session.set_current` SHALL write the dynamic current through the per-charger command
channel. The requested value SHALL be clamped to the cached max current, or to 32A when no max
current is cached, logging the clamp when the requested value or the limit differs from the
charger's previous clamp, and not on a repeat: Energy Guard resends its target current on every
balancing tick. A `cmd.current_session.set_current` that is not clamped SHALL reset this, so the
next clamp is logged; a start or a phase-mode restart SHALL clamp without logging and SHALL NOT
reset it. Unless forced, a value equal to the last requested value SHALL be skipped within
`offered_current_wait_time` of that request, and after it for as long as the charger reports that
value as its dynamic current (observation 48) and is connected; once the charger reports a different
one, or while it is not connected, the value SHALL be written again (the operator, 2026-12-03,
issue 3). A session end clears the requested
value, so the first value of a new session is always written. Easee's API reference
(`openspec/docs/easee-cloud-api.json`) says the charger-settings write the adapter uses "will only
forward commands to device if new value != old value" and is "rate limited at max 20 requests per
minute", and that the dynamic charger current limit "is always cleared when the charger reboots or
the charging cable is disconnected" (`set_dynamic_charger_current`): rewriting an unchanged value
only spends the rate limit, unless the charger dropped it, which its echo shows. When the write goes
out immediately, the requested value SHALL be cached with the current hub time and the adapter SHALL
wait up to `current_wait_duration` (default 3s) for the charger to echo it back over SignalR; a
deferred write does both when it is sent. The wait SHALL resolve on either the value delivered by
the notification or the value the cache holds when it wakes: notifications are dropped on a full
listener buffer, so neither source alone sees every echo - a confirmation immediately superseded by
a further observation is gone from the cache, while a delivered value can itself be the stale one.
An immediate write not echoed within `current_wait_duration` SHALL still succeed and SHALL be logged
at info level with the charger ID: the echo often lands later, and the state report shows the
applied value.

#### Scenario: the echo is immediately superseded
- **WHEN** the awaited current is observed and then at once replaced by a different value
- **THEN** the wait still succeeds, on the delivered notification

#### Scenario: immediate write not echoed
- **WHEN** a current written at once is not echoed within `current_wait_duration`
- **THEN** the command succeeds and an info line naming the charger and the current is logged

#### Scenario: value above the max
- **WHEN** 40A is requested and the cached max current is 32A
- **THEN** the clamp is logged and 32A is sent

#### Scenario: no max current cached
- **WHEN** 40A is requested and no max current is cached
- **THEN** the value is clamped to 32A

#### Scenario: repeated value inside the wait window
- **WHEN** the same current is requested again within `offered_current_wait_time`
- **THEN** no HTTP call is made and the command succeeds

#### Scenario: repeated value the charger still reports
- **WHEN** the same current is requested again 60 s after the last request and the charger reports
  it as its dynamic current
- **THEN** no HTTP call is made and the command succeeds

#### Scenario: repeated value the charger no longer reports
- **WHEN** the same current is requested again 60 s after the last request and the charger reports
  a different dynamic current, after a reboot for example
- **THEN** the value is written again

#### Scenario: repeated value while the stream is down
- **WHEN** the same current is requested again 60 s after the last request, the cached dynamic
  current still equals it, and the charger is not connected
- **THEN** the value is written again: a reboot during the outage shows only in the replay after the
  reconnect

#### Scenario: rate limit hit
- **WHEN** a different current is requested within `offered_current_wait_time` of the last send
- **THEN** the write is stored rather than refused, and the command succeeds

#### Scenario: repeated clamp
- **WHEN** 20A is requested several times while the cached max current stays 13A
- **THEN** the clamp is logged once and every request is clamped to 13A

#### Scenario: start between repeated clamps
- **WHEN** 20A is requested at a 13A max, charging is started at a cached 16A, and 20A is requested
  again
- **THEN** the start is clamped to 13A without a log line and the clamp is logged once

#### Scenario: clamp changes
- **WHEN** 20A is requested at a 13A max, then 22A at a 13A max, then 22A at a 16A max
- **THEN** the clamp is logged for each of the three requests

#### Scenario: clamp after an unclamped request
- **WHEN** 22A is requested at a 16A max, then 16A, then 22A again
- **THEN** the clamp is logged for both 22A requests

### Requirement: Sub-Minimum Current Pauses
A `cmd.current_session.set_current` below `min_charging_current` (default 6 A), 0 A included, SHALL
pause the charger with the Easee pause-charging command, through the per-charger command channel
like `cmd.charge.stop`, and the adapter SHALL remember that pause as its own. The next value at or
above the minimum SHALL be written as the dynamic current with the recent-value dedup bypassed, which
resumes the charger, and SHALL clear that memory. A `cmd.charge.stop` SHALL
clear it too: under a user stop no value resumes the charger (A User Stop Holds Until A Start).
A `cmd.charge.start` that Easee accepts, or that is stored in the channel, SHALL clear it too; a
failed start keeps it.
Not met yet: two sub-minimum values handled at the same moment can leave the pause unremembered
when the first one's pause command fails (issue 40, open).

While the adapter remembers its own pause, a further sub-minimum value SHALL send nothing, neither a
pause nor a re-sync, unless the charger's cached reported state is charging (a power reading not
older than the state counts) or a command waits in the channel: then the pause SHALL be sent again,
since something else resumed the charger (issue 32), or displaces the waiting command, a phase
bounce's resume among them. The cached state SHALL be read even while the stream is down, so a lost
stream does not skip a pause that is needed. A pause waiting in the channel that Easee then refuses
SHALL clear that memory, so the next sub-minimum value sends the pause again, unless a newer command
waits in the channel or was sent since.

Every value, 0 A included, SHALL reach the controller through the framework's chargepoint handler,
which sends the current-session report on success and answers a failure with one error report. The
controller SHALL be called once per command. The framework checks a max current against 6 A.

#### Scenario: an energy manager sets 0 A
- **WHEN** `cmd.current_session.set_current` arrives with a value of 0
- **THEN** the pause-charging command is sent and no dynamic current is written
- **AND** exactly one current-session report is sent

#### Scenario: a current below a raised minimum
- **WHEN** `min_charging_current` is 10 and `cmd.current_session.set_current` arrives with 8
- **THEN** the charger is paused and no dynamic current is written

#### Scenario: a repeated sub-minimum value while paused
- **WHEN** the adapter paused the charger for a sub-minimum value, the charger does not report
  charging, and another sub-minimum value arrives
- **THEN** nothing is sent and no re-sync is scheduled

#### Scenario: a repeated sub-minimum value while the charger charges
- **WHEN** the adapter paused the charger, the charger reports charging (resumed from the Easee app,
  for example), and another sub-minimum value arrives
- **THEN** the pause-charging command is sent again

#### Scenario: a repeated sub-minimum value after a refused deferred pause
- **WHEN** a sub-minimum value's pause waited in the channel, Easee refused it, the charger does not
  report charging, and another sub-minimum value arrives
- **THEN** the pause-charging command is sent again

#### Scenario: a refused pause while a newer pause waits
- **WHEN** a deferred pause is refused while a newer sub-minimum value's pause waits in the channel,
  the newer pause succeeds, and a valid value equal to the last one written arrives
- **THEN** the dynamic current is written anyway, resuming the charger

#### Scenario: a repeated sub-minimum value while a bounce's resume waits
- **WHEN** the adapter paused the charger, a phase bounce paused it again and its resume waits in the
  channel, the charger does not report charging, and another sub-minimum value arrives
- **THEN** the pause displaces the resume and the resume is never sent

#### Scenario: a sub-minimum value after a start
- **WHEN** the adapter paused the charger, `cmd.charge.start` resumed it, and a sub-minimum value
  arrives before the charger reports charging
- **THEN** the pause-charging command is sent

#### Scenario: the next valid value resumes the adapter's pause
- **WHEN** the adapter paused the charger for a sub-minimum value and a value at or above the minimum
  arrives, equal to the last one written inside `offered_current_wait_time`
- **THEN** the dynamic current is written anyway, resuming the charger

#### Scenario: a pause arrives while a valid value is being written
- **WHEN** a value at or above the minimum is still on its way to Easee and a sub-minimum value arrives
- **THEN** the pause stays the adapter's own once the write returns, and the next valid value resumes it

#### Scenario: a valid value arrives while the pause is being sent
- **WHEN** a sub-minimum value's pause is still on its way to Easee and a value at or above the
  minimum arrives, equal to the last one written inside `offered_current_wait_time`
- **THEN** the value is written anyway, resuming the charger

#### Scenario: a user stop is not resumed by the adapter
- **WHEN** the adapter paused the charger, then `cmd.charge.stop` arrives, then a value at or above
  the minimum equal to the last one written inside `offered_current_wait_time`
- **THEN** nothing is sent, and the value is kept only for the next `cmd.charge.start`

#### Scenario: a current under 6 A at a lowered minimum
- **WHEN** `min_charging_current` is 1 and `cmd.current_session.set_current` arrives with 3
- **THEN** 3 A is written as the dynamic current and a current-session report is sent

#### Scenario: the pause fails
- **WHEN** the pause for 3 A is refused by Easee
- **THEN** the pause-charging command is sent once and the caller is answered with one error report

#### Scenario: the pause is sent but the session report fails
- **WHEN** the pause for 0 A succeeds and the current-session report cannot be sent
- **THEN** the framework answers the caller with an error report

#### Scenario: a negative value
- **WHEN** the value is below zero
- **THEN** the framework answers with an error report and the controller is not called

### Requirement: Start Charging
`cmd.charge.start` SHALL resume the charger by writing a dynamic current, because the Easee resume
command clears the dynamic current. A start SHALL be a session start when the charger has not been
observed charging since the car was connected or since the previous session ended (the
session-finished observation); a `set_current` before it SHALL NOT make it a resume. Every later
start in the same session SHALL be a resume. Whether the session has charged is kept in memory: after
an adapter restart the replayed charger state sets it again when the charger is charging.

The starting current SHALL be chosen as follows. While the adapter's own pause for a sub-minimum
offered current is remembered (Sub-Minimum Current Pauses), or when the cached requested current is
below `min_charging_current` (a value kept under a user stop), a start that is not slow SHALL start at
the greater of `initial_charging_current` and `min_charging_current`, whether or not the session has
charged, as the Zaptec adapter does (issue 44, the operator, 2026-11-24: "when below minimum, charging
should start with initial_charging"). Otherwise: the cached requested offered current; if that is zero
or less — meaning unknown, either because no load balancer ever set one or because the
session-finished observation cleared it — the cached max current instead, so installs without a power
manager start at full current; if that is also zero — meaning the cache has not been seeded by an
observation since the last restart — 32A, the same ceiling the offered-current write already falls
back to, so a restart does not leave the charger unstartable until observation 47 arrives. A session
start that is not slow SHALL raise a cached requested current to at least `initial_charging_current`
(default 16A), because some cars need the higher current to start; the balancer adjusts it
afterwards. A resume SHALL start at the cached requested current, the current in force before the
pause, and SHALL NOT raise it to `initial_charging_current` (the operator, 2026-11-24: "initial
current is for session start, not resume"), so a load balancer's resume does not start above the
current it had balanced the charger to. This reverses the decision of 2026-11-23 that every start
that is not slow starts at the initial charging current (issue 42). The charger's max current SHALL
cap the starting current, 32A when it is not known.

A start without a mode SHALL keep the mode of the session it resumes: after a slow start it is not
raised, until a start with a mode arrives or the session ends and the cached requested offered
current is cleared. This memory is not kept across an adapter restart.
A start in a slow session, in mode `slow` or without a mode keeping a slow session, SHALL be raised
to `min_charging_current` when the current chosen above is below it, a value kept under a user stop
for example, and never to `initial_charging_current` (issue 53): below the minimum the adapter
pauses, so it does not start there either.
Slow mode SHALL be exempt from the initial charging current and SHALL instead use
`slowChargingCurrentInAmperes` when that is greater than zero, rounded to the nearest ampere and
not raised to the minimum. A resulting current of zero SHALL fail with `invalid start current`. A
start Easee accepts SHALL succeed even when the charger does not echo it back within the current wait
duration; the miss SHALL be logged at info. A paused charger can take well over that wait to act on the resume, and waiting
longer would hold the chargepoint service lock that a stop or a lower current needs. The state report
shows whether the charger resumed.

#### Scenario: the charger never echoes the start back
- **WHEN** Easee accepts the start and no observation confirms the current within the wait duration
- **THEN** the command succeeds and the missing echo is logged at info

#### Scenario: the start is deferred
- **WHEN** the start arrives within `offered_current_wait_time` of another command
- **THEN** the command succeeds without waiting for an echo, and the write goes out at the deadline

#### Scenario: normal start with a cached current below the floor
- **WHEN** the charger has not charged since the car was connected, a `set_current` of 8A was made
  and a start arrives, with or without a mode, with an initial charging current of 16A
- **THEN** the charger is started at 16A, a session start

#### Scenario: start floor capped by the charger maximum
- **WHEN** the session has not charged, a start without a mode arrives, the cached requested offered
  current is 7A, the initial charging current is 16A and the charger's max current is 10A
- **THEN** the charger is started at 10A

#### Scenario: start without a mode after a cut
- **WHEN** a start without a mode arrives, the cached requested offered current is 7A and the initial
  charging current is 16A
- **THEN** the charger is started at 16A when the session has not charged, a session start, and at
  7A when it has, a resume

#### Scenario: no cached current
- **WHEN** the cached requested offered current is zero or negative and the charger's max current is
  20A
- **THEN** the charger is started at 20A, the cached max current, whether or not the session has
  charged

#### Scenario: resume after an energy-guard pause
- **WHEN** the charger charged in this session, energy guard set 7A, stopped the charger and sends a
  start without a mode, with an initial charging current of 16A
- **THEN** the charger is started at 7A

#### Scenario: resume after a user stop
- **WHEN** the charger charged in this session at 10A, the user stopped it and starts it in mode
  `normal`
- **THEN** the charger is started at 10A

#### Scenario: resume capped by the charger maximum
- **WHEN** the session charged at 20A and the charger's max current is now 10A
- **THEN** the resume starts at 10A

#### Scenario: the next session starts again at the floor
- **WHEN** the charger charged, the session ended, a new car was connected, a `set_current` of 8A was
  made and a start arrives
- **THEN** the charger is started at 16A

#### Scenario: start after the adapter's own pause
- **WHEN** the adapter paused the charger for a value below `min_charging_current` (6A), the value
  before the pause was 10A or 20A, the initial charging current is 16A and the charger's max current
  is 32A
- **THEN** the start writes 16A, whether or not the session had charged

#### Scenario: start after a user stop that kept a sub-minimum value
- **WHEN** the session charged, the user stopped it, a `set_current` of 3A was kept and a start in
  mode `normal` arrives
- **THEN** the charger is started at 16A; with `min_charging_current` 20A and 12A kept, at 20A

#### Scenario: start after the adapter's own pause with a raised minimum
- **WHEN** `min_charging_current` is 10A, the initial charging current is 16A, the charger's max
  current is 8A and the adapter paused the charger
- **THEN** the start writes 8A

#### Scenario: start without a mode in a slow session
- **WHEN** the session was started in mode `slow`, the cached requested offered current is 6A and a
  start without a mode arrives
- **THEN** the charger is started at 6A

#### Scenario: start without a mode in a slow session that kept a sub-minimum value
- **WHEN** the session was started in mode `slow`, the user stopped it, a `set_current` of 3A was
  kept and a start without a mode arrives, with a minimum of 6A and an initial charging current of
  16A
- **THEN** the charger is started at 6A

#### Scenario: start without a mode after the slow session ended
- **WHEN** the slow session ended, a new session that has not charged was started without a mode,
  the cached requested offered current is 7A and a start without a mode arrives
- **THEN** the charger is started at 16A

#### Scenario: the session after a slow one begins with a current
- **WHEN** the slow session ended, the next session's first command is a `set_current` of 7A, the
  session has not charged, and a start without a mode arrives
- **THEN** the charger is started at 16A

#### Scenario: slow start
- **WHEN** the mode is `slow` and `slowChargingCurrentInAmperes` is 6
- **THEN** the charger is started at 6A, without the initial charging current

#### Scenario: slow start with no slow current configured
- **WHEN** the mode is `slow` and `slowChargingCurrentInAmperes` is 0
- **THEN** the cached requested offered current is used unchanged when it is at or above the
  minimum; a cached 3A starts at 6A, the minimum

#### Scenario: nothing to start from
- **WHEN** both the cached requested offered current and the cached max current are zero
- **THEN** the charger is started at 32A rather than failing with `invalid start current`, because
  an unseeded cache after a restart is not the same as a charger that cannot charge
