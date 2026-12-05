## MODIFIED Requirements

### Requirement: A User Stop Holds Until A Start
`cmd.charge.stop` SHALL mark the charger user-stopped in the adapter's database, so the mark survives an adapter
restart. While it is marked, `cmd.current_session.set_current` SHALL send nothing to Easee, a sub-minimum value
included, and SHALL only keep the value as the requested current, so the next `cmd.charge.start` starts at it (a
sub-minimum one at the initial charging current, Start Charging); the adapter's own pause stays unmarked. A phase mode
change SHALL NOT bounce the session while it is marked. Easee resumes a stopped charger on any dynamic-current write,
so only `cmd.charge.start` may start charging after a user stop (the operator, 2026-11-23). A stop that Easee refused
or never applied holds as well, also while the charger still reports charging (the operator, 2026-12-05). Not met yet:
a value under 6 A that arrives at the same moment as the stop can be dropped instead of kept (issue 40, open).

The mark SHALL end on `cmd.charge.start`, and SHALL be put back when the start's write fails. A start stored in the
channel has already been answered as accepted: its later failure is only logged and the mark stays ended, so the next
value resumes the charger as the start asked.

The mark SHALL also end on a charger state observation handled after the stop that is disconnected (the car
unplugged), or a change into charging (started from the Easee app, for example) once Easee has acted on the stop.
Easee has acted on it when a stopped state (ready_to_charge, finished or suspended_by_ev) was handled after the stop,
or was the reported state when the stop was made. The hub clock and Easee's observation time SHALL NOT be compared:
the hub clock can run minutes off. A stop made while the observation is being handled SHALL hold, whatever the
state. Every other state SHALL keep the mark.

#### Scenario: a value after a user stop
- **WHEN** `cmd.charge.stop` was sent and `cmd.current_session.set_current` arrives with a value at or above the
  minimum
- **THEN** nothing is sent and a later `cmd.charge.start` starts at that value

#### Scenario: a sub-minimum value under a user stop
- **WHEN** `cmd.charge.stop` was sent and a value below the minimum arrives
- **THEN** nothing is sent, and a later valid value sends nothing either

#### Scenario: a start lifts the stop
- **WHEN** `cmd.charge.stop` was sent, then `cmd.charge.start`, then a new value
- **THEN** the start resumes the charger and the value is written as usual

#### Scenario: the start fails
- **WHEN** Easee refuses the write of a `cmd.charge.start` after a user stop
- **THEN** the charger stays marked user-stopped

#### Scenario: the car is unplugged
- **WHEN** the charger reports disconnected after the stop
- **THEN** the mark ends and the next value is written as usual

#### Scenario: charging started elsewhere
- **WHEN** the charger reports ready_to_charge after the stop, then a change into charging
- **THEN** the mark ends

#### Scenario: charging resumed elsewhere after a pause
- **WHEN** the charger reported ready_to_charge when `cmd.charge.stop` was sent, and then reports a change into
  charging
- **THEN** the mark ends

#### Scenario: a charging observation older than the stop
- **WHEN** the charger reported requesting when `cmd.charge.stop` was sent, no stopped state is handled after it,
  and a change into charging arrives
- **THEN** the mark holds

#### Scenario: a charging observation repeated after the stop
- **WHEN** the charger reported charging when `cmd.charge.stop` was sent and reports charging again
- **THEN** the mark holds

#### Scenario: a hub clock that runs fast
- **WHEN** the hub clock runs 2 minutes ahead of Easee, the stop is acted on, and the car is unplugged 1 minute later
- **THEN** the mark ends

#### Scenario: Other states keep a user stop
- **WHEN** the charger reports error, await_auth, de_auth, unknown or offline after the stop
- **THEN** the mark holds

#### Scenario: an adapter restart keeps the stop
- **WHEN** the adapter restarts after `cmd.charge.stop` and a value arrives
- **THEN** nothing is sent

#### Scenario: a stop between a value's check and its write
- **WHEN** a value under 6 A, outside the chargepoint service lock, passes the user-stop check and
  `cmd.charge.stop` lands before its write takes the channel
- **THEN** the write is not sent and the stop stays the last command

#### Scenario: a stop made while an observation ends an older one
- **WHEN** a charger state that ends the user stop is being handled and `cmd.charge.stop` lands meanwhile
- **THEN** the new stop holds

#### Scenario: a phase mode change under a user stop
- **WHEN** the charger still reports charging after `cmd.charge.stop` and a new phase mode is set
- **THEN** the mode is sent but the session is not bounced
