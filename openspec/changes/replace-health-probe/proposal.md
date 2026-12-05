# Probe Easee with the account profile instead of the removed `/health`

## Why
Easee switched off `GET /health` about 2026-12-01: the API gateway answers it 403, with or without a
valid token, and Easee's OpenAPI spec no longer lists it. Easee announced nothing and names no
replacement. The adapter pings it as its only "cloud reachable" probe, so on every hub:
- the app connection state stays disconnected and the app settings show "not connected to Easee";
- the 20-minute chargepoint, meter and alarm report task never runs;
- `evt.ping.report` is always `failed`, with a warning and an error logged every 30 minutes.

Commands, live SignalR updates, thing connectivity and the auth state are not affected.

## What Changes
- The ping becomes `GET /api/accounts/profile` with the bearer token: documented, not deprecated,
  no rate limit stated, answered 200 with a JSON object on a test hub. Like every other read it
  succeeds only on 200 with a body that decodes.
- The unused sessions URI constant is removed.

## Impact
- Affected specs: `charging-control`, `cloud-authentication`, `reporting`; the open change
  `fix-swallowed-errors` is aligned so its archive does not bring `/health` back.
- Affected code: `src/internal/api/http.go`.
- Findings outside this scope are issues 59-64 and an update of issue 56.
