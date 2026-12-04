# 69: the offered-pause test saw the session report twice in `make test`

`make test` on `fix/postinst-r3` (base `release_3.4` at 06c9eff, postinst-only change), 2026-12-03:
`TestEaseeAdapter/Offered_current_under_the_minimum_pauses_once_and_reports_the_session_once/#00` failed with
`Expectation #0, occurrence: exactly once, called times: 2`: two `evt.current_session.report` with
`offered_current` "0", 45 ms apart. The next `make test` on the same tree passed.

Reproduce: run `make test` repeatedly; not reproduced on demand.

Closes when the duplicate report is explained (adapter or test timing), or does not come back by the next release.
See also issue 41 and the open change `fewer-charging-writes` (PR #254), which touches the offered-pause path.

Seen again 2026-12-04 in `make test` on `fix/dynamic-current-command-endpoint` (PR #263, base `release_3.4` at
3254ff7, so with PR #254 merged): the same two reports, 42 ms apart, in one of three runs. The test mocks the API
client, so the PR's REST change does not reach it.
