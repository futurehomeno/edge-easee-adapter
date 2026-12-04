## 1. Auth backoff counts (issue 49)
- [x] 1.1 Test: the packaged `auth_backoff` binds 1m / 5m / 10m with counts 4 / 8 and no legacy object; the packaged
      and an unset config both back off 1m for failures 1-4, 5m for 5-12, then 10m; unset SignalR counts read as 1
- [x] 1.2 `backoffSettings.stateful` takes the fallback counts: 4 / 8 for the authenticator, 1 / 1 for SignalR
- [x] 1.3 The packaged config ships `auth_backoff` and drops `authenticatorBackoff`
- [x] 1.4 `TestUninstall_resetAndReMigrate`: the reset restores `auth_backoff` instead of blanking it

## 2. Unit start limit (issue 50)
- [x] 2.1 No test reads the unit file; replace `StartLimitIntervalSec=10` and `StartLimitBurst=5` with
  `StartLimitIntervalSec=0`

## 3. Secrets load error (issue 57)
- [x] 3.1 Test: an unreadable secrets file logs the load error and not the token, and starts logged out
- [x] 3.2 The log line carries the error; the outdated comment goes

## 4. Specs only (issues 51, 8)
- [x] 4.1 `configuration`: settings applied at the next start
- [x] 4.2 `phase-mode`: what a set whose target is already in effect records, and that a record is stamped past
      a cached request newer than both observations

## 5. Close
- [x] 5.1 Archive issues 49, 50, 51, 57 (secrets load error) and 8
- [ ] 5.2 Archive the change once merged
