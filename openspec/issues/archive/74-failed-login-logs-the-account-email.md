# 74 — A failed login writes the account e-mail into the hub log

`src/internal/app/app.go:337` wraps the login error as
`failed to login as '%s'` with `credentials.Username`, which is the user's e-mail address.
The line is logged as `E [app] Login err: …`, so the address ends up in the hub log and in
any log upload. Seen in the 3.4.4 beta logs on 2026-12-05; the code is the same on
`release_3.5`.

Resolved: the username is dropped from the error (change `login-error-without-email`).
