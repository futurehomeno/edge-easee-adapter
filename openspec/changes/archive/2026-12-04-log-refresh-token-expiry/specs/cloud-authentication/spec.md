## MODIFIED Requirements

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

## ADDED Requirements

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
