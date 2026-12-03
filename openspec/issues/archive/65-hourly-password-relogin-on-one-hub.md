# 65 One hub logged in with the stored password every hour

Found 2026-12-03 while triaging the open issues, from the field data recorded in issue 4.

## What is known
Measured (field, issue 4): hub 9c1edbb3d437c8f1 on 3.3.1, 2026-11-20 19:21 to 2026-11-21 08:26, logged
`[auth] Log in again with the stored password: session ends` 14 times, about an hour apart.

Measured (code): `tokenExchanger.ExchangeRefreshToken` (`src/internal/api/authenticator.go`) logs in with the password
instead of refreshing only when the refresh token's JWT `exp` is less than `reloginLead` (25 h) away. A password
login starts a new 60-day session, so after one re-login the next refresh should not log in again.

Not known: why the refresh token still ended within 25 h after each of those logins. Either Easee now issues
refresh tokens that live less than 25 h, and every hub with a stored password logs in with it on every refresh,
or the expiry the exchange reads is not the new session's.

Easee's authentication page (updated 2026-11-27, issue 63) says a refresh token exists so integrations need not
resend the password, and calls the password login a security risk.

## Field evidence 2026-12-03 (rollo beta logs)
- Not one hub: about 10 of ~200 beta hubs, very likely every hub with a stored password, log the line at every
  hourly refresh. Hub c6c8d441 (`2026-12-02/easee`): 378 times in 16 days, on 3.2.5 and on 3.3.1. Hub 73d186f3
  (`2026-11-29-more/easee`): 281 times; it was not logged in from the 3.2.5 upgrade on 2026-11-15 until the user's
  `cmd.auth.login` at 2026-11-17 20:55:59, and the first re-login came at 21:54:20, at the first refresh. So the
  refresh token of a fresh password login already ended within 25 h.
- The access token lives 60 minutes (issue 4), so exchanges are hourly and each one re-logs in.
- July to September the same hub 73d186f3 logged 60-day sessions: the refresh token ended 2026-07-06T17:33:49Z, then
  2026-09-04T18:02:58Z, and refreshing never moved the end.
- No `Skip refreshed credentials` line on either hub, so a refused store write is unlikely.
- Most likely Easee's refresh tokens now end within 25 h of every exchange, so `reloginLead` (25 h, chosen for a 24 h
  access token that never existed) fires on every exchange. The lifetime itself is not logged yet:
  `log-refresh-token-expiry` adds `refreshExpiresAt=` to the token line and the session end to the re-login line.

## What would close it
Read the `exp` of a fresh refresh token, or the `expiresIn` line from PR #223, in a field or test login. If refresh
tokens now live less than 25 h, change the re-login rule; otherwise find out why the stored expiry stayed old.

Closed by `relogin-lead-two-hours` (2026-12-03): `reloginLead` is 2 h, two lifetimes of the 60-minute access token,
so a session with hours left is refreshed and the password logs in only in the session's last 2 hours; a refresh
Easee rejects still falls back to the password login. The refresh token's lifetime is still inferred: if the
`refreshExpiresAt=` field from `log-refresh-token-expiry` shows refresh tokens living less than about 3 h, every
exchange still logs in and this needs reopening.
