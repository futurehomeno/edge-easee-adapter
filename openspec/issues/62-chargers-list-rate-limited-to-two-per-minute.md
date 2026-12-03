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
