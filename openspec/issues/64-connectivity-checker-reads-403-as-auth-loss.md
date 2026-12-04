# cliffhanger ConnectivityChecker reads 403 as auth loss

Found 2026-12-03 while replacing the removed `/health` probe (change `replace-health-probe`).

## What is known
Measured (code, cliffhanger v1.5.6):
- `httpclient.ErrorFromResponse` maps both 401 and 403 to `httpclient.ErrUnauthorized`, and the
  adapter's `handleFailedResponse` wraps it into every failed Easee answer, the ping included.
- `app.ConnectivityChecker` sets the auth state to lost on a probe error wrapping `ErrUnauthorized`,
  unless `CheckerConfig.AuthLossState` says otherwise.
- The adapter does not use `ConnectivityChecker` today: `RefreshToken` (`src/internal/app/app.go`)
  only sets the connection state to disconnected on a failed ping.

Measured (field, 2026-12-01 to 12-03): the removed `/health` answered a bare API gateway 403 with a
valid token. Had the adapter used `ConnectivityChecker` with that probe, every hub would have
reported the session lost and asked the user to log in again.

Assumed: a gateway 403 on a removed or blocked endpoint is not an auth loss; a refused token is
answered 401.

## What would close it
If the adapter moves to `ConnectivityChecker`: an `AuthLossState`, or a probe error mapping, that
keeps a 403 from logging the user out. Otherwise a recorded decision to stay on `RefreshToken`.
