# Tasks

## 1. Log the expiries
- [x] 1.1 Failing test: a login and a refresh log `refreshExpiresAt=<refresh token JWT exp>` on the token line
- [x] 1.2 Failing test: a re-login before the session ends logs `session ends at <refresh token expiry>`, a re-login
  after a rejected refresh logs `refresh rejected`
- [x] 1.3 Log both in `api/http.go` and `api/authenticator.go`, run the tests green
- [x] 1.4 Correct the `reloginLead` comment: Easee's access token lives 60 minutes (issue 4)

## 2. Gate
- [x] 2.1 `go vet ./...`, `go build ./...`, `golangci-lint run`
- [x] 2.2 `make test`
- [x] 2.3 `openspec validate log-refresh-token-expiry --strict`
