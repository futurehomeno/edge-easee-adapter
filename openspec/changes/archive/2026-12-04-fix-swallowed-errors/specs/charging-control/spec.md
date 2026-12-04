## MODIFIED Requirements

### Requirement: Max Current
`cmd.max_current.set` SHALL write the charger's max current and then wait up to
`current_wait_duration` for the charger to echo the new value over SignalR, so the forced report that
cliffhanger publishes afterwards carries the applied value. A write not echoed in that time SHALL
still succeed and SHALL be logged as a warning with the charger ID.

#### Scenario: max current set
- **WHEN** a new max current is written successfully
- **THEN** the adapter waits up to `current_wait_duration` for the echoing observation and then
  returns successfully, whether or not the echo arrived

#### Scenario: max current not echoed
- **WHEN** a new max current is written successfully but not echoed within `current_wait_duration`
- **THEN** the command succeeds and a warning naming the charger and the current is logged

#### Scenario: write fails
- **WHEN** the Easee call fails
- **THEN** the error is returned and no wait happens
