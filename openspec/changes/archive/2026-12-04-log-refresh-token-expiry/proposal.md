# Log the refresh token expiry and the session end a re-login acts on

## Why
Issue 65: about 10 of ~200 beta hubs, very likely every hub with a stored password, log
`[auth] Log in again with the stored password: session ends` at every hourly refresh. The line does not say which
session end it acted on, and no line shows the expiry of the refresh token Easee issues, so the logs cannot tell
whether Easee shortened its refresh tokens or the adapter read a stale expiry.

Issue 4: the `reloginLead` comment still calls the access token a 24h token. Field logs measure 60 minutes: older
versions logged `[auth] New AT expires_at=... (60.0min)` on every refresh (e.g. beta logs of 2026-11-22), and the
re-login cadence of issue 65 is hourly.

## What Changes
- The token response line becomes
  `[auth] Access token expiresIn=<n>s expiresAt=<time> refreshExpiresAt=<time>`: the refresh token's JWT `exp` is
  added, as a time only, never the token.
- The re-login before the session ends logs
  `[auth] Log in again with the stored password: session ends at <time>`, the refresh token expiry it acted on.
  The re-login after a rejected refresh keeps `refresh rejected`.
- The `reloginLead` comment no longer claims a 24h access token. Its value is unchanged here (change
  `relogin-lead-two-hours`).

## Impact
- Affected specs: `cloud-authentication`
- Affected code: `src/internal/api/http.go`, `src/internal/api/authenticator.go`
- Log-only. No behaviour, API call or stored value changes.
