# Login error without the account e-mail

## Why

A failed `cmd.auth.login` returns `failed to login as '<username>'`, and the username is the account e-mail.
Cliffhanger logs the error as `[app] Login err: …`, so the address lands in the hub log and in every log upload
(issue 74, seen in the 3.4.4 beta logs on 2026-12-05). A hub has one Easee account, so the address adds nothing
for diagnosis.

## What Changes

- The error returned by a failed login no longer contains the username.

## Impact

- Spec: `cloud-authentication` (Application Login Lifecycle).
- Code: `src/internal/app/app.go`.
