# Observation Streaming Specification

## Purpose
Maintain a single SignalR connection to the Easee cloud, keep every managed charger subscribed to it,
and dispatch the resulting observations into the per-charger cache and FIMP reports. This is the only
source of live charger telemetry; the HTTP API is used for commands and static configuration.
## Requirements
### Requirement: Single Shared Connection
One SignalR client SHALL serve every charger on the hub. The manager SHALL start the client when the
first charger registers and SHALL close it when the last charger unregisters. Starting an
already-running client SHALL be a no-op, and a start that races a close SHALL be dropped rather than
joining the wait group that close is already draining.

Idempotence SHALL live in the client itself rather than in a manager-side start guard.

#### Scenario: first charger registers
- **WHEN** a charger is registered and the client is not connected
- **THEN** the client is started, and a concurrent registration starting it again is a no-op

#### Scenario: start races a close
- **WHEN** the client is started while a close is still draining its connection goroutine
- **THEN** the start is dropped and no new connection goroutine is spawned

#### Scenario: last charger unregisters
- **WHEN** the final registered charger is unregistered
- **THEN** the charger is unsubscribed and the client is closed

#### Scenario: duplicate registration
- **WHEN** a charger ID that is already registered is registered again
- **THEN** a warning is logged and the existing registration is kept

### Requirement: Connection Retry With Backoff
The client SHALL reconnect on its own after a dropped or failed connection, spacing attempts with the
configured stateful backoff (`signalr` initial 60s, repeated 5m, final 30m by default). Two failure
modes add a fixed sleep before the backoff is consulted: when the access token cannot be obtained the
client SHALL sleep 1 minute, throttling the adapter's own reconnect loop; when the SignalR HTTP
connection cannot be established it SHALL sleep 30 seconds, throttling the underlying library's tight
retry loop. A successful connection SHALL reset the backoff. A superseded connection SHALL be
stopped before the next attempt, since each one holds a cancellable child of the client context that
is released only by stopping it.

#### Scenario: connection attempt fails
- **WHEN** establishing the SignalR connection fails
- **THEN** the client waits the next backoff interval and retries

#### Scenario: token provider fails
- **WHEN** the access token cannot be obtained
- **THEN** the client sleeps 1 minute before the backoff interval is added, and retries

#### Scenario: HTTP connection fails
- **WHEN** establishing the SignalR HTTP connection fails
- **THEN** the client sleeps 30 seconds before the backoff interval is added, and retries

#### Scenario: connection established
- **WHEN** the connection is established
- **THEN** the backoff is reset so the next outage starts from the initial interval

### Requirement: Per-Charger Subscription
Each registered charger SHALL be subscribed on the shared connection before its observations are
delivered. Registration SHALL enqueue a subscription request on a buffered channel, handled by the
single manager run loop, only when the client already reports connected; while a connect is still in
flight the charger SHALL be left to the reconnect sweep, which already holds it, rather than enqueued
into a subscribe guaranteed to fail because the client is not running yet. A failed subscribe SHALL
arm a backoff-spaced retry rather than failing the registration. At most one retry SHALL be armed per
charger at a time, and the arming SHALL be released on every exit path so a later failure can arm
again. The manager lock SHALL NOT be held across the subscribe invoke, which runs up to the
configured invoke timeout on the same goroutine that drains observations.

#### Scenario: registered while the client is still connecting
- **WHEN** a charger is registered before the client reports connected
- **THEN** nothing is enqueued and the charger is subscribed by the `ClientStateConnected` sweep

#### Scenario: registered against a live connection
- **WHEN** a charger is registered while the client already reports connected
- **THEN** the subscription is enqueued straight away, there being no future connect to sweep it in

#### Scenario: subscribe succeeds
- **WHEN** the manager handles a queued subscription and the invoke succeeds
- **THEN** the charger is marked subscribed and its backoff is reset

#### Scenario: subscribe fails
- **WHEN** the subscribe invoke fails
- **THEN** a retry is armed after the charger's next backoff interval and the registration stands

#### Scenario: a retry is already armed
- **WHEN** a charger whose retry is still armed fails to subscribe again
- **THEN** no second retry chain is armed

#### Scenario: subscribe invoke is slow
- **WHEN** a subscribe invoke is in flight
- **THEN** connectivity queries, registration and observation dispatch proceed rather than blocking
  until it returns

#### Scenario: charger unregistered during an invoke
- **WHEN** the charger is unregistered while its subscribe invoke is in flight
- **THEN** the result is discarded rather than resurrecting the registration, and a compensating
  unsubscribe is sent so a subscription the invoke established after the unregister's own
  unsubscribe is not left orphaned. It is sent whatever the invoke reported, since the invoke
  timeout is local and does not cancel the server-side operation

#### Scenario: repeated failures stay quiet
- **WHEN** a charger keeps failing to subscribe
- **THEN** only the first failure of a streak logs at warning level and the rest log at debug level

#### Scenario: already subscribed
- **WHEN** a queued subscription is handled for a charger already marked subscribed
- **THEN** nothing is invoked, so a retry armed before a reconnect cannot subscribe twice

### Requirement: Resubscription On Reconnect
On a `ClientStateConnected` transition the manager SHALL clear the subscribed flag for every charger
and re-enqueue all of them, making the reconnect sweep the authority rather than trusting a
disconnect notice that may have been missed. It SHALL also clear each charger's failure streak so the
first failure on the new connection warns again. The re-enqueue SHALL happen off the run loop, which
is itself the only drainer of the subscription channel.

#### Scenario: client reconnects
- **WHEN** the client reports connected
- **THEN** every registered charger is marked unsubscribed and re-enqueued for subscription

#### Scenario: client disconnects
- **WHEN** the client reports disconnected
- **THEN** every charger's backoff is reset and its subscribed flag cleared

#### Scenario: unknown client state
- **WHEN** a client state other than connected or disconnected arrives
- **THEN** it is logged as a warning and otherwise ignored

### Requirement: Connectivity Reporting
`Connected(chargerID)` SHALL report false with a reason of `charger is not registered in a manager`,
`charger is not subscribed for SignalR observations` or `charger is offline`, in that order of
precedence. A charger counts as offline when either its cloud-connected flag or its charger-state
flag is false.

#### Scenario: unregistered charger
- **WHEN** connectivity is queried for a charger the manager does not hold
- **THEN** false is returned with `charger is not registered in a manager`

#### Scenario: registered but not subscribed
- **WHEN** the charger is registered and its subscribed flag is clear
- **THEN** false is returned with `charger is not subscribed for SignalR observations`

#### Scenario: charger reported offline
- **WHEN** the charger is subscribed but its handler reports not online
- **THEN** false is returned with `charger is offline`

### Requirement: Observation Dispatch
Observations SHALL be delivered to a buffered channel and dispatched serially by the single manager
run loop. When that buffer is full the observation SHALL be dropped with a warning naming the charger
rather than blocking the SignalR receive callback, which the library invokes on a fresh goroutine per
observation and which nothing drains once the manager has stopped. An observation whose ID is not in
the supported set SHALL be dropped silently. An observation for an unregistered charger SHALL be
reported as `no handler`. A handler error SHALL be logged as a warning naming the charger and the
observation.

#### Scenario: dispatch buffer is full
- **WHEN** an observation arrives and the dispatch buffer has no free slot
- **THEN** it is dropped with a warning and the receive callback returns immediately

#### Scenario: unsupported observation
- **WHEN** an observation arrives whose ID is not in `SupportedObservationIDs`
- **THEN** it is dropped without a log line

#### Scenario: observation for an unknown charger
- **WHEN** a supported observation names a charger that is not registered
- **THEN** the manager reports `no handler` and the run loop logs a warning

#### Scenario: handler returns an error
- **WHEN** the observation handler fails
- **THEN** a warning naming the charger ID and observation name is logged and dispatch continues

### Requirement: Supported Observations
The adapter SHALL handle these observation IDs: detected power grid type, phase mode, max charger
current, dynamic charger current, charger operating state, output phase, total power, lifetime
energy, energy session, cable rating, error code, in-current T2/T3/T4/T5, cloud connected, cable
locked, lock cable permanently, charging session start and charging session stop.

#### Scenario: dispatch table coverage
- **WHEN** an observation with any of these IDs arrives for a registered charger
- **THEN** its dedicated handler runs

#### Scenario: in-current T2 passes the receiver
- **WHEN** Easee streams in-current T2 (observation 182)
- **THEN** the receiver buffers it for the handler instead of dropping it as unsupported

### Requirement: Timestamp-Guarded Cache Writes
Every cached value SHALL carry the timestamp of the observation that produced it, except
controller-requested values, which carry the time the command was issued. A write whose timestamp is
older than the value already held SHALL be rejected, and the handler SHALL return without publishing
a report. The session-finished clear of `requestedOfferedCurrent` follows the controller convention
rather than the observation one: it is written with the current time, not the timestamp of the state
observation that triggered it.

#### Scenario: session-finished clear carries the current time
- **WHEN** a session-finished state observation clears the cached requested offered current
- **THEN** the write carries the current time, so a state observation whose own timestamp is older
  than the last command still clears the value

#### Scenario: out-of-order observation
- **WHEN** an observation older than the cached value for the same key is handled
- **THEN** the cache write is rejected and no FIMP report is published

#### Scenario: newer observation
- **WHEN** the observation is newer than the cached value
- **THEN** the cache is updated and the associated report is published

### Requirement: Deduplicated Trace Logging
The handler SHALL trace-log an observation only when its value differs from the previously seen value
for the same observation ID, so a charger repeating an unchanged value does not flood the log.

#### Scenario: repeated identical value
- **WHEN** the same observation ID arrives twice with the same value
- **THEN** only the first is trace-logged

### Requirement: Online Flags From Observations
The cloud-connected observation SHALL drive the cloud online flag and the charger operating state
observation SHALL drive the state online flag, a charger being considered online only when both are
set. A charger operating state of offline SHALL clear the state flag.

#### Scenario: charger reports offline state
- **WHEN** the operating-state observation reports offline
- **THEN** the state online flag is cleared and connectivity reports the charger offline

### Requirement: Observation Value Typing
Observation values SHALL be parsed according to the data type the payload declares. Integer-typed
accessors SHALL reject a payload whose declared data type is not integer, and float accessors SHALL
reject one whose type is not double. The cable rating is the exception: Easee sends it as either
integer or double, so it SHALL be read through a lenient numeric accessor that accepts both and
rounds to the nearest whole ampere. A rejected parse SHALL surface as a handler error, except for
lifetime-energy observations: those are enqueued unparsed and parsed asynchronously in a background
goroutine, where a type error SHALL be logged as a warning and the observation skipped, since no
handler error can surface from off the dispatch loop.

#### Scenario: mismatched data type
- **WHEN** an observation declares a data type the handler's accessor does not accept
- **THEN** the handler returns an error and the manager logs a warning

#### Scenario: cable rating as either numeric type
- **WHEN** a cable-rating observation declares either integer or double
- **THEN** it is parsed and cached rather than rejected

#### Scenario: mismatched data type on lifetime energy
- **WHEN** a lifetime-energy observation declares a data type that is not double
- **THEN** the background goroutine logs a warning and skips it, and no handler error surfaces

### Requirement: Observation Buffer Holds A Reconnect Replay
The SignalR receiver SHALL drop an observation whose ID is not in `SupportedObservationIDs` before it
enters the dispatch buffer. The buffer SHALL hold 500 observations. Easee replays each charger's
full snapshot on every (re)connect, mostly unsupported IDs, while the run loop may be busy with
synced session writes. The edge-triggered session start/stop replay must not be dropped for lack of
a slot.

#### Scenario: unsupported observation
- **WHEN** an observation with an unsupported ID arrives
- **THEN** it takes no buffer slot and is dropped without a log line

#### Scenario: replay while the run loop is stalled
- **WHEN** a 20-charger account reconnects and every charger replays all its supported observations before the run loop drains any
- **THEN** none of them is dropped

### Requirement: On-Demand State Re-sync
The manager SHALL accept a state re-sync request for a registered charger and, when the client is connected and the charger is subscribed, invoke `SubscribeWithCurrentState(id, true)` again, bypassing the already-subscribed skip, so Easee replays the charger's current observations. The replay SHALL go through the normal observation dispatch. A request for a charger that is not subscribed, or while the client is not connected, SHALL invoke nothing, because the reconnect sweep or the pending subscription already brings a snapshot. The invoke SHALL follow the same rules as a subscribe: off the manager lock, bounded by the invoke timeout, and discarded if the charger is unregistered or the connection is replaced meanwhile. A failed re-sync SHALL be logged, SHALL NOT mark the charger unsubscribed, and SHALL be retried with the subscribe backoff.

#### Scenario: subscribed charger
- **WHEN** a re-sync is requested for a subscribed charger on a connected client
- **THEN** `SubscribeWithCurrentState` is invoked for it and its replayed observations are dispatched

#### Scenario: charger not subscribed
- **WHEN** a re-sync is requested for a charger that is not subscribed
- **THEN** nothing is invoked

#### Scenario: client disconnected
- **WHEN** a re-sync is requested while the client is not connected
- **THEN** nothing is invoked

#### Scenario: re-sync fails
- **WHEN** the re-sync invoke fails or times out
- **THEN** the failure is logged, the charger stays subscribed and the re-sync is retried

### Requirement: Every Report Leaves The Observation Drain
Every report published in response to an observation SHALL be handed to the handler's report queue,
alarm reports and inclusion reports included. The observation drain is the only drainer of the
observation channel, and every report takes a service lock a chargepoint command may hold for up to
`currentWaitDuration`; publishing inline parks the drain behind that command. A parked drain fills
the observation buffer, `ProductUpdate` then drops observations, and the session start/stop pair is
edge-triggered and never replayed - so a dropped one loses the session's DB and FIMP record.

#### Scenario: an alarm report while the drain is busy
- **WHEN** an error-code observation raises an alarm and the service lock is held
- **THEN** the report is queued and the observation drain continues

#### Scenario: an inclusion report while the drain is busy
- **WHEN** a detected-power-grid-type observation republishes the chargepoint props
- **THEN** the thing update and inclusion report are queued and the observation drain continues

### Requirement: Close Stops Every Publisher
Closing an observations handler SHALL stop every goroutine that can publish on its thing and SHALL
wait for each to finish, the lifetime-energy goroutine included. `Unregister` closes the handler, so
after `cmd.thing.delete` a goroutine left running would publish a meter report on a thing that has
been torn down. Close SHALL remain safe to call more than once and safe against an observation being
dispatched concurrently.

#### Scenario: close with the energy goroutine running
- **WHEN** a lifetime-energy observation has started the energy goroutine and the handler is closed
- **THEN** the goroutine stops without publishing, and Close returns only once it has finished

#### Scenario: close before any lifetime energy arrives
- **WHEN** the handler is closed and no lifetime-energy observation ever started the goroutine
- **THEN** Close returns normally

#### Scenario: close twice
- **WHEN** Close is called a second time
- **THEN** it returns without panicking

### Requirement: SignalR Waits For Login Without Warning
While no Easee session exists, the SignalR client SHALL treat a failed start as waiting for login:
it SHALL log that once at info per streak (debug afterwards), never as a warning, and SHALL start a
connection attempt as soon as `Start()` is called again (the login path), without waiting out its
backoff.

#### Scenario: chargers registered while logged out
- **WHEN** the client is started and the token provider reports "not logged in" on every attempt
- **THEN** no warning is logged and the waiting state is logged at info only once

#### Scenario: login while the client waits
- **WHEN** the user logs in and the login path calls `Start()` on the waiting client
- **THEN** the client asks for a token again immediately, not after its backoff

### Requirement: Unauthorized Re-subscribe Reconnects Once
When a subscribe on an established connection, a re-sync or a charger's first subscribe, is refused
with the `HubException: Unauthorized` hub error, the manager SHALL restart the SignalR client once,
so it reconnects with the current access token. The connection carries the token it was opened with,
and nothing renews it while it lives. The restart SHALL be the client's own: it closes the connection
and launches a new one, and a `Close()` arriving before the relaunch, such as a logout or a manager
stop, SHALL win and leave the client closed. On a client that is not running or already closing the
restart SHALL do nothing, and SHALL NOT cancel a start that close deferred. The manager SHALL restart
at most once per connection, and at most once per charger until that charger next subscribes
successfully; a reconnect SHALL NOT reset that per-charger limit, so an Unauthorized that persists
after the reconnect, such as a charger that left the account, cannot restart the client again and
again. The unsubscribe of a removed charger refused with that error SHALL restart the client too when
other chargers remain registered, within the same once-per-connection limit, so Easee stops streaming
the removed charger; only when that charger was subscribed and the refusal came from the connection
still current; the last charger's unsubscribe SHALL NOT restart, since the client is closed. The
manager SHALL NOT restart for any other error.

#### Scenario: re-sync refused as unauthorized
- **WHEN** a re-sync of a charger subscribed on the current connection is refused as unauthorized
- **THEN** the client is restarted once

#### Scenario: a logout or stop during the restart leaves the client closed
- **WHEN** the client is closed while the restart is closing the connection
- **THEN** the restart does not launch a new connection and the client stays closed

#### Scenario: restart of a client that is not running
- **WHEN** the restart reaches a client that is stopped, or closing with a start deferred
- **THEN** it starts nothing itself and the deferred start still runs

#### Scenario: second refusal on the same connection
- **WHEN** a second re-subscribe on the same connection is refused as unauthorized
- **THEN** the client is not restarted again

#### Scenario: refusal persists after the reconnect
- **WHEN** the subscribe of that charger on the new connection is refused as unauthorized
- **THEN** the client is not restarted

#### Scenario: first subscribe refused after connect
- **WHEN** the first subscribe of a charger on a connection is refused as unauthorized
- **THEN** the client is restarted once

#### Scenario: first subscribe refused again after the restart
- **WHEN** the subscribe of that charger on the new connection is refused as unauthorized too
- **THEN** the client is not restarted and the subscribe is retried with backoff

#### Scenario: first subscribe refused after the charger subscribed
- **WHEN** that charger has subscribed successfully since its refusal restarted the client, and a
  later first subscribe of it is refused as unauthorized
- **THEN** the client is restarted again

#### Scenario: unsubscribe refused while other chargers remain
- **WHEN** the unsubscribe of a removed charger is refused as unauthorized and another charger is
  still registered
- **THEN** the client is restarted once

#### Scenario: second refused unsubscribe on the same connection
- **WHEN** two chargers are removed on one connection and both unsubscribes are refused as unauthorized
- **THEN** the client is restarted once

#### Scenario: unsubscribe refused by a replaced connection
- **WHEN** the connection is replaced while a removed charger's unsubscribe is in flight, and that
  unsubscribe is then refused as unauthorized
- **THEN** the client is not restarted

#### Scenario: unsubscribe of a charger never subscribed refused
- **WHEN** a charger that is not subscribed is removed and its unsubscribe is refused as unauthorized
- **THEN** the client is not restarted

#### Scenario: unsubscribe of the last charger refused
- **WHEN** the unsubscribe of the last registered charger is refused as unauthorized
- **THEN** the client is closed and not restarted

#### Scenario: other error
- **WHEN** a re-subscribe of a subscribed charger, or the unsubscribe of a removed one, fails with
  another error
- **THEN** the client is not restarted

### Requirement: SignalR Hub Endpoint
The SignalR client SHALL connect to `<signalr_base_url>/hubs/chargers` with the header
`Authorization: Bearer <access token>`, giving up on creating the connection after `signalr_conn_creation_timeout`,
and SHALL run it with the keep-alive interval `signalr_keep_alive_interval` and the server timeout
`signalr_timeout_interval`. A charger SHALL be subscribed with the hub method `SubscribeWithCurrentState(<id>, true)`,
so Easee sends its current state first, and unsubscribed with `Unsubscribe(<id>)`. A hub call SHALL fail with
`timeout` when no result arrives within `signalr_invoke_timeout`, and with `client is not running` when the client
is stopped or has no connection object. The connection object is published just before the client starts it, so a call
landing in between fails at once with `client not started`. A call on a connection being set up waits for it: it
succeeds when the connection comes up and the result arrives within `signalr_invoke_timeout`, fails with
`client closed` and the connection's error when the setup fails within that time, and fails with `timeout` when that
time runs out first. A connection that drops is not resumed: a call on it fails with `client closed` and the
connection's error, and the client dials a new one.

#### Scenario: charger subscribed
- **WHEN** a charger is subscribed on a live connection
- **THEN** `SubscribeWithCurrentState` is invoked with its ID and `true`

#### Scenario: hub call without an answer
- **WHEN** a hub call gets no result within `signalr_invoke_timeout`
- **THEN** it fails with `timeout`

#### Scenario: hub call while disconnected
- **WHEN** a hub call is made while the client is not running
- **THEN** it fails with `client is not running` and nothing is sent

