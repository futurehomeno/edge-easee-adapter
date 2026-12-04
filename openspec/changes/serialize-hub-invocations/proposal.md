# Hub invocations go out one at a time

## Why
- Sites with two chargers lose the fresh SignalR connection about 1 s after it comes up: the library logs
  `unknown invocationID 2` and closes it, and every report queued by the replay fails with
  `charger is not subscribed` until the client reconnects about 6 s later (issue 16).
- philippseith/signalr v0.11.0 (the latest release) builds the invocation ID with `atomic.AddUint64` followed by a
  separate `atomic.LoadUint64` (`loop.go:192-194`), so two concurrent `Invoke` calls can both send ID 2. The
  manager subscribes each charger in its own goroutine, so after a reconnect the chargers'
  `SubscribeWithCurrentState` calls overlap; retry chains and unsubscribes add more.

## What Changes
- The SignalR client holds a mutex of its own for the whole of a hub call, from reading the connection to its result
  or timeout, so a second call is sent only after the first has finished.
- The invoke timeout starts once a call holds that mutex, so a call waiting its turn keeps its full
  `signalr_invoke_timeout` on the wire.
- The mutex is not `c.mu`: `Close` and the connection goroutine take that one and would wait up to the invoke timeout.

## Impact
- Affected specs: `observation-streaming` (new requirement Hub Invocations One At A Time).
- Affected code: `src/internal/signalr/client.go` (`invoke`).
- After a reconnect, N chargers subscribe one after another instead of together. A call without an answer holds the
  next ones back for up to `signalr_invoke_timeout` (10 s) each.
- An invocation that times out while the connection is still being set up keeps waiting inside the library and takes
  its ID when the connection comes up, so it can still race the next call (issue 66).
