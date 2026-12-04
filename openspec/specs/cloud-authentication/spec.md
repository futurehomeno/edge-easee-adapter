# Cloud Authentication Specification

## Purpose
Obtain and keep alive an Easee cloud session for the hub. Covers the username/password login, the
persisted credential pair, the refresh-token exchange, the backoff and grace policy around
rejections, the auth-loss escalation, and explicit logout.
## Requirements
### Requirement: Password Login
`Authenticator.Login` SHALL exchange a username and password at `POST /api/accounts/login` and
persist the returned credentials, together with the username and password it was called with, in
the credential store. A store write failure SHALL be logged as
a warning and SHALL NOT fail the login, because the credentials remain usable in memory until the
next restart. A successful login SHALL reset the authenticator backoff. A 200 response carrying no
access token SHALL be rejected as an error, on both the login and the token-refresh path.

#### Scenario: successful login
- **WHEN** `Login` is called with credentials Easee accepts
- **THEN** the access and refresh tokens, the username and the password are written to the
  credential store
- **AND** the backoff is reset
- **AND** `Login` returns no error

#### Scenario: credential store write fails
- **WHEN** Easee accepts the credentials but the store write fails
- **THEN** the failure is logged as a warning
- **AND** `Login` returns no error

#### Scenario: Easee rejects the credentials
- **WHEN** Easee rejects the username or password
- **THEN** `Login` returns the error and nothing is persisted

### Requirement: Credential Expiry Derivation
Both token expiry times SHALL be derived from the JWT `exp` claim of the token itself, falling back
to the value supplied by the caller when the claim cannot be read. Easee rotates the refresh token
on every exchange and its response carries no refresh expiry, so the local "refresh token expired"
check depends on this derivation.

#### Scenario: expiry read from the JWT
- **WHEN** a token whose `exp` claim is readable is stored
- **THEN** the stored expiry is the claim value, not the caller-supplied fallback

#### Scenario: unreadable JWT
- **WHEN** the `exp` claim cannot be parsed
- **THEN** the caller-supplied fallback time is stored and the failure is logged at debug level

### Requirement: Access Token Provision
`AccessToken` SHALL return a valid access token, refreshing it proactively through the framework
authenticator's `RefreshLead` window (default 5 minutes before expiry) rather than waiting for the
access token to actually expire. While no password is stored and the refresh token's local expiry
(`RefreshExpiresAt`) is already past and the access token is also expired, the framework SHALL clear the credentials and
return an error identified by `ErrReloginRequired` without attempting an HTTP refresh. When the
framework reports `ErrRefreshSuspended` or `ErrRefreshDeferred` the authenticator SHALL translate
both into `ErrRefreshBackoff`, so callers log them at debug level rather than warning on every
request for the whole grace window.

#### Scenario: token still valid
- **WHEN** `AccessToken` is called and the stored access token expires in more than `RefreshLead`
- **THEN** the stored token is returned without a network call

#### Scenario: refresh token locally expired
- **WHEN** `AccessToken` is called with an expired access token, `RefreshExpiresAt` in the past and
  no password stored
- **THEN** credentials are cleared, the auth-loss handler fires, and an error identified by
  `ErrReloginRequired` is returned

#### Scenario: refresh suspended by backoff
- **WHEN** the framework returns `ErrRefreshSuspended` or `ErrRefreshDeferred`
- **THEN** `AccessToken` returns `ErrRefreshBackoff`

#### Scenario: not logged in
- **WHEN** `AccessToken` is called with an empty credential store
- **THEN** an error identified by `ErrNotLoggedIn` is returned

### Requirement: Refresh Token Exchange
The token exchange SHALL send the expired access token alongside the refresh token to
`POST /api/accounts/refresh_token`. The access token SHALL be looked up by the refresh token the
framework chose rather than read off the store, because Easee rejects a pair drawn from two
different sessions and a login landing mid-exchange would otherwise pair two sessions.

#### Scenario: exchange uses the matching pair
- **WHEN** the framework asks to exchange a refresh token that was rotated but refused by the store
- **THEN** the access token issued alongside that same refresh token is sent with it

#### Scenario: write-through guards a stale rotation
- **WHEN** a refresh completes after a logout or a new login replaced the session
- **THEN** the store write is conditioned on the refresh token the exchange started from and the
  superseded session is not restored

### Requirement: Rejection Grace Before Auth Loss
The authenticator SHALL be configured with a stateful backoff and an unauthorized grace period
(`auth_max_unauthorized`, default 2h). A streak of rejections SHALL have to outlive the grace before
auth loss is concluded, because Easee has historically returned transient 401s on a still-valid
refresh token.

#### Scenario: transient rejection inside the grace
- **WHEN** a refresh is rejected but the streak is younger than the grace period
- **THEN** auth loss is not declared and the refresh is retried after the backoff

#### Scenario: rejection streak outlives the grace
- **WHEN** rejections continue past the grace period
- **THEN** the framework clears the credentials and invokes the auth-loss handler

### Requirement: Auth Loss Escalation
On auth loss the adapter SHALL send the `easee_status_offline` push notification and publish
`cmd.auth.logout` to `pt:j1/mt:cmd/rt:ad/rn:easee/ad:1`. Both SHALL happen on their own goroutine
rather than in the callback, which the framework invokes holding the authenticator lock: a publish
blocks on a saturated or unreachable broker for the transport write timeout, and holding that lock
stalls every access-token caller. Before spawning it, in the callback itself, it SHALL set the
lifecycle to disconnected and auth state `LOST` with the loss reason, so cliffhanger's auth-loss
watcher emits the `auth`/`logged_out` telemetry event and the app state report even when a
re-login follows. It SHALL additionally run a
local logout fallback on that same goroutine, whether or not the publish succeeded, because the
routed handler takes a try-lock that discards rather than queues a concurrent command. The
escalation SHALL compare the credentials against a snapshot taken when the loss was detected —
before the publishes, which are no longer ordered ahead of it — and skip itself when a new session
has replaced the one that triggered the loss.

#### Scenario: auth loss with a reachable broker
- **WHEN** the auth-loss handler runs
- **THEN** the auth state becomes `LOST` with the reason, a push notification is sent,
  `cmd.auth.logout` is published, and the fallback runs

#### Scenario: auth loss is reported to telemetry
- **WHEN** an authenticated session is lost
- **THEN** the lifecycle reaches `LOST` before the logout marks it not-authenticated, so the
  `auth`/`logged_out` telemetry event is emitted

#### Scenario: broker is unreachable
- **WHEN** the auth-loss handler runs while a publish would block
- **THEN** the handler returns without waiting for it, so the authenticator lock is not held

#### Scenario: re-login lands during the escalation
- **WHEN** a fresh login replaces the credentials while the publishes are in flight
- **THEN** the fallback observes the changed credentials and skips the local logout

#### Scenario: notification or publish fails
- **WHEN** either the push notification or the MQTT publish returns an error
- **THEN** the error is logged and the remaining steps still run

### Requirement: Explicit Logout
`Authenticator.Logout` SHALL clear the stored credentials. The application-level logout SHALL first
close the SignalR client, logging a close failure as a warning without aborting, then clear the
credentials. It SHALL mark the app not configured only once the credential store is actually empty:
`Initialize` treats a non-empty store as a live session and re-authenticates from it, so a logout
that left tokens on disk while reporting itself successful is silently undone by the next hub
restart. When the clear fails but the store is empty regardless, the logout SHALL stand. When
credentials remain readable, the app SHALL set app health to error, auth state to
not-authenticated, config state to not-configured and the connection state to disconnected — the
reporting tasks are gated on the connection state, so leaving it connected keeps them polling for a
session the app has declared dead — and return the error.

#### Scenario: successful logout
- **WHEN** `cmd.auth.logout` is handled and credential clearing succeeds
- **THEN** the SignalR client is closed and the app is marked not configured

#### Scenario: credential clearing fails
- **WHEN** clearing the credentials returns an error and credentials are still readable
- **THEN** app health is error, auth state is not-authenticated, config state is not-configured
- **AND** the error is returned

#### Scenario: clearing reports an error but leaves no credentials
- **WHEN** clearing the credentials returns an error but the store is empty afterwards
- **THEN** the app is marked not configured, because a restart would find nothing to resume from

### Requirement: Credential Persistence
Credentials SHALL be held in a dedicated secrets store separate from the public configuration, so
that resetting the configuration cannot leave the Easee tokens on the hub. The stored model SHALL
carry the access token, the refresh token, both derived expiry times, and the username and
password of the last login. A token refresh SHALL keep the stored username and password.

#### Scenario: uninstall clears both stores
- **WHEN** the app is uninstalled
- **THEN** the configuration reset and the credential clear both run, each reporting its own error

#### Scenario: empty credentials mean unconfigured
- **WHEN** the adapter initializes and the credential store is empty
- **THEN** the app is marked not configured and initialization returns without contacting Easee

#### Scenario: refresh keeps the password
- **WHEN** a token refresh stores rotated tokens
- **THEN** the stored username and password are unchanged

### Requirement: Periodic Token Refresh
A background task SHALL refresh the token on `token_refresh_interval` (default 30m), jittered by up
to 5000ms when the interval exceeds one second so that hubs do not refresh in lockstep. The task
SHALL be skipped while the auth state is not-authenticated.

#### Scenario: refresh runs while authenticated
- **WHEN** the refresh task fires and the auth state is not `NOT_AUTHENTICATED`
- **THEN** the adapter pings Easee to exercise and refresh the token

#### Scenario: refresh skipped while logged out
- **WHEN** the refresh task fires and the auth state is `NOT_AUTHENTICATED`
- **THEN** nothing is called

### Requirement: Connection State From Ping
`RefreshToken` SHALL ping Easee and set the lifecycle connection state from the outcome. A failure
SHALL set the state to disconnected; `ErrNotLoggedIn` and `ErrRefreshBackoff` SHALL be logged at
debug level and any other failure at warning level. A success following a disconnected state SHALL
log the reconnection and set the state to connected.

#### Scenario: ping succeeds after an outage
- **WHEN** the ping succeeds and the previous state was disconnected
- **THEN** a reconnection is logged and the connection state becomes connected

#### Scenario: ping fails while backing off
- **WHEN** the ping fails with `ErrRefreshBackoff`
- **THEN** the reason is logged at debug level and the connection state becomes disconnected

### Requirement: Re-login With Stored Password
Easee ends a session when its refresh token expires. While
a password is stored, the token exchange SHALL log in again with the stored username and password
instead of refreshing when the refresh token expires within 2 hours or has expired, and SHALL do
the same when Easee rejects a refresh as unauthorized. 2 hours is two lifetimes of the 60-minute access token, so at
least one exchange falls inside it before the session ends. The new session SHALL be written through the
same guarded write as a refresh, so a logout or login landing during the re-login wins. A login
Easee rejects with 400, 401 or 403 SHALL forget the stored password, so the app ends the session
as it did before and never repeats a rejected login. Any other failure SHALL keep the password.
After either failure, while the refresh token is still valid the exchange
SHALL refresh instead; once it has expired, a rejected login is reported as unauthorized and any
other failure is left to the backoff. An exchange SHALL log in at most once.

#### Scenario: session ends
- **WHEN** a token is needed after the access and refresh tokens expired and a password is stored
- **THEN** the adapter logs in with the stored username and password and stores the new tokens
- **AND** no auth loss is reported

#### Scenario: session about to end
- **WHEN** the access token is due for refresh and the refresh token expires within 2 hours
- **THEN** the adapter logs in with the stored password instead of refreshing

#### Scenario: session with hours left
- **WHEN** the access token is due for refresh, a password is stored and the refresh token expires in 20 hours
- **THEN** the adapter refreshes and does not log in with the stored password

#### Scenario: login fails before the session ends
- **WHEN** that login fails while the refresh token is still valid
- **THEN** the adapter refreshes instead

#### Scenario: refresh rejected
- **WHEN** Easee rejects a refresh as unauthorized and a password is stored
- **THEN** the adapter logs in with the stored password

#### Scenario: password rejected
- **WHEN** the re-login is rejected with 400, 401 or 403
- **THEN** the stored password is forgotten and no later token request logs in with it
- **AND** once the session has ended the exchange is reported as unauthorized

#### Scenario: transient failure
- **WHEN** the re-login fails with a transport error or a 5xx
- **THEN** the password is kept and a later token request logs in again

#### Scenario: logout during the re-login
- **WHEN** a logout or another login lands while the re-login is in flight
- **THEN** the re-login's tokens are not stored

### Requirement: Stored Password Encrypted
The credential store SHALL write the username and password to the secrets file encrypted with
AES-256-GCM under a key built into the adapter, and SHALL read back a plain-text value written by an
earlier version. A value that does not decrypt SHALL read as empty without failing the load. A load that leaves the
username empty SHALL drop the password too, so a username that did not decrypt never sends a re-login with an empty
one.

#### Scenario: Secrets file holds no plain password
- **WHEN** credentials with a username and password are saved
- **THEN** the secrets file contains neither in plain text and loading it returns both unchanged

#### Scenario: Plain-text password from an earlier version
- **WHEN** the secrets file holds a username and password in plain text
- **THEN** loading it returns both unchanged

#### Scenario: Password that does not decrypt
- **WHEN** the stored password cannot be decrypted
- **THEN** loading keeps the tokens and reads the password as empty

#### Scenario: Username that does not decrypt
- **WHEN** the stored username cannot be decrypted and the password can
- **THEN** loading keeps the tokens and reads both the username and the password as empty

#### Scenario: Plain-text secrets sealed at startup
- **WHEN** the adapter starts with a secrets file, or its backup, holding a plain-text username or password
- **THEN** it rewrites the file encrypted and removes the backup that holds the plain text

### Requirement: Access Token Lifetime Logging
Every token response Easee accepts, from the password login, the re-login with the stored password
and the refresh exchange, SHALL be logged at info level as
`[auth] Access token expiresIn=<n>s expiresAt=<time> refreshExpiresAt=<refresh time>`. `<n>` is the `expiresIn`
the response carried. `<time>` is the access token expiry derived as in Credential Expiry Derivation - the JWT
`exp` claim, falling back to now plus `expiresIn`. `<refresh time>` is the `exp` claim of the refresh token the
response carried. Both are in RFC 3339 local time, the zone of the log timestamps. The line carries times only,
never a token. It exists so field logs show the lifetimes Easee actually issues; no refresh
timing depends on it. It is info, not debug, because hubs ship with `log_level: info`: beta logs
then carry it without a level change, at about one line per token lifetime.

#### Scenario: login logs the lifetime
- **WHEN** a login returns `expiresIn` 3600, an access token whose `exp` claim is T and a refresh token whose
  `exp` claim is R
- **THEN** an info line reads
  `[auth] Access token expiresIn=3600s expiresAt=<T in RFC 3339 local time> refreshExpiresAt=<R in RFC 3339 local time>`

#### Scenario: refresh logs the lifetime
- **WHEN** a token refresh returns `expiresIn` 3600, an access token whose `exp` claim is T and a refresh token
  whose `exp` claim is R
- **THEN** an info line reads
  `[auth] Access token expiresIn=3600s expiresAt=<T in RFC 3339 local time> refreshExpiresAt=<R in RFC 3339 local time>`

### Requirement: Login Request
`Authenticator.Login` SHALL refuse a username or password that is empty or only whitespace with
`ErrEmptyCredentials`, without calling Easee, because Easee counts failed logins per account and locks the account
for about an hour, which then also rejects the user's valid logins. The login request SHALL send the username and
password with surrounding whitespace removed, as `userName` and `password`, with content type `application/*+json`.
An answer of 400, 401 or 403 SHALL be reported as `ErrInvalidCredentials`; any other status except 200 SHALL be
returned as an error naming the status code.

#### Scenario: blank password
- **WHEN** `Login` is called with the password `"   "`
- **THEN** it returns `ErrEmptyCredentials` and no request is sent

#### Scenario: Easee refuses the password
- **WHEN** the login is answered with 401
- **THEN** the error is `ErrInvalidCredentials` and names status code 401

#### Scenario: Easee fails
- **WHEN** the login is answered with 500
- **THEN** the error names status code 500 and is not `ErrInvalidCredentials`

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

### Requirement: Re-login Reason Logging
Every re-login with the stored password SHALL be logged at info level before the login is sent, as
`[auth] Log in again with the stored password: <reason>`. A re-login because the session ends SHALL give the
reason `session ends at <time>`, where `<time>` is the stored refresh token expiry it acted on, in RFC 3339 local
time. A re-login because Easee rejected a refresh SHALL give the reason `refresh rejected`. The line carries times
only, never a token or the password.

#### Scenario: session about to end
- **WHEN** the exchange logs in again because the refresh token expires at E
- **THEN** an info line reads `[auth] Log in again with the stored password: session ends at <E in RFC 3339 local time>`

#### Scenario: refresh rejected
- **WHEN** the exchange logs in again because Easee rejected the refresh as unauthorized
- **THEN** an info line reads `[auth] Log in again with the stored password: refresh rejected`

