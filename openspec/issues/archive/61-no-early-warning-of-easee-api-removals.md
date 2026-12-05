# No early warning of Easee API removals

Found 2026-12-03 after Easee switched off `GET /health` without notice (change `replace-health-probe`).

## What is known
Measured:
- https://developer.easee.com/docs/api-deprecation (`openspec/docs/easee-api-deprecation.md`)
  describes the response headers `Deprecation` (RFC 9745), `Sunset` (RFC 8594) and
  `Link rel="successor-version"`. Their rollout is partial, and the API reference is named the
  source of truth.
- On 2026-12-03 none of `GET /api/accounts/profile`, `/api/chargers`, `/api/chargers/{id}/config`,
  `/site` and `/details` returned any of these headers.
- The OpenAPI spec (`openspec/docs/easee-cloud-api.json`) no longer contains `/health` and flags
  `dynamicChargerCurrent` deprecated (issue 59): it would have shown both before the field did.

Assumed: Easee will use the headers or the spec before removing the next endpoint the adapter uses;
`/health` came with neither as far as we know.

## Options
- Log the `Deprecation`, `Sunset` and `Link` headers once per endpoint when an Easee answer carries
  them, so beta and field logs show them.
- A weekly CI job comparing Easee's OpenAPI spec with the endpoints and fields the adapter uses
  (removed paths, `deprecated` operations or properties).

## What would close it
A change adding one or both, or a recorded decision not to.

## Outcome (2026-12-03)
Closed by `warn-easee-deprecation`: every Easee REST answer, whatever its status, is checked for
`Deprecation` and `Sunset`; the first one per method and path (charger IDs as `{id}`) logs
`[api] Easee flags <METHOD> <path> deprecated: Deprecation=… Sunset=… Link=…` at warning level, once
per process. The weekly CI comparison of Easee's OpenAPI spec was not added; it stays an option if
Easee keeps removing endpoints without the headers, as it did with `/health`.
