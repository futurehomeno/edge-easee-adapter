# Config and packaging cleanup (issues 49, 50, 51, 57, 8)

## Why
- Issue 49: the packaged `defaults/config.json` still ships the legacy `authenticatorBackoff` object. The migration
  2→3 that turns it into `auth_backoff` is the only source of the authenticator's failure counts 4 and 8; without
  it a zero count reads as 1.
- Issue 50: `easee.service` sets `StartLimitIntervalSec=10` and `StartLimitBurst=5`, which can never trip with
  `RestartSec=10`: the unit already restarts without end, but reads as if it would give up.
- Issue 51: eight settings set over FIMP are stored and answered at once, while the running adapter reads them only
  at start. No spec says so.
- Issue 57 (secrets load error): the error is left out of the log because it once carried the file body. Since
  cliffhanger v1.5.2 it carries none, so the log hides why the file did not load for a reason that no longer holds.
- Issue 8: `Applying A Phase Mode` does not say what a set whose target is already in effect records.

## What Changes
- The authenticator reads a zero initial or repeated failure count as 4 or 8; SignalR still reads it as 1. A stored
  `auth_backoff` without counts (the 2.8.0 shape) now moves to 5m after the fourth failure and to 10m after the
  twelfth, not after the first and the second.
- The packaged config ships `auth_backoff` (1m / 5m / 10m, counts 4 / 8) and no `authenticatorBackoff`; the
  migration 2→3 finds no legacy object and keeps the shipped values. An uninstall reset restores them.
- The unit sets `StartLimitIntervalSec=0` in place of the two start-limit lines: it never gives up, as it already
  behaved, now also on a hub whose `system.conf` changes systemd's defaults.
- The configuration spec states which settings take effect at the next start.
- The unreadable-secrets log line carries the load error; the outdated comment goes.
- The phase-mode spec states what a set whose target is already in effect records.

## Impact
- Affected specs: `configuration`, `packaging`, `phase-mode`
- Affected code: `src/internal/config/config.go`, `src/cmd/factory.go`,
  `package/debian/usr/share/futurehome/easee/defaults/config.json`,
  `package/debian/usr/lib/systemd/system/easee.service`
- Existing test changed: `TestUninstall_resetAndReMigrate` (`src/cmd/reset_internal_test.go`): the reset now
  restores `auth_backoff` from the packaged defaults instead of blanking it.
