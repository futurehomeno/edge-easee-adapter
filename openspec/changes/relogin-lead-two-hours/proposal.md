# Log in with the stored password only in the session's last 2 hours

## Why
Issue 65. The token exchange logs in with the stored password instead of refreshing when the refresh token ends
within `reloginLead`, 25 h. The 25 h was chosen to exceed a 24 h access token, but Easee's access token lives 60
minutes (issue 4), so exchanges are hourly.

Field evidence, rollo beta logs read 2026-12-03:
- About 10 of ~200 beta hubs, very likely every hub with a stored password, log
  `[auth] Log in again with the stored password: session ends` at every hourly refresh. Hub c6c8d441: 378 times in
  16 days, on 3.2.5 and on 3.3.1. Hub 73d186f3: 281 times, the first one hour after the user's login.
- Older versions logged `[auth] New AT expires_at=... (60.0min)`: a 60-minute access token.
- July to September hub 73d186f3 had 60-day sessions: its refresh token ended 2026-07-06T17:33:49Z, then
  2026-09-04T18:02:58Z, and refreshing never moved the end.
- No `Skip refreshed credentials` line on those hubs, so a refused store write is unlikely.

Most likely Easee's refresh tokens now end within 25 h of every exchange, so the lead fires on every exchange: an
hourly password login, which Easee's authentication page calls a security risk. `log-refresh-token-expiry` logs the
refresh token expiry so the next beta confirms the lifetime.

## What Changes
- `reloginLead` 25 h -> 2 h: two access-token lifetimes, so at least one hourly exchange falls inside the window
  before the session ends.
- A refresh token ending in more than 2 h is refreshed, not replaced by a password login.
- The re-login after a refresh Easee rejects as unauthorized stays as the safety net, for a session that ends
  before an exchange lands in the window (e.g. the hub was offline).

## Impact
- Affected specs: `cloud-authentication` (Re-login With Stored Password)
- Affected code: `src/internal/api/authenticator.go`
- If Easee's refresh tokens live less than about 3 h, every exchange still logs in; the new log fields show it.
