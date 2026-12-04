## ADDED Requirements
### Requirement: Hub Invocations One At A Time
The SignalR client SHALL send hub calls one at a time: a call made while another is in flight SHALL be sent only after that one has its result or has timed out. philippseith/signalr v0.11.0 can give two concurrent invocations the same ID, and the second completion for that ID closes the connection. The `signalr_invoke_timeout` of a call SHALL count from when its turn comes, not from when it was made.

#### Scenario: chargers subscribe at once
- **WHEN** several chargers are subscribed concurrently on a live connection
- **THEN** each `SubscribeWithCurrentState` is sent only after the previous one has its result, so no two hub calls are in flight together

#### Scenario: calls wait their turn
- **WHEN** hub calls wait their turn longer than `signalr_invoke_timeout` in total, and each gets its result within that time once sent
- **THEN** every call succeeds
