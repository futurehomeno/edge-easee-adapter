## MODIFIED Requirements

### Requirement: Backoff Settings
Both the authenticator and the SignalR client SHALL be driven by a stateful backoff configured from
initial, repeated and final durations plus an initial and repeated failure count. The authenticator
defaults to 1m / 5m / 10m with failure counts 4 / 8, and SignalR to 60s / 5m / 30m. A failure count of
zero SHALL be read as 4 (initial) or 8 (repeated) for the authenticator and as 1 for SignalR.

#### Scenario: zero failure counts
- **WHEN** the initial or repeated failure count is zero
- **THEN** the authenticator uses 4 or 8 in its place and SignalR 1; with both authenticator counts zero it backs
  off 1m for failures 1-4, 5m for failures 5-12, then 10m

#### Scenario: defaults applied
- **WHEN** no backoff durations are configured
- **THEN** the authenticator uses 1m / 5m / 10m and SignalR uses 60s / 5m / 30m

### Requirement: Unreadable Secrets File Starts Logged Out
When the secrets file or its backup `data/secrets.json.bak` is on disk but neither can be loaded at start, the
adapter SHALL start logged out: it SHALL empty the in-memory credentials, because a file that fails to decode
partway leaves the fields already read behind, SHALL keep the file on disk, and SHALL log an error that carries the
load error. Since cliffhanger v1.5.2 that error holds none of the file body; with v1.5.6 it holds the file path and
either the read error or the file size and whether it is not valid JSON or a value does not fit the model. The start
SHALL continue, so a corrupt file does not cause a restart loop and a new login rewrites it. With neither file on
disk, as on a fresh install, the load succeeds empty and the adapter starts logged out without an error.

When `data/secrets.json` cannot be loaded but its backup can, the storage decodes the backup over the fields the
primary already filled, without clearing them, and the adapter starts with that mix: the backup's credentials plus any
field only the primary set, except a password left without a username, which every load drops (cloud-authentication,
Stored Password Encrypted).

One start differs: when the configuration is still at version 5 and carries credentials, the migration to version 6
finds the emptied store and saves those credentials as a new secrets file, the unreadable one becoming its backup,
so the adapter starts logged in.

#### Scenario: corrupt secrets file
- **WHEN** `data/secrets.json` holds an access token followed by bytes that do not decode and the configuration carries
  no credentials
- **THEN** the app starts not configured, the file is still on disk, the logged error names the file and why it did
  not load, and no log line contains the token

#### Scenario: corrupt secrets file next to a version 5 configuration with credentials
- **WHEN** `data/secrets.json` does not decode and `data/config.json` is at version 5 with an access and a refresh
  token
- **THEN** the migration to version 6 writes those tokens to a new `data/secrets.json` and the app starts configured

## ADDED Requirements

### Requirement: Settings Applied At The Next Start
`polling_interval`, `http_timeout`, `easee_base_url`, `signalr_initial_backoff`, `signalr_repeated_backoff`,
`signalr_final_backoff`, `signalr_initial_failure_count` and `signalr_repeated_failure_count` set over FIMP SHALL be
stored and answered at once and SHALL take effect at the next adapter start: the reporting task, the HTTP client and
the SignalR connection's reconnect backoff read them once, when they are built. A charger added after the set takes
the new SignalR backoff values for its own subscribe retries. These routes are for support; the app UI sets none of
them.

#### Scenario: polling interval set over FIMP
- **WHEN** `cmd.config.set_polling_interval` with `1m` is received
- **THEN** `1m` is stored and reported, and the reporting task keeps its interval until the adapter starts again
