# The secrets load error is left out of the log for a reason that no longer holds

Raised 2026-12-01 from the review of PR 249 (`configuration`, Unreadable Secrets File Starts Logged Out).

When the secrets file cannot be loaded, `getCredentialsStore` (`src/cmd/factory.go`) logs
`[config] Load credentials failed, starting logged out (error omitted: it carries the file body)` and its comment says
cliffhanger's `loadFile` puts the whole file body in the error. That was true when the omission was added (commit
864af87, cliffhanger v1.3.5) and up to v1.5.1: the error read `... with contents '<body>'`. Since v1.5.2 `loadFile`
wraps the read or decode error with the file path only, and cliffhanger's
`TestNewSecrets_LoadErrorOmitsFileContents` keeps it so. The adapter uses v1.5.5, so the comment and the log line
state a reason that is false, and the log does not say why the file failed to load.

What the v1.5.5 error can hold from the file: the one character the decoder stopped at, or a badly formed `expiresAt` /
`refreshTokenExpiresAt` value, which the time parser quotes. A token cannot appear: a wrong type in a string field is
reported by its JSON type, not its value.

How to see it: write `{"accessToken": "s3cr3t"` to `data/secrets.json` and start the adapter; the log line names the
file body, while `storage.NewSecrets(...).Load()` on the same file returns
`storage: cannot unmarshal a configuration file from path .../secrets.json: unexpected end of JSON input`.

The released behaviour (error omitted) is kept until this is decided. Suggested: log the error, because it tells a
corrupt file from an unreadable one and holds no token, and remove the reason from the comment and the log line. The
other way is to keep the omission and only correct the comment and the log line.

What would close it: one of the two applied in `src/cmd/factory.go` with a test of the log line, and the requirement's
sentence about the omission rewritten to match.

## Outcome (2026-12-03)
Decided by the user: log the error. Closed by change `config-and-packaging-cleanup`: the line is
`[config] Load credentials failed, starting logged out: <error>` and the outdated reason is gone from the comment.
With cliffhanger v1.5.6 the error is narrower than described above: for the secrets file it names the path, the size
and "not valid JSON" or "a value does not fit the model", nothing from the file. The load and log moved into
`loadCredentialsStore` so `TestLoadCredentialsStore_unreadableFileLogsTheErrorAndStartsLoggedOut` can test the line.
