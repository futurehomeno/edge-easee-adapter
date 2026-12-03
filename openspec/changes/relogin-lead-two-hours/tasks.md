# Tasks

## 1. Re-login lead
- [x] 1.1 Failing test: an exchange whose refresh token ends in 20 h refreshes and does not log in with the password
- [x] 1.2 The re-login tests of the session's last hours use a refresh token ending in 90 min
- [x] 1.3 `reloginLead` 25 h -> 2 h, run the tests green

## 2. Gate
- [x] 2.1 `go vet ./...`, `go build ./...`, `golangci-lint run`
- [x] 2.2 `make test`
- [x] 2.3 `openspec validate relogin-lead-two-hours --strict`
