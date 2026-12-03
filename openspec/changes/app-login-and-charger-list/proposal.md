# A failed login keeps the running session; one charger list a minute

## Why
- Issue 52: `Login` marks the app not configured whenever the authenticator fails, a refused or blank
  password included. The authenticator stores nothing on a failure, so the previous session stays on disk and
  SignalR keeps running, but the app reports not configured, not authenticated and disconnected, and the
  reporting and token-refresh tasks stop until a restart brings the session back. Decided 2026-12-03 (the
  operator): a failed re-login on a running app keeps the current session and state. `cmd.auth.logout` is the
  route that ends a session.
- Issue 62: Easee's OpenAPI spec limits `GET /api/chargers` to 2 requests a minute. Only the manifest selector
  reused a list, for 10 s; `Configure`, the login seeding and the re-seed at initialization each fetched their
  own. Setup sends the login, the manifest polls and `Configure` within a minute, so the third read can be refused.

## What Changes
- A failed authenticator login marks the app not configured only when the credential store holds no session;
  with a stored session the error is returned and the state is left as it was.
- Every charger list read goes through one cache that keeps a successful list for 1 minute. A login drops it
  once the authenticator has accepted it, before it seeds, so it never seeds from a list read with another session;
  a refused login keeps it, as it keeps the session; a logout drops it as before, and an uninstall drops it too, since
  `Configure` now reads it. A re-seed refused because selected chargers are missing drops it too, so each
  attempt of the missing-charger budget judges a fresh list rather than one cached response spending it all.

## Impact
- Affected specs: `cloud-authentication`, `charger-discovery`. `Application Login Lifecycle` is copied from the
  open change `replace-health-probe`, which this one follows.
- Affected code: `src/internal/app/app.go`.
- Closes issues 52 and 62.
