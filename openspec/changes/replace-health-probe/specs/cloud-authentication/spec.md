## MODIFIED Requirements

### Requirement: Connection State From Ping
`RefreshToken` SHALL ping Easee with the authenticated read `GET /api/accounts/profile` and set the
lifecycle connection state from the outcome. A failure SHALL set the state to disconnected;
`ErrNotLoggedIn` and `ErrRefreshBackoff` SHALL be logged at debug level and any other failure at
warning level. A success following a disconnected state SHALL log the reconnection and set the state
to connected.

#### Scenario: ping succeeds after an outage
- **WHEN** the ping succeeds and the previous state was disconnected
- **THEN** a reconnection is logged and the connection state becomes connected

#### Scenario: ping fails while backing off
- **WHEN** the ping fails with `ErrRefreshBackoff`
- **THEN** the reason is logged at debug level and the connection state becomes disconnected

### Requirement: Application Login Lifecycle
`cmd.auth.login` SHALL log in through the authenticator and then register the selected chargers. When the login
fails and the credential store holds no session, or the chargers cannot be registered, the app SHALL be marked not
configured (app health not configured, config not configured, disconnected, not authenticated) and the error SHALL be
returned. When the login fails while a session is stored, the app SHALL keep its state and the error SHALL be
returned: the authenticator stores nothing on a failure, so the stored session and the SignalR client keep working,
and `cmd.auth.logout` is the route that ends a session. On success the app SHALL be marked running (configured,
authenticated, connected) and then ping Easee with `GET /api/accounts/profile`, so a failed ping leaves it
authenticated but disconnected.

#### Scenario: successful login
- **WHEN** Easee accepts the credentials and the chargers are registered
- **THEN** the app is running, configured, authenticated and connected

#### Scenario: Easee refuses the login
- **WHEN** the authenticator returns an error and no session is stored
- **THEN** the app is not configured, not authenticated and disconnected, and the error is returned

#### Scenario: login refused on a running app
- **WHEN** the app runs on a stored session and the authenticator refuses a new login, for a wrong or blank
  password
- **THEN** the app stays running, configured, authenticated and connected, the stored session is kept, and the
  error is returned

#### Scenario: chargers cannot be registered
- **WHEN** the login succeeds but registering the chargers fails
- **THEN** the app is not configured, not authenticated and disconnected, and the error is returned

#### Scenario: ping fails after the login
- **WHEN** the login and the registration succeed but the ping fails
- **THEN** the app is running, configured and authenticated, and disconnected
