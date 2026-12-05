## MODIFIED Requirements

### Requirement: Application Login Lifecycle
`cmd.auth.login` SHALL log in through the authenticator and then register the selected chargers. When the login
fails and the credential store holds no session, or the chargers cannot be registered, the app SHALL be marked not
configured (app health not configured, config not configured, disconnected, not authenticated) and the error SHALL be
returned. When the login fails while a session is stored, the app SHALL keep its state and the error SHALL be
returned: the authenticator stores nothing on a failure, so the stored session and the SignalR client keep working,
and `cmd.auth.logout` is the route that ends a session. The app SHALL NOT add the username to the returned error:
it is the account e-mail and would otherwise reach the hub log. On success the app SHALL be marked running (configured,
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

#### Scenario: login error carries no e-mail
- **WHEN** the authenticator refuses a login for `jane@example.com` with a cause that does not contain the address
- **THEN** the returned error names the cause and does not contain `jane@example.com`

#### Scenario: chargers cannot be registered
- **WHEN** the login succeeds but registering the chargers fails
- **THEN** the app is not configured, not authenticated and disconnected, and the error is returned

#### Scenario: ping fails after the login
- **WHEN** the login and the registration succeed but the ping fails
- **THEN** the app is running, configured and authenticated, and disconnected
