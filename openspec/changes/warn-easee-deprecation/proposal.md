# Warn when Easee flags an endpoint deprecated

## Why
Easee switched off `GET /health` about 2026-12-01 without notice (change `replace-health-probe`).
Its deprecation page (`openspec/docs/easee-api-deprecation.md`) says a deprecated endpoint may answer
with `Deprecation` (RFC 9745) and `Sunset` (RFC 8594), each optional, plus a `Link` to a successor,
and asks integrations to watch for them. The adapter ignores them, so a planned removal shows in no
log until the endpoint fails (issue 61).

## What Changes
- Every Easee REST answer, whatever its status, is checked for `Deprecation` and `Sunset`. When
  either is present, one warning per method and endpoint is logged for the life of the process,
  naming the method, the path with its IDs replaced by `{id}`, and the `Deprecation`, `Sunset` and
  `Link` values.
- The weekly comparison of Easee's OpenAPI spec, the other option of issue 61, is not part of it.

## Impact
- Affected specs: `charging-control` (the Easee REST client).
- Affected code: `src/internal/api/http.go`.
- Closes issue 61.
