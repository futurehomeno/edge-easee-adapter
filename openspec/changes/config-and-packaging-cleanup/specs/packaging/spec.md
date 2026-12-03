## MODIFIED Requirements

### Requirement: Service Unit
The systemd unit SHALL run `/usr/bin/easee -c /var/lib/futurehome/easee` as user `easee` and group `futurehome`,
with `/var/lib/futurehome/easee` as the working directory, SHALL restart it 10 seconds after any exit
(`Restart=always`, `RestartSec=10`), SHALL send its standard output and error to the journal, because the file log
opens only after the configuration has loaded, and SHALL be wanted by `multi-user.target`. The unit SHALL never give
up restarting: it sets no `StartLimitIntervalSec` or `StartLimitBurst` of its own, and systemd's default limit of 5
starts in 10 seconds cannot be reached with a start at most every 10 seconds.

#### Scenario: the adapter exits
- **WHEN** the adapter process exits, for example after a fatal configuration error or an MQTT error it cannot
  recover from
- **THEN** systemd starts it again 10 seconds later

#### Scenario: the adapter exits on every start
- **WHEN** the adapter exits at once on every start, for example on a configuration neither it nor its backup can load
- **THEN** systemd keeps starting it every 10 seconds and the unit never reaches `start-limit-hit`

#### Scenario: error before the log file opens
- **WHEN** the adapter prints an error before its configuration is loaded
- **THEN** the error is in the journal of `easee.service`

### Requirement: Packaged Default Configuration
The packaged `defaults/config.json` SHALL carry no `config_version`, so a first start, and the first start after an
uninstall reset, runs every configuration migration. It SHALL ship the MQTT broker `tcp://localhost:1883` with the
client ID prefix `easee` and no username or password, `work_dir` `/var/lib/futurehome/easee`, `log_file`
`/var/log/futurehome/easee/easee.log`, `log_level` `info`, `log_format` `budzik`, the Easee API at
`https://api.easee.com`, the SignalR service at `https://streams.easee.com`, `slowChargingCurrentInAmperes` 10, empty
tokens and no telemetry block. It SHALL ship `auth_backoff` as 1m / 5m / 10m with failure counts 4 / 8 and no legacy
`authenticatorBackoff`, so the migration to version 3 has nothing to convert and keeps the shipped values.

#### Scenario: first start
- **WHEN** the adapter starts with no `data/config.json`
- **THEN** it loads the packaged defaults, reaches the latest config version and talks to `https://api.easee.com`

#### Scenario: uninstall reset
- **WHEN** the configuration is reset on uninstall and the adapter starts again
- **THEN** the packaged values are back, `auth_backoff` among them, and every migration runs again
