# 58: `internal/easee` tests failed once in `make test`

`make test` on `fix/pr242-spec-wording` (1203e65 plus a spec-only edit), 2026-12-02: the `internal/easee` package failed
after 1.09 s; the last log line before `FAIL` was `[test-charger] Start at 16A not echoed back within 3s`. The failing
test's name was not kept (only the output's tail was read). Two more `make test` runs and
`go test -race -count 30 ./internal/easee/` passed with the same tree. Other sessions were running this adapter's
tests in other worktrees at the same time, as in issue 41.

Reproduce: not reproduced; run `make test` in two worktrees at once and keep the full log.

Closes when the cause is found, or when it has not come back in CI and locally by the next release.
