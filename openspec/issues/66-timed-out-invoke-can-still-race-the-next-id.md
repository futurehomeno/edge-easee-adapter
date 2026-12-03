# A hub call that times out before the connection is up can still race the next ID

Raised 2026-12-03 while closing issue 16 (`serialize-hub-invocations`).

`client.invoke` now holds `invokeMu` until the result or `signalr_invoke_timeout`. philippseith/signalr v0.11.0
`client.Invoke` (`client.go:426-452`) runs in a goroutine that first waits for `ClientConnected` with no deadline and
only then calls `GetNewID`. A call made on a connection still being set up that times out releases `invokeMu` while
that goroutine keeps waiting; the next call starts its own, and when the connection comes up both take an ID at once,
the race of issue 16.

The manager subscribes on `ClientStateConnected`, so this needs a retry chain or a re-sync firing during a setup that
lasts longer than the invoke timeout (10 s). Not seen in logs.

Would close it: a log line showing it, then either refusing a hub call while the connection is not `ClientConnected`
(the Hub Endpoint requirement now says such a call waits), or a recorded decision that the window is too narrow to
matter. Keeping the call's turn until the library's result channel is closed is not an option: that channel closes
only on an answer or when the connection stops (`Invokeresult.go:15-45`), so one lost answer would hold every hub call
back for as long as the connection lives.
