## MODIFIED Requirements

### Requirement: Connectivity And Ping
The thing connector SHALL report connectivity as an indirect cloud connection, up only when the
SignalR manager considers the charger connected. A ping SHALL succeed only when both the Easee
ping read `GET /api/accounts/profile` succeeds and the manager considers the charger connected. A
failed ping read, including a missing access token, SHALL be logged as a warning with the charger ID
and the error.

#### Scenario: SignalR down
- **WHEN** the manager does not consider the charger connected
- **THEN** connectivity is reported down and the reason is logged at debug level

#### Scenario: HTTP health check fails
- **WHEN** the Easee ping read fails or no access token is available
- **THEN** the ping result is failed and a warning naming the charger and the error is logged
