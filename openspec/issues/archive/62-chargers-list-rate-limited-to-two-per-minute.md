# GET /api/chargers is limited to 2 requests per minute

Found 2026-12-03 in Easee's OpenAPI spec while replacing the removed `/health` probe.

## What is known
Measured: the spec (`openspec/docs/easee-cloud-api.json`) describes `GET /api/chargers` as "Rate
limited at max 2 requests per minute".

Assumed: the adapter can call it more often in bursts, when the manifest is requested, when the
app is configured and when the chargers are seeded after a login or a restart, close together. Not
measured: how often these paths call it within one minute, and what Easee answers the third call
(429 is the guess, coded `rate_limited`).

## What would close it
A count of the calls per path (test or field log), then either a cache of the list for a minute or
a recorded decision that the bursts stay under the limit.

Closed by `app-login-and-charger-list` (2026-12-03), without a field count: every charger list read (manifest,
`Configure`, login seeding, boot re-seed) shares one cache that keeps a successful list for 1 minute. A login drops it
before it seeds, a logout drops it, and a re-seed refused over missing selected chargers drops it so the retry budget
judges fresh lists. Setup (login, manifest polls, `Configure`) now reads Easee once a minute.
