## MODIFIED Requirements

### Requirement: Offered Current
`cmd.smart_charge.set` SHALL write the dynamic current through the per-charger command channel. The
requested value SHALL be clamped to the cached max current, or to 32A when no max current is cached,
logging the clamp. Unless forced, a value equal to the last requested value within
`offered_current_wait_time` SHALL be skipped. When the write goes out immediately, the requested
value SHALL be cached with the current hub time and the adapter SHALL wait up to
`current_wait_duration` (default 3s) for the charger to echo it back over SignalR; a deferred write
does both when it is sent. The wait SHALL resolve on either the value delivered by the notification
or the value the cache holds when it wakes: notifications are dropped on a full listener buffer, so
neither source alone sees every echo - a confirmation immediately superseded by a further
observation is gone from the cache, while a delivered value can itself be the stale one. An
immediate write not echoed within `current_wait_duration` SHALL still succeed and SHALL be logged at
info level with the charger ID: the echo often lands later, and the state report shows the applied
value.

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

#### Scenario: rate limit hit
- **WHEN** a different current is requested within `offered_current_wait_time` of the last send
- **THEN** the write is stored rather than refused, and the command succeeds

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
