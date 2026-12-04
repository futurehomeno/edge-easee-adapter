package signalr

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/futurehomeno/cliffhanger/auth"
	"github.com/futurehomeno/cliffhanger/backoff"
	"github.com/philippseith/signalr"
	log "github.com/sirupsen/logrus"
	logtest "github.com/sirupsen/logrus/hooks/test"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/futurehomeno/edge-easee-adapter/internal/config"
	"github.com/futurehomeno/edge-easee-adapter/internal/model"
	"github.com/futurehomeno/edge-easee-adapter/internal/test/fakes"
	mockedstorage "github.com/futurehomeno/edge-easee-adapter/internal/test/mocks/storage"
)

// TestClient_StartDuringCloseIsReArmed pins the recovery for the window Close() must open
// when it drops c.mu before wg.Wait(). A Start() landing there cannot start the goroutine
// itself, so it is remembered and applied on the way out - without that, a login racing the
// auth-loss teardown left every charger unsubscribed until the process restarted.
func TestClient_StartDuringCloseIsReArmed(t *testing.T) {
	c := newIdleClient(t)

	// Stand in for a live connection goroutine: Close blocks in wg.Wait() until this is
	// released, holding the window open for the Start below.
	c.running = true

	c.wg.Add(1)

	var wg sync.WaitGroup

	wg.Add(1)

	go func() { defer wg.Done(); assert.NoError(t, c.Close()) }()

	require.Eventually(t, func() bool {
		c.mu.Lock()
		defer c.mu.Unlock()

		return c.closing
	}, time.Second, time.Millisecond, "Close never opened its drain window")

	c.Start()

	c.mu.Lock()
	requested := c.startRequested
	running := c.running
	c.mu.Unlock()

	assert.True(t, requested, "a Start during Close must be remembered")
	assert.False(t, running, "a Start during Close must not start the goroutine itself")

	c.wg.Done()
	wg.Wait()

	c.mu.Lock()
	defer c.mu.Unlock()

	assert.True(t, c.running, "Close must re-arm the client for the Start it deferred")
	assert.False(t, c.startRequested, "the deferred Start must be consumed, not left pending")
}

// TestClient_ConcurrentCloseCancelsDeferredStart pins the ordering between a deferred Start
// and a later Close. A close landing while another is draining reports success, so it must
// also clear the pending start - otherwise the drain re-arms the client on its way out and
// leaves a logout racing a login with the connection still up.
func TestClient_ConcurrentCloseCancelsDeferredStart(t *testing.T) {
	c := newIdleClient(t)

	c.running = true

	c.wg.Add(1)

	var wg sync.WaitGroup

	wg.Add(1)

	go func() { defer wg.Done(); assert.NoError(t, c.Close()) }()

	require.Eventually(t, func() bool {
		c.mu.Lock()
		defer c.mu.Unlock()

		return c.closing
	}, time.Second, time.Millisecond, "Close never opened its drain window")

	// A login racing the teardown, then the logout that must win over it.
	c.Start()
	require.NoError(t, c.Close(), "a close during the drain still reports success")

	c.wg.Done()
	wg.Wait()

	c.mu.Lock()
	defer c.mu.Unlock()

	assert.False(t, c.running, "a Close that returned nil must not leave the client running")
	assert.False(t, c.startRequested, "the later Close must cancel the deferred Start")
}

// newIdleClient returns a client closed on cleanup. Its token provider always fails, which keeps a
// (re-)armed goroutine cheap: it retries behind the backoff instead of reaching the network.
func newIdleClient(t *testing.T) *client {
	t.Helper()

	storage := mockedstorage.NewStorage[*config.Config](t)
	storage.On("Model").Return(&config.Config{}).Maybe()
	storage.On("Save").Return(nil).Maybe()

	c := &client{
		cfg:           config.NewService(storage),
		tokenProvider: func() (string, error) { return "", assert.AnError },
		backoff:       backoff.NewStateful(time.Millisecond, time.Millisecond, time.Millisecond, 1, 1),
	}

	t.Cleanup(func() { assert.NoError(t, c.Close()) })

	return c
}

// The unauthorized re-subscribe reconnects through Restart, which drains like Close: a Logout or
// Stop closing the client meanwhile must win over the relaunch, and a Restart that finds the
// client closing must neither relaunch it nor cancel the Start that close deferred.
func TestClient_Restart(t *testing.T) {
	closeClient := func(c *client) { _ = c.Close() }

	for _, tc := range []struct {
		name    string
		open    func(c *client)
		during  []func(c *client)
		running bool
	}{
		{"relaunches", (*client).Restart, nil, true},
		{"a close during the drain wins", (*client).Restart, []func(*client){closeClient}, false},
		{"does not relaunch a closing client", closeClient, []func(*client){(*client).Restart}, false},
		{"keeps a start deferred by a close", closeClient, []func(*client){(*client).Start, (*client).Restart}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := newIdleClient(t)

			// Stands in for a live connection goroutine, holding the drain open until released.
			c.running = true

			c.wg.Add(1)

			opened := make(chan struct{})

			go func() { defer close(opened); tc.open(c) }()

			require.Eventually(t, func() bool {
				c.mu.Lock()
				defer c.mu.Unlock()

				return c.closing
			}, time.Second, time.Millisecond, "the drain window never opened")

			for _, call := range tc.during {
				call(c)
			}

			c.wg.Done()
			<-opened

			c.mu.Lock()
			defer c.mu.Unlock()

			assert.Equal(t, tc.running, c.running)
			assert.False(t, c.startRequested)
		})
	}
}

func TestClient_RestartLeavesAStoppedClientStopped(t *testing.T) {
	c := newIdleClient(t)

	c.Restart()

	c.mu.Lock()
	defer c.mu.Unlock()

	assert.False(t, c.running)
}

// fakeLibClient mirrors philippseith/signalr v0.11.0: state changes reach only the
// observers registered at the moment they happen, because ObserveStateChanged never
// replays the current state. It models the fast handshake the customer hub hit - the run
// loop reaches ClientConnected before Start returns - so an observer registered after
// Start misses the connection for good.
type fakeLibClient struct {
	signalr.Client

	mu        sync.Mutex
	wg        sync.WaitGroup
	state     signalr.ClientState
	observers []chan signalr.ClientState
	connect   bool
	// sequence, when set, replaces the default Start states and is delivered strictly in order.
	sequence []signalr.ClientState

	// stopped, when set, is closed by Stop so a cancellation can tell whether it came first.
	stopped             chan struct{}
	stopOnce            sync.Once
	cancelledBeforeStop bool
}

func (f *fakeLibClient) Start() {
	if f.sequence != nil {
		// Delivered off Start and one at a time, so the order is fixed and the reader can run.
		go func() {
			for _, state := range f.sequence {
				f.deliver(state)
			}
		}()

		return
	}

	f.setState(signalr.ClientConnecting)

	if !f.connect {
		return
	}

	f.setState(signalr.ClientConnected)
}

func (f *fakeLibClient) Stop() {
	f.wg.Wait()
	f.setState(signalr.ClientClosed)

	if f.stopped != nil {
		f.stopOnce.Do(func() { close(f.stopped) })
	}
}

func (f *fakeLibClient) State() signalr.ClientState {
	f.mu.Lock()
	defer f.mu.Unlock()

	return f.state
}

func (f *fakeLibClient) ObserveStateChanged(ch chan signalr.ClientState) context.CancelFunc {
	f.mu.Lock()
	defer f.mu.Unlock()

	f.observers = append(f.observers, ch)

	return func() {
		f.mu.Lock()
		defer f.mu.Unlock()

		if f.stopped != nil {
			select {
			case <-f.stopped:
			default:
				f.cancelledBeforeStop = true
			}
		}

		for i, observer := range f.observers {
			if observer == ch {
				f.observers = append(f.observers[:i], f.observers[i+1:]...)

				break
			}
		}
	}
}

func (f *fakeLibClient) deliver(state signalr.ClientState) {
	f.mu.Lock()
	defer f.mu.Unlock()

	f.state = state

	for _, ch := range f.observers {
		timer := time.NewTimer(5 * time.Second)

		select {
		case ch <- state:
		case <-timer.C:
		}

		timer.Stop()
	}
}

func (f *fakeLibClient) setState(state signalr.ClientState) {
	f.mu.Lock()
	defer f.mu.Unlock()

	f.state = state

	for _, ch := range f.observers {
		f.wg.Add(1)

		go func(ch chan signalr.ClientState) {
			defer f.wg.Done()

			f.mu.Lock()
			defer f.mu.Unlock()

			for _, current := range f.observers {
				if current == ch {
					// The library blocks here until the reader takes it or the client
					// context ends; the timeout stands in for that context.
					timer := time.NewTimer(5 * time.Second)
					defer timer.Stop()

					select {
					case ch <- state:
					case <-timer.C:
					}
				}
			}
		}(ch)
	}
}

func newTestClient(t *testing.T, timeout time.Duration, newConn func(ctx context.Context) (signalr.Client, error)) *client {
	t.Helper()

	cfg := config.NewService(fakes.NewConfigStorage(t, &config.Config{}, config.Factory))
	require.NoError(t, cfg.SetSignalRTimeoutInterval(timeout))
	require.NoError(t, cfg.SetSignalRInitialBackoff(time.Millisecond))
	require.NoError(t, cfg.SetSignalRRepeatedBackoff(time.Millisecond))
	require.NoError(t, cfg.SetSignalRFinalBackoff(time.Millisecond))

	c, ok := NewClient(cfg, func() (string, error) { return "test-token", nil }, nil).(*client)
	require.True(t, ok)

	c.newConn = newConn

	return c
}

// The observer has to be registered before Start, or a handshake that completes within it
// publishes ClientConnected to nobody and the adapter stays blind until the server hangs up.
func TestClient_PublishesConnectedOnFastHandshake(t *testing.T) {
	c := newTestClient(t, time.Minute, func(context.Context) (signalr.Client, error) {
		return &fakeLibClient{connect: true}, nil
	})

	c.Start()
	t.Cleanup(func() { require.NoError(t, c.Close()) })

	assert.Equal(t, model.ClientStateConnected, waitForClientState(t, c.StateC()))
}

// A connection that runs but never reports connected must be abandoned within the timeout
// interval instead of being kept forever.
func TestClient_RedialsWhenConnectedNeverArrives(t *testing.T) {
	dials := make(chan struct{}, 10)

	c := newTestClient(t, 50*time.Millisecond, func(context.Context) (signalr.Client, error) {
		select {
		case dials <- struct{}{}:
		default:
		}

		return &fakeLibClient{}, nil
	})

	c.Start()
	t.Cleanup(func() { require.NoError(t, c.Close()) })

	for i := range 2 {
		select {
		case <-dials:
		case <-time.After(5 * time.Second):
			t.Fatalf("timed out waiting for dial %d", i+1)
		}
	}
}

// The library's pending state sends hold its mutex until the client context ends, and the
// observer cancellation needs that mutex: cancelling before Stop can deadlock the loop.
func TestClient_StopsConnectionBeforeCancellingObserver(t *testing.T) {
	fake := &fakeLibClient{stopped: make(chan struct{})}

	c := newTestClient(t, 50*time.Millisecond, func(context.Context) (signalr.Client, error) {
		return fake, nil
	})

	c.Start()

	select {
	case <-fake.stopped:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for the connection to be stopped")
	}

	require.NoError(t, c.Close())

	fake.mu.Lock()
	defer fake.mu.Unlock()

	assert.False(t, fake.cancelledBeforeStop, "observer was cancelled before the connection was stopped")
}

// A Connecting delivered after Connected is stale, not a disconnect: publishing it would make
// the manager drop every subscription on a live connection with nothing left to restore them.
func TestClient_IgnoresStaleConnectingAfterConnected(t *testing.T) {
	c := newTestClient(t, time.Minute, func(context.Context) (signalr.Client, error) {
		return &fakeLibClient{sequence: []signalr.ClientState{signalr.ClientConnected, signalr.ClientConnecting}}, nil
	})

	c.Start()
	t.Cleanup(func() { require.NoError(t, c.Close()) })

	assert.Equal(t, model.ClientStateConnected, waitForClientState(t, c.StateC()))

	select {
	case state := <-c.StateC():
		t.Fatalf("unexpected state %s after a stale Connecting", state)
	case <-time.After(200 * time.Millisecond):
	}

	assert.True(t, c.Connected())
}

type overlapClient struct {
	signalr.Client

	mu       sync.Mutex
	inFlight int
	peak     int
}

func (f *overlapClient) Invoke(string, ...any) <-chan signalr.InvokeResult {
	f.mu.Lock()
	f.inFlight++
	f.peak = max(f.peak, f.inFlight)
	f.mu.Unlock()

	results := make(chan signalr.InvokeResult, 1)

	go func() {
		time.Sleep(150 * time.Millisecond)

		f.mu.Lock()
		f.inFlight--
		f.mu.Unlock()

		results <- signalr.InvokeResult{}
	}()

	return results
}

// philippseith/signalr v0.11.0 can give two concurrent invocations the same ID, and the second completion for it
// closes the connection (issue 16).
func TestClient_InvokesOneAtATime(t *testing.T) {
	c := newTestClient(t, time.Minute, nil)
	// Four 150 ms calls outlast one timeout, so a timeout counted from the call, not from its turn, fails the last.
	require.NoError(t, c.cfg.SetSignalRInvokeTimeout(500*time.Millisecond))

	conn := &overlapClient{}
	c.connection, c.running = conn, true

	var wg sync.WaitGroup

	for i := range 4 {
		wg.Go(func() {
			assert.NoError(t, c.SubscribeCharger(fmt.Sprintf("EH%d", i)), "the timeout must count from the call's turn")
		})
	}

	wg.Wait()

	assert.Equal(t, 1, conn.peak, "hub calls overlapped")
}

func waitForClientState(t *testing.T, states <-chan model.ClientState) model.ClientState {
	t.Helper()

	select {
	case state := <-states:
		return state
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for a client state")

		return model.ClientStateDisconnected
	}
}

// On hub 59e47463 the reconnect replay overflowed the buffer while the run loop was busy writing
// sessions, and the Start session replay was lost. The replay of every supported observation for a
// 20-charger account has to fit without any draining.
func TestClient_ObservationBufferHoldsAReconnectReplay(t *testing.T) {
	c := newTestClient(t, time.Minute, nil)

	for i := range 20 {
		for _, id := range model.SupportedObservationIDs() {
			c.receiver.ProductUpdate(model.Observation{ID: id, ChargerID: fmt.Sprintf("EH%d", i)})
		}
	}

	assert.Len(t, c.observations, 20*len(model.SupportedObservationIDs()))
}

// Hubs keep their chargers' things after a logout, so the client is started with no session
// and used to warn on every retry forever; a later login then waited out the backoff.
func TestClient_WaitsForLoginWithoutWarning(t *testing.T) {
	hook := logtest.NewLocal(log.StandardLogger())
	t.Cleanup(hook.Reset)

	var loggedIn atomic.Bool

	calls := make(chan struct{}, 10)

	cfg := config.NewService(fakes.NewConfigStorage(t, &config.Config{}, config.Factory))

	c, ok := NewClient(cfg, func() (string, error) {
		in := loggedIn.Load()
		calls <- struct{}{}

		if !in {
			return "", fmt.Errorf("refresh: %w", auth.ErrNotLoggedIn)
		}

		return "test-token", nil
	}, nil).(*client)
	require.True(t, ok)

	c.backoff = backoff.NewStateful(time.Hour, time.Hour, time.Hour, 1, 1)

	c.Start()
	t.Cleanup(func() { require.NoError(t, c.Close()) })

	awaitCall := func(msg string) {
		t.Helper()

		select {
		case <-calls:
		case <-time.After(time.Second):
			require.FailNow(t, msg)
		}
	}

	awaitCall("the client never asked for a token")

	c.Start()
	awaitCall("Start must wake a client waiting for login")

	loggedIn.Store(true)
	c.Start()
	awaitCall("Start after login must dial at once, not after the backoff")

	var infos int

	for _, entry := range hook.AllEntries() {
		if strings.Contains(entry.Message, "not logged in") {
			assert.Greater(t, entry.Level, log.WarnLevel, "not logged in must not warn: %q", entry.Message)
		}

		if entry.Level == log.InfoLevel && strings.Contains(entry.Message, "login") {
			infos++
		}
	}

	assert.Equal(t, 1, infos, "waiting for login must be logged at info once per streak")
}

// Register calls Start() once per charger, so a wake left over from before an attempt must not
// cut short the wait that attempt's "not logged in" begins.
func TestClient_StaleWakeDoesNotSkipLoginWait(t *testing.T) {
	calls := make(chan struct{}, 10)

	cfg := config.NewService(fakes.NewConfigStorage(t, &config.Config{}, config.Factory))

	c, ok := NewClient(cfg, func() (string, error) {
		calls <- struct{}{}

		return "", auth.ErrNotLoggedIn
	}, nil).(*client)
	require.True(t, ok)

	c.backoff = backoff.NewStateful(time.Hour, time.Hour, time.Hour, 1, 1)
	c.wake <- struct{}{}

	c.Start()
	t.Cleanup(func() { require.NoError(t, c.Close()) })

	<-calls

	select {
	case <-calls:
		assert.Fail(t, "a stale wake skipped the wait for login")
	case <-time.After(100 * time.Millisecond):
	}
}
