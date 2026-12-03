# GET /api/chargers is limited to 2 requests per minute

Found 2026-12-03 in Easee's OpenAPI spec while replacing the removed `/health` probe.

## What is known
Measured: the spec (`openspec/docs/easee-cloud-api.json`) describes `GET /api/chargers` as "Rate
limited at max 2 requests per minute". Easee answers 429 beyond it (3.1.4 hub log, archived change
`cache-manifest-chargers`), coded `rate_limited`. The manifest's device selector already shares one
fetch for 10 s (`cachedChargers`).

Assumed: the login, the configuration and the re-seed after a restart, which fetch fresh, can
still land close together. Not measured: how often these paths call it within one minute.

## What would close it
A count of the calls per path (test or field log), then either the cached list on these paths too
or a recorded decision that the bursts stay under the limit.
