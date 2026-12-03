# The SignalR hub /hubs/chargers is undocumented

Found 2026-12-03 while replacing the removed `/health` probe (change `replace-health-probe`).

## What is known
Measured:
- https://developer.easee.com/docs/signalr-stream.md names only
  `https://streams.easee.com/hubs/products`, with `SubscribeWithCurrentState` and `ProductUpdate`.
- The adapter connects to `/hubs/chargers` (`signalRURI`, `src/internal/signalr/client.go`) and also
  calls `Unsubscribe`, which is not documented for the products hub.
- Easee's changelog (https://developer.easee.com/changelog/signalr-uri-change.md) moved the hubs from
  `api.easee.cloud/hubs` to `streams.easee.com/hubs`; the adapter already uses `streams.easee.com`.

Assumed: `/hubs/chargers` can be switched off without notice the way `/health` was. It still works
on the hubs today.

## Open before any switch to /hubs/products
Verify on a real charger:
- that `Unsubscribe` exists on the products hub, or what replaces it;
- the types of `value` and `timestamp` in `ProductUpdate`, against what the observation handlers
  parse today;
- the wording of the authorization failure: the manager matches `HubException: Unauthorized`
  (`src/internal/signalr/manager.go:696`) to restart the connection with a new token.

## What would close it
A change moving the stream to `/hubs/products` after those checks, or a recorded decision to stay.
