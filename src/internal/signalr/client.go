package signalr

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"sync"
	"time"

	"github.com/futurehomeno/cliffhanger/auth"
	"github.com/futurehomeno/cliffhanger/backoff"
	"github.com/futurehomeno/cliffhanger/telemetry"
	"github.com/philippseith/signalr"
	log "github.com/sirupsen/logrus"

	"github.com/futurehomeno/edge-easee-adapter/internal/config"
	"github.com/futurehomeno/edge-easee-adapter/internal/model"
)

const (
	signalRURI = "/hubs/chargers"
)

// Client is the interface for the SignalR client.
type Client interface {
	// Start is idempotent and never blocks. A start racing an in-flight Close is remembered
	// and applied when that close completes, so callers need not order the two themselves.
	// On a running client it wakes a start attempt waiting for login.
	Start()
	Close() error
	// Restart closes a running client and starts it again, unless a Close arrives first.
	Restart()

	SubscribeCharger(id string) error
	UnsubscribeCharger(id string) error
	Connected() bool
	StateC() <-chan model.ClientState
	ObservationC() <-chan model.Observation
}

type client struct {
	mu      sync.Mutex
	wg      sync.WaitGroup
	running bool
	closing bool
	// startRequested records a Start that arrived while a Close was draining, so the
	// close can re-arm the client instead of dropping the request on the floor.
	startRequested bool
	cancel         context.CancelFunc

	// invokeMu keeps one hub call in flight: philippseith/signalr v0.11.0 can give concurrent calls the same ID.
	invokeMu      sync.Mutex
	connection    signalr.Client
	cfg           *config.Service
	tokenProvider func() (string, error)
	receiver      *receiver
	backoff       backoff.Stateful
	tel           telemetry.Telemetry

	states       chan model.ClientState
	observations chan model.Observation

	connState model.ClientState

	// wake lets Start() - which the login path calls - cut short the wait of a client that
	// found no session, so it connects right after login instead of after its backoff.
	wake chan struct{}

	// newConn is a test seam; nil means the real getClient.
	newConn func(ctx context.Context) (signalr.Client, error)
}

func NewClient(cfg *config.Service, tokenProvider func() (string, error), tel telemetry.Telemetry) Client {
	observations := make(chan model.Observation, 500)

	return &client{
		cfg:           cfg,
		tokenProvider: tokenProvider,
		tel:           tel,
		receiver:      newReceiver(observations),
		backoff:       cfg.SignalRBackoffStateful(),
		states:        make(chan model.ClientState, 10),
		observations:  observations,
		wake:          make(chan struct{}, 1),
	}
}

func (c *client) SubscribeCharger(id string) error {
	return c.invoke("SubscribeWithCurrentState", id, true) // true stands for sending initial batch of data
}

func (c *client) UnsubscribeCharger(id string) error {
	return c.invoke("Unsubscribe", id)
}

func (c *client) Connected() bool {
	c.mu.Lock()
	defer c.mu.Unlock()

	if !c.running {
		return false
	}

	return c.connState == model.ClientStateConnected
}

func (c *client) StateC() <-chan model.ClientState {
	return c.states
}

func (c *client) ObservationC() <-chan model.Observation {
	return c.observations
}

func (c *client) Start() {
	c.mu.Lock()
	defer c.mu.Unlock()

	// handleConnection takes c.mu on its way out, so Close() cannot hold the lock across
	// wg.Wait(). Starting in that window either panics ("Add called concurrently with Wait")
	// or hands Wait a goroutine holding a fresh, uncancelled context. Remember the request
	// instead: Close re-arms the client on its way out, or a login racing the auth-loss
	// teardown would leave every charger unsubscribed until the process restarts.
	if c.closing {
		c.startRequested = true

		return
	}

	if c.running {
		select {
		case c.wake <- struct{}{}:
		default:
		}

		return
	}

	c.launch()
}

// launch starts the connection goroutine. The caller must hold c.mu and have established
// that the client is not already running.
func (c *client) launch() {
	ctx, cancel := context.WithCancel(context.Background())
	c.cancel = cancel

	c.wg.Add(1)

	go func() {
		defer c.wg.Done()

		c.handleConnection(ctx)
	}()

	c.running = true
}

func (c *client) Close() error {
	c.close(false)

	return nil
}

func (c *client) Restart() { c.close(true) }

// close with restart defers a Start of its own, so a Close during the drain cancels it like any other.
func (c *client) close(restart bool) {
	c.mu.Lock()

	if !c.running || c.closing {
		// A close arriving here is the newest shutdown intent, so it must outrank a Start
		// this or an in-flight close already deferred - otherwise the drain re-arms the
		// client after this caller was told it was closed.
		if !restart {
			c.startRequested = false
		}

		c.mu.Unlock()

		return
	}

	if c.cancel != nil {
		c.cancel()
		c.cancel = nil
	}

	c.backoff.Reset()
	c.running = false
	c.closing = true
	c.startRequested = restart
	c.mu.Unlock()

	c.wg.Wait()

	c.mu.Lock()

	// closing stays true until the deferred Start is applied, so a Close racing this
	// tail still takes the early-exit guard above and clears startRequested. Dropping
	// the lock to call Start() instead would re-arm the client from a stale local read
	// after that closer was already told it was closed.
	if c.startRequested {
		c.startRequested = false

		c.launch()
	}

	c.closing = false
	c.mu.Unlock()
}

func (c *client) invoke(method string, args ...any) error {
	c.invokeMu.Lock()
	defer c.invokeMu.Unlock()

	c.mu.Lock()
	conn := c.connection
	running := c.running
	c.mu.Unlock()

	if !running || conn == nil {
		return errors.New("client is not running")
	}

	timer := time.NewTimer(c.cfg.SignalRInvokeTimeout())
	defer timer.Stop()

	results := conn.Invoke(method, args...)

	select {
	case result := <-results:
		return result.Error
	case <-timer.C:
		return errors.New("timeout")
	}
}

func (c *client) handleConnection(ctx context.Context) {
	defer telemetry.RecoverAndEmit(c.tel, "handleConnection", true)

	var waitingForLogin bool

	for {
		// A wake from before this attempt is stale: the attempt already sees the current session.
		select {
		case <-c.wake:
		default:
		}

		conn, err := c.dial(ctx)
		notLoggedIn := errors.Is(err, auth.ErrNotLoggedIn)

		switch {
		case notLoggedIn:
			if waitingForLogin {
				log.Debugf("signalR: still not logged in: %v", err)
			} else {
				log.Info("signalR: not logged in, waiting for login")
			}
		case err != nil:
			log.Warnf("Unable to start signalr client err: %v", err)
		default:
			c.setConnection(conn)

			// The library does not replay the current state to a late observer, so a fast
			// handshake would lose ClientConnected if we registered after Start().
			states := make(chan signalr.ClientState, 1)
			cancelObserve := conn.ObserveStateChanged(states)

			conn.Start()
			c.notifyState(ctx, states)

			// Stop first: it cancels the library context that unblocks a pending state
			// send, which holds the mutex the observer cancellation needs.
			conn.Stop()
			cancelObserve()
		}

		c.setConnection(nil)

		waitingForLogin = notLoggedIn

		var wake <-chan struct{}
		if notLoggedIn {
			wake = c.wake
		}

		select {
		case <-ctx.Done():
			return
		case <-wake:
		case <-time.After(c.backoff.Next()):
		}
	}
}

func (c *client) setConnection(conn signalr.Client) {
	c.mu.Lock()
	defer c.mu.Unlock()

	c.connection = conn
}

func (c *client) dial(ctx context.Context) (signalr.Client, error) {
	if c.newConn != nil {
		return c.newConn(ctx)
	}

	return c.getClient(ctx)
}

func (c *client) notifyState(ctx context.Context, ch <-chan signalr.ClientState) {
	// Bounds a connection that runs but never reports connected; without it the adapter
	// stays subscribed to nothing until the server drops the zombie hours later.
	timeout := c.cfg.SignalRTimeoutInterval()
	connectDeadline := time.NewTimer(timeout)
	defer connectDeadline.Stop()

	for {
		select {
		case <-connectDeadline.C:
			log.Warnf("signalR: no connected state within %s, reconnecting", timeout)

			return

		case <-ctx.Done():
			// Close() cancels the context, so this is the only notice of a shutdown the
			// manager gets; swallowing it leaves its per-charger subscriptions marked live
			// against a connection that is gone. The send cannot block on a done context,
			// hence the buffered non-blocking form.
			if c.updateState(model.ClientStateDisconnected) {
				select {
				case c.states <- model.ClientStateDisconnected:
				default:
				}
			}

			return

		case clientState := <-ch:
			// The library delivers each state from its own goroutine, so a Connecting can land
			// after Connected; only Connected and Closed carry information for the adapter.
			if clientState != signalr.ClientConnected && clientState != signalr.ClientClosed {
				continue
			}

			state := model.ClientStateDisconnected
			if clientState == signalr.ClientConnected {
				state = model.ClientStateConnected

				connectDeadline.Stop()
				c.backoff.Reset()
			}

			if c.updateState(state) {
				select {
				case c.states <- state:
				case <-ctx.Done():
				}
			}

			if clientState == signalr.ClientClosed {
				return
			}
		}
	}
}

func (c *client) updateState(state model.ClientState) bool {
	c.mu.Lock()
	defer c.mu.Unlock()

	if c.connState != state {
		c.connState = state
		log.Info("signalR client state: ", state)

		return true
	}

	return false
}

func (c *client) getClient(ctx context.Context) (signalr.Client, error) {
	connection, err := c.getConnection(ctx)
	if err != nil {
		return nil, err
	}

	return signalr.NewClient(
		ctx,
		signalr.KeepAliveInterval(c.cfg.SignalRKeepAliveInterval()),
		signalr.TimeoutInterval(c.cfg.SignalRTimeoutInterval()),
		signalr.WithConnection(connection),
		signalr.WithReceiver(c.receiver),
		signalr.Logger(newLogger(), false),
	)
}

func sleepCtx(ctx context.Context, d time.Duration) {
	timer := time.NewTimer(d)
	defer timer.Stop()

	select {
	case <-ctx.Done():
	case <-timer.C:
	}
}

func (c *client) getConnection(ctx context.Context) (signalr.Connection, error) {
	token, err := c.tokenProvider()
	if err != nil {
		// The signalR library retries connection creation in a tight forever loop (-1 timeout)
		// once authorization breaks, logging every failure. Sleeping here throttles that spam.
		// Not logged in is left to handleConnection, which wakes on login.
		if !errors.Is(err, auth.ErrNotLoggedIn) {
			sleepCtx(ctx, time.Minute)
		}

		return nil, fmt.Errorf("unable to get access token (signalR): %w", err)
	}

	headers := func() http.Header {
		h := make(http.Header)
		h.Add("Authorization", "Bearer "+token)

		return h
	}

	connCtx, cancel := context.WithTimeout(ctx, c.cfg.SignalRConnCreationTimeout())
	defer cancel()

	url := c.cfg.SignalRBaseURL() + signalRURI

	conn, err := signalr.NewHTTPConnection(connCtx, url, signalr.WithHTTPHeaders(headers))
	if err != nil {
		// See the comment above for another sleep.
		sleepCtx(ctx, 30*time.Second)

		return nil, fmt.Errorf("unable to instantiate signalR connection: %w", err)
	}

	return conn, nil
}
