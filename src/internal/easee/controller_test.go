package easee_test

import (
	"encoding/json"
	"errors"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/futurehomeno/cliffhanger/adapter"
	"github.com/futurehomeno/cliffhanger/adapter/service/alarm"
	"github.com/futurehomeno/cliffhanger/adapter/service/chargepoint"
	"github.com/futurehomeno/cliffhanger/adapter/service/numericmeter"
	"github.com/futurehomeno/cliffhanger/adapter/service/parameters"
	"github.com/futurehomeno/cliffhanger/database"
	"github.com/futurehomeno/cliffhanger/router"
	"github.com/futurehomeno/cliffhanger/types"
	"github.com/futurehomeno/fimpgo"
	"github.com/futurehomeno/fimpgo/fimptype"
	"github.com/michalkurzeja/go-clock"
	log "github.com/sirupsen/logrus"
	logtest "github.com/sirupsen/logrus/hooks/test"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"

	"github.com/futurehomeno/edge-easee-adapter/internal/cache"
	"github.com/futurehomeno/edge-easee-adapter/internal/config"
	"github.com/futurehomeno/edge-easee-adapter/internal/db"
	"github.com/futurehomeno/edge-easee-adapter/internal/easee"
	"github.com/futurehomeno/edge-easee-adapter/internal/model"
	"github.com/futurehomeno/edge-easee-adapter/internal/signalr"
	"github.com/futurehomeno/edge-easee-adapter/internal/test/fakes"
	mockapi "github.com/futurehomeno/edge-easee-adapter/internal/test/mocks/api"
	mockedcache "github.com/futurehomeno/edge-easee-adapter/internal/test/mocks/cache"
	mockeddb "github.com/futurehomeno/edge-easee-adapter/internal/test/mocks/db"
	mockedsignalr "github.com/futurehomeno/edge-easee-adapter/internal/test/mocks/signalr"
)

func newTestController(
	t *testing.T,
	manager *mockedsignalr.Manager,
	cacheMock *mockedcache.Cache,
	clientMock *mockapi.Client,
	sessionStorage db.ChargingSessionStorage,
	cfg *config.Config,
	persisted ...types.PhaseMode,
) easee.Controller {
	t.Helper()

	var persistedPhase types.PhaseMode
	if len(persisted) > 0 {
		persistedPhase = persisted[0]
	}

	if cfg == nil {
		cfg = &config.Config{}
	}

	// Starts and stops re-sync 15s after the send, which the clock-driven tests reach.
	if manager == nil {
		manager = mockedsignalr.NewManager(t)
		manager.On("Resync", "test-charger").Maybe()
	}

	if m, ok := sessionStorage.(*mockeddb.ChargingSessionStorage); ok {
		keepUserStop(m)
	}

	// A stop reads the reported state; a test that sets it has registered it already.
	if cacheMock != nil {
		for method, value := range map[string]any{"ChargerState": chargepoint.StateUnknown, "TotalPower": 0.0} {
			if !slices.ContainsFunc(cacheMock.ExpectedCalls, func(c *mock.Call) bool { return c.Method == method }) {
				cacheMock.On(method).Return(value, time.Time{}).Maybe()
			}
		}
	}

	storage := fakes.NewConfigStorage(t, cfg, config.Factory)
	cfgService := config.NewService(storage)

	ctrl := easee.NewController(
		manager,
		clientMock,
		"test-charger",
		cacheMock,
		cfgService,
		sessionStorage,
		func() types.PhaseMode { return persistedPhase },
		nil,
	)

	// Runs before an earlier-registered clock.Restore: a deferred send still in flight reads the clock.
	t.Cleanup(ctrl.Teardown)

	return ctrl
}

// newLiveCacheController drives the real cache: these cases set a phase mode and then read the
// report cliffhanger forces right after it, so what the setter records has to reach the report -
// a static mock cannot express that hand-off.
func newLiveCacheController(t *testing.T, c cache.Cache, clientMock *mockapi.Client) easee.Controller {
	t.Helper()

	managerMock := mockedsignalr.NewManager(t)
	managerMock.On("Connected", "test-charger").Return(true, signalr.DisconnectionReason(""))

	storage := fakes.NewConfigStorage(t, &config.Config{}, config.Factory)

	sessionStorage := mockeddb.NewChargingSessionStorage(t)
	keepUserStop(sessionStorage)

	ctrl := easee.NewController(managerMock, clientMock, "test-charger", c, config.NewService(storage),
		sessionStorage, func() types.PhaseMode { return types.PhaseModeNL3 }, nil)
	t.Cleanup(ctrl.Teardown)

	return ctrl
}

// keepUserStop lets a mocked storage hold the user-stop mark, so every test runs under the rule that a stop holds.
func keepUserStop(m *mockeddb.ChargingSessionStorage) {
	var stop db.UserStop

	m.On("UserStop", "test-charger").Return(func(string) (db.UserStop, error) { return stop, nil }).Maybe()
	m.On("SetUserStop", "test-charger", mock.Anything).
		Return(func(_ string, v db.UserStop) error { stop = v; return nil }).Maybe()
}

func newSessionStorage(t *testing.T) db.ChargingSessionStorage {
	t.Helper()

	fileDB, err := database.NewDatabase(t.TempDir())
	require.NoError(t, err)

	return db.NewSessionStorage(fileDB)
}

// The channel tests drive the global clock, so they cannot run in parallel. A fired deadline
// runs on its own goroutine; each test awaits it through done, signalled from the last mock
// call of that path.
func awaitDeferred(t *testing.T, done <-chan struct{}) {
	t.Helper()

	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("the deferred send did not run")
	}
}

func signal(done chan<- struct{}) func(mock.Arguments) {
	return func(mock.Arguments) { done <- struct{}{} }
}

// pacedConfig pins the channel's window, so the timings in the channel tests do not move with
// the packaged default.
func pacedConfig() *config.Config {
	return &config.Config{PublicConfig: config.PublicConfig{OfferedCurrentWaitTime: "20s"}}
}

// Replays the customer log: a write every 5s. One send opens the window, everything inside it
// is stored, and the deadline sends the latest value once - three writes on the wire for six
// commands, none closer than the wait time.
func TestController_OfferedCurrentChannel_PacesWrites(t *testing.T) {
	clk := clock.Mock(time.Date(2026, time.September, 20, 1, 0, 0, 0, time.UTC))
	t.Cleanup(clock.Restore)

	done := make(chan struct{}, 1)

	cacheMock := mockedcache.NewCache(t)
	cacheMock.On("MaxCurrent").Return(32, time.Time{})
	cacheMock.On("RequestedOfferedCurrent").Return(0, time.Time{})
	cacheMock.On("SetRequestedOfferedCurrent", mock.Anything, mock.AnythingOfType("time.Time")).Return(true)
	cacheMock.On("WaitForOfferedCurrent", 10, mock.Anything).Return(true).Once()
	cacheMock.On("WaitForOfferedCurrent", 13, mock.Anything).Return(true).Run(signal(done)).Once()
	cacheMock.On("WaitForOfferedCurrent", 14, mock.Anything).Return(true).Run(signal(done)).Once()

	clientMock := mockapi.NewClient(t)
	clientMock.On("UpdateDynamicCurrent", "test-charger", float64(10)).Return(nil).Once()
	clientMock.On("UpdateDynamicCurrent", "test-charger", float64(13)).Return(nil).Once()
	clientMock.On("UpdateDynamicCurrent", "test-charger", float64(14)).Return(nil).Once()

	ctrl := newTestController(t, nil, cacheMock, clientMock, mockeddb.NewChargingSessionStorage(t), pacedConfig())

	require.NoError(t, ctrl.SetChargepointOfferedCurrent(10))
	clientMock.AssertNumberOfCalls(t, "UpdateDynamicCurrent", 1)

	for current := 11; current <= 13; current++ {
		clk.Add(5 * time.Second)
		require.NoError(t, ctrl.SetChargepointOfferedCurrent(current))
	}

	clk.Add(4 * time.Second) // t0+19s
	clientMock.AssertNumberOfCalls(t, "UpdateDynamicCurrent", 1)

	clk.Add(time.Second) // t0+20s: the deadline the first send opened
	awaitDeferred(t, done)
	clientMock.AssertNumberOfCalls(t, "UpdateDynamicCurrent", 2)
	clientMock.AssertCalled(t, "UpdateDynamicCurrent", "test-charger", float64(13))

	clk.Add(5 * time.Second) // t0+25s: inside the window the deferred send opened
	require.NoError(t, ctrl.SetChargepointOfferedCurrent(14))
	clientMock.AssertNumberOfCalls(t, "UpdateDynamicCurrent", 2)

	clk.Add(15 * time.Second) // t0+40s
	awaitDeferred(t, done)
	clientMock.AssertNumberOfCalls(t, "UpdateDynamicCurrent", 3)
}

// A write exactly offered_current_wait_time after the last send is on a quiet channel and goes
// out synchronously; one inside the window that send opened is stored.
func TestController_OfferedCurrentChannel_SendsAfterTheWindow(t *testing.T) {
	clk := clock.Mock(time.Date(2026, time.September, 20, 1, 0, 0, 0, time.UTC))
	t.Cleanup(clock.Restore)

	done := make(chan struct{}, 1)

	cacheMock := mockedcache.NewCache(t)
	cacheMock.On("MaxCurrent").Return(32, time.Time{})
	cacheMock.On("RequestedOfferedCurrent").Return(0, time.Time{})
	cacheMock.On("SetRequestedOfferedCurrent", mock.Anything, mock.AnythingOfType("time.Time")).Return(true)
	cacheMock.On("WaitForOfferedCurrent", 10, mock.Anything).Return(true).Once()
	cacheMock.On("WaitForOfferedCurrent", 11, mock.Anything).Return(true).Once()
	cacheMock.On("WaitForOfferedCurrent", 12, mock.Anything).Return(true).Run(signal(done)).Once()

	clientMock := mockapi.NewClient(t)
	clientMock.On("UpdateDynamicCurrent", "test-charger", mock.Anything).Return(nil)

	ctrl := newTestController(t, nil, cacheMock, clientMock, mockeddb.NewChargingSessionStorage(t), pacedConfig())

	require.NoError(t, ctrl.SetChargepointOfferedCurrent(10))

	clk.Add(20 * time.Second)
	require.NoError(t, ctrl.SetChargepointOfferedCurrent(11))
	clientMock.AssertNumberOfCalls(t, "UpdateDynamicCurrent", 2)

	clk.Add(19 * time.Second)
	require.NoError(t, ctrl.SetChargepointOfferedCurrent(12))
	clientMock.AssertNumberOfCalls(t, "UpdateDynamicCurrent", 2)

	clk.Add(time.Second) // 20s after the second send
	awaitDeferred(t, done)
	clientMock.AssertNumberOfCalls(t, "UpdateDynamicCurrent", 3)
}

// Easee zeroes the dynamic current on a stop and ignores a write that follows it too closely,
// so a stop opens the window like any other send.
func TestController_StopChargepointCharging_StampsTheChannel(t *testing.T) {
	clk := clock.Mock(time.Date(2026, time.September, 20, 1, 0, 0, 0, time.UTC))
	t.Cleanup(clock.Restore)

	done := make(chan struct{}, 1)

	cacheMock := mockedcache.NewCache(t)
	cacheMock.On("SessionCharged").Return(false).Maybe()
	cacheMock.On("MaxCurrent").Return(32, time.Time{})
	cacheMock.On("RequestedOfferedCurrent").Return(20, time.Time{})
	cacheMock.On("SetRequestedOfferedCurrent", 20, mock.AnythingOfType("time.Time")).Return(true)
	cacheMock.On("WaitForOfferedCurrent", 20, mock.Anything).Return(true).Run(signal(done)).Once()

	clientMock := mockapi.NewClient(t)
	clientMock.On("StopCharging", "test-charger").Return(nil).Once()
	clientMock.On("UpdateDynamicCurrent", "test-charger", float64(20)).Return(nil).Once()

	ctrl := newTestController(t, nil, cacheMock, clientMock, mockeddb.NewChargingSessionStorage(t), pacedConfig())

	require.NoError(t, ctrl.StopChargepointCharging())
	clientMock.AssertCalled(t, "StopCharging", "test-charger")

	clk.Add(time.Second)
	require.NoError(t, ctrl.StartChargepointCharging(&chargepoint.ChargingSettings{}))
	clientMock.AssertNotCalled(t, "UpdateDynamicCurrent", mock.Anything, mock.Anything)

	clk.Add(19 * time.Second)
	awaitDeferred(t, done)
	clientMock.AssertCalled(t, "UpdateDynamicCurrent", "test-charger", float64(20))
}

// The slot keeps whichever command arrived last, so a Start behind a stored stop cancels it and
// the charger is never paused. This reverses #162, which held the stop against every later write:
// that rule made the adapter report success for a command it then declined to carry out.
func TestController_StopChargepointCharging_IsReplacedByAStart(t *testing.T) {
	clk := clock.Mock(time.Date(2026, time.September, 20, 1, 0, 0, 0, time.UTC))
	t.Cleanup(clock.Restore)

	done := make(chan struct{}, 1)

	cacheMock := mockedcache.NewCache(t)
	cacheMock.On("MaxCurrent").Return(16, time.Time{})
	cacheMock.On("RequestedOfferedCurrent").Return(0, time.Time{})
	cacheMock.On("SetRequestedOfferedCurrent", mock.Anything, mock.AnythingOfType("time.Time")).Return(true)
	cacheMock.On("WaitForOfferedCurrent", 10, mock.Anything).Return(true).Once()
	cacheMock.On("WaitForOfferedCurrent", 16, mock.Anything).Return(true).Once()

	clientMock := mockapi.NewClient(t)
	clientMock.On("UpdateDynamicCurrent", "test-charger", float64(10)).Return(nil).Once()
	clientMock.On("UpdateDynamicCurrent", "test-charger", float64(16)).Return(nil).Run(signal(done)).Once()

	ctrl := newTestController(t, nil, cacheMock, clientMock, mockeddb.NewChargingSessionStorage(t), pacedConfig())

	require.NoError(t, ctrl.SetChargepointOfferedCurrent(10))

	clk.Add(5 * time.Second)
	require.NoError(t, ctrl.StopChargepointCharging())
	clientMock.AssertNotCalled(t, "StopCharging", mock.Anything)

	// A start behind the stored stop displaces it, so the charger is never paused.
	clk.Add(5 * time.Second)
	require.NoError(t, ctrl.StartChargepointCharging(&chargepoint.ChargingSettings{Mode: model.ChargingModeNormal}))

	clk.Add(10 * time.Second)
	awaitDeferred(t, done)
	clientMock.AssertNumberOfCalls(t, "UpdateDynamicCurrent", 2)
	clientMock.AssertNotCalled(t, "StopCharging", mock.Anything)
}

func TestController_SetChargepointOfferedCurrent(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name            string
		inputCurrent    int
		maxCurrent      int // 0 means cache is empty/unknown
		expectedCurrent float64
	}{
		{
			name:            "current within limit is sent as-is",
			inputCurrent:    16,
			maxCurrent:      32,
			expectedCurrent: 16,
		},
		{
			name:            "current equal to limit is sent as-is",
			inputCurrent:    32,
			maxCurrent:      32,
			expectedCurrent: 32,
		},
		{
			name:            "current exceeding known max is clamped to max",
			inputCurrent:    36,
			maxCurrent:      32,
			expectedCurrent: 32,
		},
		{
			name:            "current exceeding lower charger max is clamped",
			inputCurrent:    20,
			maxCurrent:      16,
			expectedCurrent: 16,
		},
		{
			name:            "current exceeding hard limit when cache empty is clamped to 32",
			inputCurrent:    40,
			maxCurrent:      0,
			expectedCurrent: 32,
		},
		{
			name:            "current within hard limit when cache empty is sent as-is",
			inputCurrent:    20,
			maxCurrent:      0,
			expectedCurrent: 20,
		},
	}

	for _, tt := range tests {
		tt := tt
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			cacheMock := mockedcache.NewCache(t)
			clientMock := mockapi.NewClient(t)

			cacheMock.On("MaxCurrent").Return(tt.maxCurrent, time.Time{})
			cacheMock.On("RequestedOfferedCurrent").Return(0, time.Time{})
			clientMock.On("UpdateDynamicCurrent", "test-charger", tt.expectedCurrent).Return(nil)
			cacheMock.On("SetRequestedOfferedCurrent", int(tt.expectedCurrent), mock.AnythingOfType("time.Time")).Return(true)
			cacheMock.On("WaitForOfferedCurrent", int(tt.expectedCurrent), mock.AnythingOfType("time.Duration")).Return(true)

			ctrl := newTestController(t, nil, cacheMock, clientMock, mockeddb.NewChargingSessionStorage(t), nil)

			err := ctrl.SetChargepointOfferedCurrent(tt.inputCurrent)

			assert.NoError(t, err)
			clientMock.AssertCalled(t, "UpdateDynamicCurrent", "test-charger", tt.expectedCurrent)
		})
	}
}

// Energy Guard repeats its target current on every balancing tick, so a charger whose max sits
// below it logged the clamp on each one.
func TestController_SetChargepointOfferedCurrent_WarnsClampOnChange(t *testing.T) {
	hook := logtest.NewLocal(log.StandardLogger())
	t.Cleanup(hook.Reset)

	limit := 13

	cacheMock := mockedcache.NewCache(t)
	cacheMock.On("SessionCharged").Return(false).Maybe()
	cacheMock.On("MaxCurrent").Return(func() int { return limit }, time.Time{})
	cacheMock.On("RequestedOfferedCurrent").Return(16, time.Time{})
	cacheMock.On("OfferedCurrent").Return(0, time.Time{}).Maybe()
	cacheMock.On("SetRequestedOfferedCurrent", mock.Anything, mock.Anything).Return(true).Maybe()
	cacheMock.On("WaitForOfferedCurrent", mock.Anything, mock.Anything).Return(true).Maybe()

	clientMock := mockapi.NewClient(t)
	clientMock.On("UpdateDynamicCurrent", "test-charger", mock.Anything).Return(nil).Maybe()

	ctrl := newTestController(t, nil, cacheMock, clientMock, mockeddb.NewChargingSessionStorage(t), nil)

	// A start, here resuming at a cached 16A, must neither log nor reset the clamp; the unclamped
	// 16A request does reset it.
	for _, req := range []struct{ current, limit int }{{20, 13}, {20, 13}, {0, 13}, {20, 13}, {22, 13}, {22, 16}, {16, 16}, {22, 16}, {22, 16}} {
		limit = req.limit

		if req.current == 0 {
			require.NoError(t, ctrl.StartChargepointCharging(&chargepoint.ChargingSettings{}))

			continue
		}

		require.NoError(t, ctrl.SetChargepointOfferedCurrent(req.current))
	}

	var warned []string

	for _, entry := range hook.AllEntries() {
		if strings.Contains(entry.Message, "Clamp offered current") {
			warned = append(warned, entry.Message)
		}
	}

	assert.Equal(t, []string{
		"[test-charger] Clamp offered current 20A to max 13A",
		"[test-charger] Clamp offered current 22A to max 13A",
		"[test-charger] Clamp offered current 22A to max 16A",
		"[test-charger] Clamp offered current 22A to max 16A",
	}, warned)
}

func TestController_StartChargepointCharging(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name             string
		settings         *chargepoint.ChargingSettings
		maxCurrent       int
		requestedCurrent int
		charged          bool
		slowCurrent      float64
		startCurrent     int
		expectedCurrent  float64
		wantErr          bool
	}{
		{
			name:             "uses maxCurrent when no requested offered current",
			settings:         &chargepoint.ChargingSettings{Mode: model.ChargingModeNormal},
			maxCurrent:       32,
			requestedCurrent: 0,
			expectedCurrent:  32,
		},
		{
			name:             "raises a low requested offered current to the start current",
			settings:         &chargepoint.ChargingSettings{Mode: model.ChargingModeNormal},
			maxCurrent:       32,
			requestedCurrent: 8,
			expectedCurrent:  16,
		},
		{
			name:             "start current is capped by maxCurrent",
			settings:         &chargepoint.ChargingSettings{Mode: model.ChargingModeNormal},
			maxCurrent:       10,
			requestedCurrent: 8,
			expectedCurrent:  10,
		},
		{
			name:             "configured start current overrides the default",
			settings:         &chargepoint.ChargingSettings{Mode: model.ChargingModeNormal},
			maxCurrent:       32,
			requestedCurrent: 8,
			startCurrent:     20,
			expectedCurrent:  20,
		},
		{
			name:             "uses requestedOfferedCurrent over maxCurrent",
			settings:         &chargepoint.ChargingSettings{Mode: model.ChargingModeNormal},
			maxCurrent:       32,
			requestedCurrent: 20,
			expectedCurrent:  20,
		},
		{
			name:             "slow mode uses configured slow current",
			settings:         &chargepoint.ChargingSettings{Mode: model.ChargingModeSlow},
			maxCurrent:       32,
			requestedCurrent: 20,
			slowCurrent:      8,
			expectedCurrent:  8,
		},
		{
			name:             "slow mode falls back to requestedOfferedCurrent when slow current not configured",
			settings:         &chargepoint.ChargingSettings{Mode: model.ChargingModeSlow},
			maxCurrent:       32,
			requestedCurrent: 20,
			slowCurrent:      0,
			expectedCurrent:  20,
		},
		{
			name:             "slow mode is not raised to the start current when slow current not configured",
			settings:         &chargepoint.ChargingSettings{Mode: model.ChargingModeSlow},
			maxCurrent:       32,
			requestedCurrent: 8,
			slowCurrent:      0,
			expectedCurrent:  8,
		},
		{
			name:             "slow mode raises a requestedOfferedCurrent below the minimum to it (issue 53)",
			settings:         &chargepoint.ChargingSettings{Mode: model.ChargingModeSlow},
			maxCurrent:       32,
			requestedCurrent: 3,
			slowCurrent:      0,
			expectedCurrent:  6,
		},
		{
			name:             "configured slow current wins over the start current",
			settings:         &chargepoint.ChargingSettings{Mode: model.ChargingModeSlow},
			maxCurrent:       32,
			requestedCurrent: 8,
			slowCurrent:      10,
			expectedCurrent:  10,
		},
		{
			name:             "bare session start with 7A cached starts at the start current",
			settings:         &chargepoint.ChargingSettings{},
			maxCurrent:       32,
			requestedCurrent: 7,
			expectedCurrent:  16,
		},
		{
			name:             "bare start current is capped by maxCurrent",
			settings:         &chargepoint.ChargingSettings{},
			maxCurrent:       10,
			requestedCurrent: 7,
			expectedCurrent:  10,
		},
		{
			name:             "bare start with no balanced current uses maxCurrent",
			settings:         &chargepoint.ChargingSettings{},
			maxCurrent:       32,
			requestedCurrent: 0,
			expectedCurrent:  32,
		},
		{
			// #163: an unseeded cache after a restart is not a charger that cannot charge. Both
			// reads are 0 until observation 47 arrives, and failing here left the user unable to
			// start even while the REST API was reachable.
			name:             "unseeded cache after a restart falls back to the 32A ceiling",
			settings:         &chargepoint.ChargingSettings{Mode: model.ChargingModeNormal},
			maxCurrent:       0,
			requestedCurrent: 0,
			expectedCurrent:  32,
		},
		{
			name:             "session start with nothing cached uses maxCurrent",
			settings:         &chargepoint.ChargingSettings{},
			maxCurrent:       20,
			requestedCurrent: 0,
			expectedCurrent:  20,
		},
		{
			name:             "resume in mode normal keeps the session current",
			settings:         &chargepoint.ChargingSettings{Mode: model.ChargingModeNormal},
			maxCurrent:       32,
			requestedCurrent: 10,
			charged:          true,
			expectedCurrent:  10,
		},
		{
			name:             "resume current is capped by maxCurrent",
			settings:         &chargepoint.ChargingSettings{},
			maxCurrent:       10,
			requestedCurrent: 20,
			charged:          true,
			expectedCurrent:  10,
		},
		{
			name:             "resume with nothing cached uses maxCurrent",
			settings:         &chargepoint.ChargingSettings{},
			maxCurrent:       20,
			requestedCurrent: 0,
			charged:          true,
			expectedCurrent:  20,
		},
	}

	for _, tt := range tests {
		tt := tt
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			cacheMock := mockedcache.NewCache(t)
			clientMock := mockapi.NewClient(t)

			cacheMock.On("MaxCurrent").Return(tt.maxCurrent, time.Time{})
			cacheMock.On("RequestedOfferedCurrent").Return(tt.requestedCurrent, time.Time{})
			cacheMock.On("SessionCharged").Return(tt.charged).Maybe()

			if !tt.wantErr {
				clientMock.On("UpdateDynamicCurrent", "test-charger", tt.expectedCurrent).Return(nil)
				cacheMock.On("SetRequestedOfferedCurrent", int(tt.expectedCurrent), mock.AnythingOfType("time.Time")).Return(true)
				cacheMock.On("WaitForOfferedCurrent", int(tt.expectedCurrent), mock.AnythingOfType("time.Duration")).Return(true)
			}

			cfg := &config.Config{}
			cfg.SlowChargingCurrentInAmperes = tt.slowCurrent
			cfg.InitialChargingCurrent = tt.startCurrent

			ctrl := newTestController(t, nil, cacheMock, clientMock, mockeddb.NewChargingSessionStorage(t), cfg)

			err := ctrl.StartChargepointCharging(tt.settings)

			if tt.wantErr {
				assert.Error(t, err)
				return
			}

			assert.NoError(t, err)
			clientMock.AssertCalled(t, "UpdateDynamicCurrent", "test-charger", tt.expectedCurrent)
		})
	}
}

// Regression: pressing Start within OfferedCurrentWaitTime of a previous identical request
// must NOT be silently suppressed by the dedup gate. The cache is only cleared async by the
// SignalR session-finished observation; if a user re-presses Start before that lands, dedup
// would otherwise drop the UpdateDynamicCurrent and leave the charger stopped.
func TestController_StartChargepointCharging_BypassesOfferedCurrentDedup(t *testing.T) {
	t.Parallel()

	cacheMock := mockedcache.NewCache(t)
	cacheMock.On("SessionCharged").Return(false).Maybe()
	clientMock := mockapi.NewClient(t)

	// Cache reports a recent identical offered-current request - exactly the state where
	// the buggy dedup would fire (lastValue == startCurrent && time.Since(lastSet) < wait).
	cacheMock.On("MaxCurrent").Return(16, time.Time{})
	cacheMock.On("RequestedOfferedCurrent").Return(16, time.Now())
	clientMock.On("UpdateDynamicCurrent", "test-charger", float64(16)).Return(nil).Once()
	cacheMock.On("SetRequestedOfferedCurrent", 16, mock.AnythingOfType("time.Time")).Return(true)
	cacheMock.On("WaitForOfferedCurrent", 16, mock.AnythingOfType("time.Duration")).Return(true)

	cfg := &config.Config{PublicConfig: config.PublicConfig{OfferedCurrentWaitTime: "15s"}}

	ctrl := newTestController(t, nil, cacheMock, clientMock, mockeddb.NewChargingSessionStorage(t), cfg)

	err := ctrl.StartChargepointCharging(&chargepoint.ChargingSettings{Mode: model.ChargingModeNormal})
	assert.NoError(t, err)
	clientMock.AssertCalled(t, "UpdateDynamicCurrent", "test-charger", float64(16))
}

// SetChargepointOfferedCurrent (the non-Start path) must keep the existing dedup so that
// rapid in-progress current adjustments to the same value don't hammer the API.
func TestController_SetChargepointOfferedCurrent_KeepsDedup(t *testing.T) {
	t.Parallel()

	cacheMock := mockedcache.NewCache(t)
	clientMock := mockapi.NewClient(t)

	cacheMock.On("MaxCurrent").Return(16, time.Time{})
	cacheMock.On("RequestedOfferedCurrent").Return(16, time.Now())

	cfg := &config.Config{PublicConfig: config.PublicConfig{OfferedCurrentWaitTime: "15s"}}

	ctrl := newTestController(t, nil, cacheMock, clientMock, mockeddb.NewChargingSessionStorage(t), cfg)

	err := ctrl.SetChargepointOfferedCurrent(16)
	assert.NoError(t, err)
	clientMock.AssertNotCalled(t, "UpdateDynamicCurrent", mock.Anything, mock.Anything)
}

// Issue 3, the operator on 2026-12-03: past the wait window an unchanged value is written again only once the charger
// reports another one.
func TestController_SetChargepointOfferedCurrent_RepeatWaitsForADifferentEcho(t *testing.T) {
	t.Parallel()

	for _, tt := range []struct {
		echo         int
		disconnected bool
		sends        int
	}{{echo: 16, sends: 0}, {echo: 10, sends: 1}, {echo: 16, disconnected: true, sends: 1}} {
		t.Run(strconv.Itoa(tt.echo)+"/disconnected="+strconv.FormatBool(tt.disconnected), func(t *testing.T) {
			t.Parallel()

			// A reboot during a stream outage shows only in the replay after the reconnect.
			managerMock := mockedsignalr.NewManager(t)
			managerMock.On("Connected", "test-charger").Return(!tt.disconnected, signalr.DisconnectionReason("")).Maybe()

			cacheMock := mockedcache.NewCache(t)
			cacheMock.On("MaxCurrent").Return(32, time.Time{})
			cacheMock.On("RequestedOfferedCurrent").Return(16, time.Now().Add(-time.Minute))
			cacheMock.On("OfferedCurrent").Return(tt.echo, time.Time{}).Maybe()
			cacheMock.On("SetRequestedOfferedCurrent", 16, mock.AnythingOfType("time.Time")).Return(true).Maybe()
			cacheMock.On("WaitForOfferedCurrent", 16, mock.Anything).Return(true).Maybe()

			clientMock := mockapi.NewClient(t)
			clientMock.On("UpdateDynamicCurrent", "test-charger", float64(16)).Return(nil).Maybe()

			ctrl := newTestController(t, managerMock, cacheMock, clientMock, mockeddb.NewChargingSessionStorage(t), nil)

			require.NoError(t, ctrl.SetChargepointOfferedCurrent(16))
			clientMock.AssertNumberOfCalls(t, "UpdateDynamicCurrent", tt.sends)
		})
	}
}

// RequestedOfferedCurrent is stamped only on a send, so the dedup compares against the last
// value on the wire and never sees the pending slot. 10 -> 16 (stored) -> 10 therefore dropped
// the third write and let the deadline send 16: balancing that oscillates back to the previous
// current lost the latest value.
func TestController_OfferedCurrentChannel_DedupDoesNotStrandAPendingValue(t *testing.T) {
	clk := clock.Mock(time.Date(2026, time.September, 20, 1, 0, 0, 0, time.UTC))
	t.Cleanup(clock.Restore)

	done := make(chan struct{}, 1)

	// Only a send stamps this, which is the blind spot: it still reads 10 after the pending
	// slot has moved on to 16.
	lastSent, lastSentAt := 0, time.Time{}

	cacheMock := mockedcache.NewCache(t)
	cacheMock.On("MaxCurrent").Return(32, time.Time{})
	cacheMock.On("RequestedOfferedCurrent").Return(func() int { return lastSent }, func() time.Time { return lastSentAt })
	cacheMock.On("SetRequestedOfferedCurrent", mock.Anything, mock.AnythingOfType("time.Time")).
		Run(func(a mock.Arguments) { lastSent, lastSentAt = a.Int(0), clk.Now() }).Return(true)
	cacheMock.On("WaitForOfferedCurrent", 10, mock.Anything).Return(true).Once()
	cacheMock.On("WaitForOfferedCurrent", 10, mock.Anything).Return(true).Run(signal(done)).Once()

	clientMock := mockapi.NewClient(t)
	clientMock.On("UpdateDynamicCurrent", "test-charger", float64(10)).Return(nil).Twice()

	ctrl := newTestController(t, nil, cacheMock, clientMock, mockeddb.NewChargingSessionStorage(t), pacedConfig())

	require.NoError(t, ctrl.SetChargepointOfferedCurrent(10))

	clk.Add(5 * time.Second)
	require.NoError(t, ctrl.SetChargepointOfferedCurrent(16))

	clk.Add(5 * time.Second)
	require.NoError(t, ctrl.SetChargepointOfferedCurrent(10))

	clk.Add(10 * time.Second)
	awaitDeferred(t, done)

	// The deadline must send the user's latest intent, not the superseded 16.
	clientMock.AssertNotCalled(t, "UpdateDynamicCurrent", "test-charger", float64(16))
}

// A user stop holds against a value carrying the last-sent current: only a start lifts it.
func TestController_OfferedCurrentChannel_SameCurrentDisplacesAPendingStop(t *testing.T) {
	clk := clock.Mock(time.Date(2026, time.September, 20, 1, 0, 0, 0, time.UTC))
	t.Cleanup(clock.Restore)

	done := make(chan struct{}, 1)

	lastSent, lastSentAt := 0, time.Time{}

	cacheMock := mockedcache.NewCache(t)
	cacheMock.On("MaxCurrent").Return(32, time.Time{})
	cacheMock.On("RequestedOfferedCurrent").Return(func() int { return lastSent }, func() time.Time { return lastSentAt })
	cacheMock.On("SetRequestedOfferedCurrent", mock.Anything, mock.AnythingOfType("time.Time")).
		Run(func(a mock.Arguments) { lastSent, lastSentAt = a.Int(0), clk.Now() }).Return(true)
	cacheMock.On("WaitForOfferedCurrent", 10, mock.Anything).Return(true).Once()

	clientMock := mockapi.NewClient(t)
	clientMock.On("UpdateDynamicCurrent", "test-charger", float64(10)).Return(nil).Once()
	clientMock.On("StopCharging", "test-charger").Return(nil).Run(signal(done)).Once()

	ctrl := newTestController(t, nil, cacheMock, clientMock, mockeddb.NewChargingSessionStorage(t), pacedConfig())

	require.NoError(t, ctrl.SetChargepointOfferedCurrent(10))

	clk.Add(5 * time.Second)
	require.NoError(t, ctrl.StopChargepointCharging())

	clk.Add(5 * time.Second)
	require.NoError(t, ctrl.SetChargepointOfferedCurrent(10))

	clk.Add(10 * time.Second)
	awaitDeferred(t, done)

	clientMock.AssertNumberOfCalls(t, "StopCharging", 1)
	clientMock.AssertNumberOfCalls(t, "UpdateDynamicCurrent", 1)
}

func TestController_SetChargepointPhaseMode(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name          string
		mode          types.PhaseMode
		cachedMode    int
		chargerState  chargepoint.State
		expectedEasee int
		expectNoCall  bool
		expectRecord  bool
		wantErr       bool
	}{
		{
			name:          "single phase locks the charger to one phase",
			mode:          types.PhaseModeNL1,
			cachedMode:    2,
			chargerState:  chargepoint.StateReadyToCharge,
			expectedEasee: 1,
		},
		{
			name:          "three phase maps to auto, so an EV that cannot go 1->3 is not stranded",
			mode:          types.PhaseModeNL1L2L3,
			cachedMode:    1,
			chargerState:  chargepoint.StateReadyToCharge,
			expectedEasee: 2,
		},
		{
			name:         "already in the target mode, no API call and no session interruption",
			mode:         types.PhaseModeNL1,
			cachedMode:   1,
			expectNoCall: true,
			expectRecord: true,
		},
		{
			name: "another leg is the same Easee mode 1, so it is recorded rather than dropped",
			// Easee mode 1 means "one phase", not a chosen leg: without recording the request
			// the report that follows republishes the old leg and the UI reverts the choice.
			mode:         types.PhaseModeNL2,
			cachedMode:   1,
			expectNoCall: true,
			expectRecord: true,
		},
		{
			name:         "auto is already the target, and no leg observation is pending",
			mode:         types.PhaseModeNL1L2L3,
			cachedMode:   2,
			expectRecord: true,
			expectNoCall: true,
		},
		{
			name:       "mode outside the grid's capabilities",
			mode:       types.PhaseModeL1L2,
			cachedMode: 2,
			wantErr:    true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			managerMock := mockedsignalr.NewManager(t)
			managerMock.On("Connected", "test-charger").Return(true, signalr.DisconnectionReason(""))

			cacheMock := mockedcache.NewCache(t)
			cacheMock.On("GridType").Return(types.GridTypeTN, time.Time{})
			cacheMock.On("Phases").Return(3, time.Time{})

			clientMock := mockapi.NewClient(t)

			if !tt.wantErr {
				cacheMock.On("PhaseMode").Return(tt.cachedMode, time.Time{})
			}

			if tt.expectRecord {
				// No live observation of the leg in use, so the request is free to stand in.
				cacheMock.On("OutputPhaseType").Return(types.PhaseMode(""), time.Time{})
				cacheMock.On("RequestedPhaseMode").Return(types.PhaseMode(""), time.Time{})
				cacheMock.On("SetRequestedPhaseMode", tt.mode, mock.AnythingOfType("time.Time")).Return(true)
			}

			if !tt.wantErr && !tt.expectNoCall {
				cacheMock.On("OutputPhaseType").Return(types.PhaseMode(""), time.Time{})
				cacheMock.On("RequestedPhaseMode").Return(types.PhaseMode(""), time.Time{})
				cacheMock.On("SetRequestedPhaseMode", tt.mode, mock.AnythingOfType("time.Time")).Return(true)
				cacheMock.On("SetPhaseMode", tt.expectedEasee, time.Time{}).Return(true).Once()
				clientMock.On("SetPhaseMode", "test-charger", tt.expectedEasee).Return(nil).Once()
				cacheMock.On("TotalPower").Return(float64(0), time.Time{})
				cacheMock.On("ChargerState").Return(tt.chargerState, time.Time{})
			}

			ctrl := newTestController(t, managerMock, cacheMock, clientMock, mockeddb.NewChargingSessionStorage(t), nil)

			err := ctrl.SetChargepointPhaseMode(tt.mode)
			if tt.wantErr {
				assert.Error(t, err)

				return
			}

			assert.NoError(t, err)

			if tt.expectNoCall {
				clientMock.AssertNotCalled(t, "SetPhaseMode", mock.Anything, mock.Anything)
			}

			if tt.expectNoCall && !tt.expectRecord {
				cacheMock.AssertNotCalled(t, "SetRequestedPhaseMode", mock.Anything, mock.Anything)
			}
		})
	}
}

// Resuming needs a current to resume at. With both cached values empty - the adapter
// restarted mid-session and the state observation landed before the current ones - the
// session must not be "resumed" at 0A, which reads as success while the charger stays paused.
func TestController_SetChargepointPhaseMode_FailsWhenNoResumeCurrentIsKnown(t *testing.T) {
	t.Parallel()

	managerMock := mockedsignalr.NewManager(t)
	managerMock.On("Connected", "test-charger").Return(true, signalr.DisconnectionReason(""))

	cacheMock := mockedcache.NewCache(t)
	cacheMock.On("GridType").Return(types.GridTypeTN, time.Time{})
	cacheMock.On("Phases").Return(3, time.Time{})
	cacheMock.On("PhaseMode").Return(2, time.Time{})
	cacheMock.On("OutputPhaseType").Return(types.PhaseMode(""), time.Time{})
	cacheMock.On("RequestedPhaseMode").Return(types.PhaseMode(""), time.Time{})
	cacheMock.On("SetRequestedPhaseMode", types.PhaseModeNL1, mock.AnythingOfType("time.Time")).Return(true)
	cacheMock.On("SetPhaseMode", 1, time.Time{}).Return(true).Once()
	cacheMock.On("TotalPower").Return(3000.0, time.Time{})
	cacheMock.On("ChargerState").Return(chargepoint.StateCharging, time.Time{})
	cacheMock.On("MaxCurrent").Return(0, time.Time{})
	cacheMock.On("RequestedOfferedCurrent").Return(0, time.Time{})
	cacheMock.On("OfferedCurrent").Return(0, time.Time{})

	clientMock := mockapi.NewClient(t)
	clientMock.On("SetPhaseMode", "test-charger", 1).Return(nil).Once()

	ctrl := newTestController(t, managerMock, cacheMock, clientMock, mockeddb.NewChargingSessionStorage(t), nil)

	assert.Error(t, ctrl.SetChargepointPhaseMode(types.PhaseModeNL1))
	clientMock.AssertNotCalled(t, "StopCharging", "test-charger")
	clientMock.AssertNotCalled(t, "UpdateDynamicCurrent", mock.Anything, mock.Anything)
}

// outputPhase survives as a stale echo of the previous session, so a mode we just
// requested has to win until the charger reports a newer one.
func TestController_ChargepointPhaseModeReport_PrefersRequestedMode(t *testing.T) {
	t.Parallel()

	managerMock := mockedsignalr.NewManager(t)
	managerMock.On("Connected", "test-charger").Return(true, signalr.DisconnectionReason(""))

	cacheMock := mockedcache.NewCache(t)
	cacheMock.On("OutputPhaseType").Return(types.PhaseModeNL3, time.Now().Add(-time.Hour))
	cacheMock.On("RequestedPhaseMode").Return(types.PhaseModeNL1L2L3, time.Now())
	cacheMock.On("PhaseMode").Return(2, time.Time{})

	ctrl := newTestController(t, managerMock, cacheMock, mockapi.NewClient(t), mockeddb.NewChargingSessionStorage(t), nil)

	mode, err := ctrl.ChargepointPhaseModeReport()
	assert.NoError(t, err)
	assert.Equal(t, types.PhaseModeNL1L2L3, mode)
}

// Once the charger reports an output phase of its own, that observation is the truth.
func TestController_ChargepointPhaseModeReport_OutputPhaseWinsWhenNewer(t *testing.T) {
	t.Parallel()

	managerMock := mockedsignalr.NewManager(t)
	managerMock.On("Connected", "test-charger").Return(true, signalr.DisconnectionReason(""))

	cacheMock := mockedcache.NewCache(t)
	cacheMock.On("OutputPhaseType").Return(types.PhaseModeNL3, time.Now())
	cacheMock.On("RequestedPhaseMode").Return(types.PhaseModeNL1L2L3, time.Now().Add(-time.Hour))
	cacheMock.On("PhaseMode").Return(2, time.Now().Add(-time.Hour))

	ctrl := newTestController(t, managerMock, cacheMock, mockapi.NewClient(t), mockeddb.NewChargingSessionStorage(t), nil)

	mode, err := ctrl.ChargepointPhaseModeReport()
	assert.NoError(t, err)
	assert.Equal(t, types.PhaseModeNL3, mode)
}

// Nothing ever clears a requested mode, so an internal phase mode changed elsewhere - in the
// Easee app - has to void it, or the adapter keeps publishing a leg the charger left behind.
// The charger also echoes back the mode we just set, always newer than the request, and that
// confirmation must not be mistaken for such a change.
func TestController_ChargepointPhaseModeReport_RequestedModeVsInternalMode(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name     string
		internal int
		want     types.PhaseMode
	}{
		{name: "external change voids the request", internal: 2, want: types.PhaseModeNL3},
		{name: "our own echo keeps it", internal: 1, want: types.PhaseModeNL1},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			managerMock := mockedsignalr.NewManager(t)
			managerMock.On("Connected", "test-charger").Return(true, signalr.DisconnectionReason(""))

			cacheMock := mockedcache.NewCache(t)
			cacheMock.On("OutputPhaseType").Return(types.PhaseModeNL3, time.Now().Add(-time.Hour))
			cacheMock.On("RequestedPhaseMode").Return(types.PhaseModeNL1, time.Now().Add(-30*time.Minute))
			cacheMock.On("PhaseMode").Return(tt.internal, time.Now())
			cacheMock.On("GridType").Return(types.GridTypeTN, time.Time{})
			cacheMock.On("Phases").Return(3, time.Time{})

			ctrl := newTestController(t, managerMock, cacheMock, mockapi.NewClient(t), mockeddb.NewChargingSessionStorage(t), nil)

			mode, err := ctrl.ChargepointPhaseModeReport()
			assert.NoError(t, err)
			assert.Equal(t, tt.want, mode)
		})
	}
}

// Nothing ever clears outputPhase either, so an internal mode changed elsewhere while the
// charger sits idle has to void the leg of the previous session - observation 38 now triggers
// a report, so a stale leg would be actively republished rather than merely served on request.
func TestController_ChargepointPhaseModeReport_VoidsStaleOutputPhase(t *testing.T) {
	t.Parallel()

	managerMock := mockedsignalr.NewManager(t)
	managerMock.On("Connected", "test-charger").Return(true, signalr.DisconnectionReason(""))

	cacheMock := mockedcache.NewCache(t)
	cacheMock.On("OutputPhaseType").Return(types.PhaseModeNL1, time.Now().Add(-time.Hour))
	cacheMock.On("RequestedPhaseMode").Return(types.PhaseMode(""), time.Time{})
	cacheMock.On("PhaseMode").Return(3, time.Now())
	cacheMock.On("GridType").Return(types.GridTypeTN, time.Time{})
	cacheMock.On("Phases").Return(3, time.Time{})
	cacheMock.On("TotalPower").Return(float64(0), time.Time{})
	cacheMock.On("ChargerState").Return(chargepoint.StateReadyToCharge, time.Now())

	clientMock := mockapi.NewClient(t)
	clientMock.On("ChargerConfig", "test-charger").
		Return(&model.ChargerConfig{DetectedPowerGridType: model.GridTypeTN3Phase, PhaseMode: 3}, nil)
	clientMock.On("ChargerSiteInfo", "test-charger").Return(&model.ChargerSiteInfo{RatedCurrent: 32}, nil)

	ctrl := newTestController(t, managerMock, cacheMock, clientMock, mockeddb.NewChargingSessionStorage(t), nil)

	mode, err := ctrl.ChargepointPhaseModeReport()
	assert.NoError(t, err)
	assert.Equal(t, types.PhaseModeNL1L2L3, mode)
}

// After a restart the cache holds no output phase, so the report falls back to the cloud
// config. In single mode that used to mean modes[0] (NL1) while the inclusion report already
// advertised the persisted phase, leaving the guard with a mode outside sup_phase_modes.
func TestController_ChargepointPhaseModeReport_UsesPersistedPhaseAfterRestart(t *testing.T) {
	t.Parallel()

	managerMock := mockedsignalr.NewManager(t)
	managerMock.On("Connected", "test-charger").Return(true, signalr.DisconnectionReason(""))

	cacheMock := mockedcache.NewCache(t)
	cacheMock.On("OutputPhaseType").Return(types.PhaseMode(""), time.Time{})
	cacheMock.On("RequestedPhaseMode").Return(types.PhaseMode(""), time.Time{})

	clientMock := mockapi.NewClient(t)
	clientMock.On("ChargerConfig", "test-charger").
		Return(&model.ChargerConfig{DetectedPowerGridType: model.GridTypeTN3Phase, PhaseMode: 1}, nil)
	clientMock.On("ChargerSiteInfo", "test-charger").Return(&model.ChargerSiteInfo{RatedCurrent: 32}, nil)

	ctrl := newTestController(t, managerMock, cacheMock, clientMock, mockeddb.NewChargingSessionStorage(t), nil, types.PhaseModeNL3)

	mode, err := ctrl.ChargepointPhaseModeReport()
	assert.NoError(t, err)
	assert.Equal(t, types.PhaseModeNL3, mode)
}

// The charger applies a new phase mode only at a session boundary, so a mode changed mid-session
// must not pre-empt the leg the charger is actually drawing on.
func TestController_ChargepointPhaseModeReport_KeepsLiveOutputPhaseWhileCharging(t *testing.T) {
	t.Parallel()

	managerMock := mockedsignalr.NewManager(t)
	managerMock.On("Connected", "test-charger").Return(true, signalr.DisconnectionReason(""))

	cacheMock := mockedcache.NewCache(t)
	cacheMock.On("OutputPhaseType").Return(types.PhaseModeNL1, time.Now().Add(-time.Hour))
	cacheMock.On("RequestedPhaseMode").Return(types.PhaseMode(""), time.Time{})
	cacheMock.On("PhaseMode").Return(3, time.Now())
	cacheMock.On("GridType").Return(types.GridTypeTN, time.Time{})
	cacheMock.On("Phases").Return(3, time.Time{})
	cacheMock.On("TotalPower").Return(float64(7000), time.Now())
	cacheMock.On("ChargerState").Return(chargepoint.StateCharging, time.Time{})

	ctrl := newTestController(t, managerMock, cacheMock, mockapi.NewClient(t), mockeddb.NewChargingSessionStorage(t), nil)

	mode, err := ctrl.ChargepointPhaseModeReport()
	assert.NoError(t, err)
	assert.Equal(t, types.PhaseModeNL1, mode)
}

// A no-op request must not stamp the cache: doing so would outrank a live outputPhase
// observation and report a leg the charger is not actually on.
func TestController_SetChargepointPhaseMode_NoOpDoesNotMaskOutputPhase(t *testing.T) {
	t.Parallel()

	managerMock := mockedsignalr.NewManager(t)
	managerMock.On("Connected", "test-charger").Return(true, signalr.DisconnectionReason(""))

	cacheMock := mockedcache.NewCache(t)
	cacheMock.On("GridType").Return(types.GridTypeTN, time.Time{})
	cacheMock.On("Phases").Return(3, time.Time{})
	// Already locked to a single phase, so asking for another leg changes nothing.
	cacheMock.On("PhaseMode").Return(1, time.Time{})
	// A live observation names the leg actually in use, and the charger - not the request -
	// picks it, so recording NL2 here would report a leg the charger is not on. Only a
	// charging charger is on a leg at all, which is what makes the observation live.
	cacheMock.On("OutputPhaseType").Return(types.PhaseModeNL1, time.Now())
	cacheMock.On("TotalPower").Return(7000.0, time.Time{})
	cacheMock.On("ChargerState").Return(chargepoint.StateCharging, time.Time{})
	// Nothing recorded, so there is no stale request for the live leg to have to outrank.
	cacheMock.On("RequestedPhaseMode").Return(types.PhaseMode(""), time.Time{})

	ctrl := newTestController(t, managerMock, cacheMock, mockapi.NewClient(t), mockeddb.NewChargingSessionStorage(t), nil)

	assert.NoError(t, ctrl.SetChargepointPhaseMode(types.PhaseModeNL2))
	cacheMock.AssertNotCalled(t, "SetRequestedPhaseMode", mock.Anything, mock.Anything)
}

// The charger is wired to L3 and an observation has already named that leg, but EG - reading a
// sup_phase_modes list published before the observation - asks for NL1. Recording the request
// made the forced report echo NL1, so EG saw reported == requested, learned nothing about the
// fixed phase, and re-proposed NL1 on every balance tick.
func TestController_SetChargepointPhaseMode_KnownLegIsNotMaskedByTheRequest(t *testing.T) {
	t.Parallel()

	managerMock := mockedsignalr.NewManager(t)
	managerMock.On("Connected", "test-charger").Return(true, signalr.DisconnectionReason(""))

	ended := time.Now().Add(-2 * time.Hour)

	cacheMock := mockedcache.NewCache(t)
	cacheMock.On("GridType").Return(types.GridTypeTN, time.Time{})
	cacheMock.On("Phases").Return(3, time.Time{})
	cacheMock.On("PhaseMode").Return(1, ended)
	cacheMock.On("OutputPhaseType").Return(types.PhaseModeNL3, ended)
	cacheMock.On("TotalPower").Return(0.0, time.Time{})
	cacheMock.On("ChargerState").Return(chargepoint.StateReadyToCharge, time.Time{})
	cacheMock.On("SetRequestedPhaseMode", types.PhaseModeNL3, mock.AnythingOfType("time.Time")).Return(true).Once()
	cacheMock.On("RequestedPhaseMode").Return(types.PhaseMode(""), time.Time{})

	ctrl := newTestController(t, managerMock, cacheMock, mockapi.NewClient(t), mockeddb.NewChargingSessionStorage(t), nil, types.PhaseModeNL3)

	assert.NoError(t, ctrl.SetChargepointPhaseMode(types.PhaseModeNL1))

	got, err := ctrl.ChargepointPhaseModeReport()
	assert.NoError(t, err)
	assert.Equal(t, types.PhaseModeNL3, got)
}

// While no observation has named a leg, the request is all the adapter knows, so the report
// still echoes it - otherwise the UI reverts the user's choice.
func TestController_SetChargepointPhaseMode_UnknownLegStillEchoesTheRequest(t *testing.T) {
	t.Parallel()

	managerMock := mockedsignalr.NewManager(t)
	managerMock.On("Connected", "test-charger").Return(true, signalr.DisconnectionReason(""))

	cacheMock := mockedcache.NewCache(t)
	cacheMock.On("GridType").Return(types.GridTypeTN, time.Time{})
	cacheMock.On("Phases").Return(3, time.Time{})
	cacheMock.On("PhaseMode").Return(1, time.Time{})
	cacheMock.On("OutputPhaseType").Return(types.PhaseMode(""), time.Time{})
	cacheMock.On("SetRequestedPhaseMode", types.PhaseModeNL1, mock.AnythingOfType("time.Time")).Return(true).Once()
	cacheMock.On("RequestedPhaseMode").Return(types.PhaseModeNL1, time.Now())

	ctrl := newTestController(t, managerMock, cacheMock, mockapi.NewClient(t), mockeddb.NewChargingSessionStorage(t), nil)

	assert.NoError(t, ctrl.SetChargepointPhaseMode(types.PhaseModeNL1))

	got, err := ctrl.ChargepointPhaseModeReport()
	assert.NoError(t, err)
	assert.Equal(t, types.PhaseModeNL1, got)
}

// Auto to single is the transition the hub drives whenever it balances phases, and the leg
// it lands on is the one the charger always uses. The forced report after the set has to
// name that leg, not echo the request the charger will never honour.
func TestController_SetChargepointPhaseMode_AutoToSingleReportsTheKnownLeg(t *testing.T) {
	t.Parallel()

	managerMock := mockedsignalr.NewManager(t)
	managerMock.On("Connected", "test-charger").Return(true, signalr.DisconnectionReason(""))

	ended := time.Now().Add(-2 * time.Hour)

	cacheMock := mockedcache.NewCache(t)
	cacheMock.On("GridType").Return(types.GridTypeTN, time.Time{})
	cacheMock.On("Phases").Return(3, time.Time{})
	cacheMock.On("PhaseMode").Return(model.EaseePhaseModeAuto, time.Time{})
	cacheMock.On("OutputPhaseType").Return(types.PhaseModeNL3, ended)
	cacheMock.On("TotalPower").Return(0.0, time.Time{})
	cacheMock.On("ChargerState").Return(chargepoint.StateReadyToCharge, time.Time{})
	cacheMock.On("SetRequestedPhaseMode", types.PhaseModeNL3, mock.AnythingOfType("time.Time")).Return(true).Once()
	cacheMock.On("RequestedPhaseMode").Return(types.PhaseMode(""), time.Time{})
	cacheMock.On("SetPhaseMode", 1, time.Time{}).Return(true).Once()

	clientMock := mockapi.NewClient(t)
	clientMock.On("SetPhaseMode", "test-charger", 1).Return(nil).Once()

	ctrl := newTestController(t, managerMock, cacheMock, clientMock, mockeddb.NewChargingSessionStorage(t), nil, types.PhaseModeNL3)

	assert.NoError(t, ctrl.SetChargepointPhaseMode(types.PhaseModeNL1))

	got, err := ctrl.ChargepointPhaseModeReport()
	assert.NoError(t, err)
	assert.Equal(t, types.PhaseModeNL3, got)
}

// A known leg says nothing about a three-phase request: dropping that record would leave
// the report on the old leg until the internal mode observation lands.
func TestController_SetChargepointPhaseMode_SingleToThreeStillRecordsTheRequest(t *testing.T) {
	t.Parallel()

	managerMock := mockedsignalr.NewManager(t)
	managerMock.On("Connected", "test-charger").Return(true, signalr.DisconnectionReason(""))

	ended := time.Now().Add(-2 * time.Hour)

	cacheMock := mockedcache.NewCache(t)
	cacheMock.On("GridType").Return(types.GridTypeTN, time.Time{})
	cacheMock.On("Phases").Return(3, time.Time{})
	cacheMock.On("PhaseMode").Return(1, time.Time{})
	cacheMock.On("OutputPhaseType").Return(types.PhaseModeNL3, ended)
	cacheMock.On("TotalPower").Return(0.0, time.Time{})
	cacheMock.On("ChargerState").Return(chargepoint.StateReadyToCharge, time.Time{})
	cacheMock.On("RequestedPhaseMode").Return(types.PhaseMode(""), time.Time{})
	cacheMock.On("SetRequestedPhaseMode", types.PhaseModeNL1L2L3, mock.AnythingOfType("time.Time")).Return(true).Once()
	cacheMock.On("SetPhaseMode", model.EaseePhaseModeAuto, time.Time{}).Return(true).Once()

	clientMock := mockapi.NewClient(t)
	clientMock.On("SetPhaseMode", "test-charger", model.EaseePhaseModeAuto).Return(nil).Once()

	ctrl := newTestController(t, managerMock, cacheMock, clientMock, mockeddb.NewChargingSessionStorage(t), nil, types.PhaseModeNL3)

	assert.NoError(t, ctrl.SetChargepointPhaseMode(types.PhaseModeNL1L2L3))
}

// The persisted leg outlives a topology change. A TN leg on what is now an IT grid is not a
// known leg, so a single-phase request there is still recorded.
func TestController_SetChargepointPhaseMode_LegFromAnotherGridIsIgnored(t *testing.T) {
	t.Parallel()

	managerMock := mockedsignalr.NewManager(t)
	managerMock.On("Connected", "test-charger").Return(true, signalr.DisconnectionReason(""))

	cacheMock := mockedcache.NewCache(t)
	cacheMock.On("GridType").Return(types.GridTypeIT, time.Time{})
	cacheMock.On("Phases").Return(3, time.Time{})
	cacheMock.On("PhaseMode").Return(1, time.Time{})
	cacheMock.On("OutputPhaseType").Return(types.PhaseMode(""), time.Time{})
	cacheMock.On("RequestedPhaseMode").Return(types.PhaseMode(""), time.Time{})
	cacheMock.On("SetRequestedPhaseMode", types.PhaseModeL1L2, mock.AnythingOfType("time.Time")).Return(true).Once()

	ctrl := newTestController(t, managerMock, cacheMock, mockapi.NewClient(t), mockeddb.NewChargingSessionStorage(t), nil, types.PhaseModeNL3)

	assert.NoError(t, ctrl.SetChargepointPhaseMode(types.PhaseModeL1L2))
}

// An auto session charges on three phases, so the cached leg is NL1L2L3 while the store still
// holds the wired one - persistOutputPhase ignores multi-phase observations. Skipping the record
// is not enough there: the cached mode is not stale while the internal mode is still auto, so it
// answers the forced report and the hub sees three phases instead of the leg it has to learn.
func TestController_SetChargepointPhaseMode_AutoThreePhaseCacheReportsTheKnownLeg(t *testing.T) {
	t.Parallel()

	observed := time.Now().Add(-2 * time.Hour)

	c := cache.NewCache("test-charger")
	c.SetInstallationParameters(types.GridTypeTN, 3, observed)
	c.SetPhaseMode(model.EaseePhaseModeAuto, observed)
	c.SetOutputPhaseType(types.PhaseModeNL1L2L3, observed.Add(time.Minute))

	clientMock := mockapi.NewClient(t)
	clientMock.On("SetPhaseMode", "test-charger", 1).Return(nil).Once()

	ctrl := newLiveCacheController(t, c, clientMock)

	assert.NoError(t, ctrl.SetChargepointPhaseMode(types.PhaseModeNL1))

	got, err := ctrl.ChargepointPhaseModeReport()
	assert.NoError(t, err)
	assert.Equal(t, types.PhaseModeNL3, got)
}

// The balancer alternates three-phase and single-phase ticks. The three-phase request it recorded
// outranks the output phase until the charger reports otherwise, and an idle charger reports
// nothing - so without replacing it the forced report answers the single-phase tick with NL1L2L3.
func TestController_SetChargepointPhaseMode_StaleThreePhaseRequestDoesNotMaskTheKnownLeg(t *testing.T) {
	t.Parallel()

	observed := time.Now().Add(-2 * time.Hour)

	c := cache.NewCache("test-charger")
	c.SetInstallationParameters(types.GridTypeTN, 3, observed)
	c.SetPhaseMode(1, observed)
	c.SetOutputPhaseType(types.PhaseModeNL3, observed)
	c.SetRequestedPhaseMode(types.PhaseModeNL1L2L3, observed.Add(time.Millisecond))

	ctrl := newLiveCacheController(t, c, mockapi.NewClient(t))

	assert.NoError(t, ctrl.SetChargepointPhaseMode(types.PhaseModeNL1))

	got, err := ctrl.ChargepointPhaseModeReport()
	assert.NoError(t, err)
	assert.Equal(t, types.PhaseModeNL3, got)
}

// A balance tick asking for three phases records its request stamped after the live leg, and
// the charger has not echoed Auto yet - so the single-phase request that follows lands on the
// no-op path. Skipping the record there left that three-phase request outranking the leg the
// charger is actually delivering on, which is the mask this PR exists to remove.
func TestController_SetChargepointPhaseMode_StaleRequestDoesNotOutrankTheLiveLeg(t *testing.T) {
	t.Parallel()

	observed := time.Now().Add(-2 * time.Hour)

	c := cache.NewCache("test-charger")
	c.SetInstallationParameters(types.GridTypeTN, 3, observed)
	c.SetPhaseMode(1, observed)
	c.SetTotalPower(3000.0, observed)
	c.SetOutputPhaseType(types.PhaseModeNL3, observed.Add(time.Minute))
	c.SetRequestedPhaseMode(types.PhaseModeNL1L2L3, observed.Add(2*time.Minute))

	ctrl := newLiveCacheController(t, c, mockapi.NewClient(t))

	assert.NoError(t, ctrl.SetChargepointPhaseMode(types.PhaseModeNL1))

	got, err := ctrl.ChargepointPhaseModeReport()
	assert.NoError(t, err)
	assert.Equal(t, types.PhaseModeNL3, got)
}

// The store lags the cache whenever its queued write failed or was dropped, so it can still name
// the previous leg while the charger is charging on a new one. Substituting the stored leg there
// would report one the charger is demonstrably not on, and the hub would learn it as the fixed phase.
func TestController_SetChargepointPhaseMode_LiveLegOutranksTheStoredOne(t *testing.T) {
	clk := clock.Mock(time.Date(2026, time.September, 20, 1, 0, 0, 0, time.UTC))
	t.Cleanup(clock.Restore)

	done := make(chan struct{}, 1)
	observed := clk.Now().Add(-2 * time.Hour)

	managerMock := mockedsignalr.NewManager(t)
	managerMock.On("Connected", "test-charger").Return(true, signalr.DisconnectionReason(""))
	managerMock.On("Resync", "test-charger").Maybe()

	cacheMock := mockedcache.NewCache(t)
	cacheMock.On("GridType").Return(types.GridTypeTN, time.Time{})
	cacheMock.On("Phases").Return(3, time.Time{})
	cacheMock.On("PhaseMode").Return(model.EaseePhaseModeAuto, observed)
	cacheMock.On("OutputPhaseType").Return(types.PhaseModeNL1, observed.Add(time.Minute))
	cacheMock.On("TotalPower").Return(3000.0, time.Time{})
	cacheMock.On("ChargerState").Return(chargepoint.StateCharging, time.Time{})
	cacheMock.On("RequestedPhaseMode").Return(types.PhaseMode(""), time.Time{})
	cacheMock.On("SetRequestedPhaseMode", types.PhaseModeNL1, mock.AnythingOfType("time.Time")).Return(true).Once()
	cacheMock.On("SetPhaseMode", 1, observed).Return(true).Once()
	cacheMock.On("RequestedOfferedCurrent").Return(16, time.Time{})
	cacheMock.On("MaxCurrent").Return(16, time.Time{})
	cacheMock.On("SetRequestedOfferedCurrent", 16, mock.AnythingOfType("time.Time")).Return(true).Once()
	cacheMock.On("WaitForOfferedCurrent", 16, mock.Anything).Return(true).Run(signal(done)).Once()

	clientMock := mockapi.NewClient(t)
	clientMock.On("SetPhaseMode", "test-charger", 1).Return(nil).Once()
	clientMock.On("StopCharging", "test-charger").Return(nil).Once()
	clientMock.On("UpdateDynamicCurrent", "test-charger", float64(16)).Return(nil).Once()

	ctrl := newTestController(t, managerMock, cacheMock, clientMock, mockeddb.NewChargingSessionStorage(t), pacedConfig(), types.PhaseModeNL3)

	require.NoError(t, ctrl.SetChargepointPhaseMode(types.PhaseModeNL1))

	clk.Add(20 * time.Second)
	awaitDeferred(t, done)
}

// An idle charger holds the leg of a finished session, and no internal mode change has
// happened since - so outputPhaseStale still calls it fresh. Dropping the request there left
// NL1 -> NL2 unrecorded, and the report republished NL1 until the next session started.
func TestController_SetChargepointPhaseMode_IdleChargerRecordsRequestOverStaleLeg(t *testing.T) {
	t.Parallel()

	managerMock := mockedsignalr.NewManager(t)
	managerMock.On("Connected", "test-charger").Return(true, signalr.DisconnectionReason(""))
	managerMock.On("Resync", "test-charger").Maybe()

	ended := time.Now().Add(-2 * time.Hour)

	cacheMock := mockedcache.NewCache(t)
	cacheMock.On("GridType").Return(types.GridTypeTN, time.Time{})
	cacheMock.On("Phases").Return(3, time.Time{})
	// Locked to a single phase, and the leg was cached when the session ended - nothing has
	// moved the internal mode since, so the staleness check alone keeps NL1.
	cacheMock.On("PhaseMode").Return(1, ended)
	cacheMock.On("OutputPhaseType").Return(types.PhaseModeNL1, ended)
	cacheMock.On("TotalPower").Return(0.0, time.Time{})
	cacheMock.On("ChargerState").Return(chargepoint.StateReadyToCharge, time.Time{})
	cacheMock.On("RequestedPhaseMode").Return(types.PhaseMode(""), time.Time{})
	cacheMock.On("SetRequestedPhaseMode", types.PhaseModeNL2, mock.AnythingOfType("time.Time")).Return(true).Once()

	ctrl := newTestController(t, managerMock, cacheMock, mockapi.NewClient(t), mockeddb.NewChargingSessionStorage(t), nil)

	assert.NoError(t, ctrl.SetChargepointPhaseMode(types.PhaseModeNL2))
}

// chargingCharger mocks a charging charger on a three-phase TN grid in auto mode, the state
// every bounce test starts from, with the three currents the resume can be read from.
func chargingCharger(t *testing.T, requested, offered, maxCurrent int) (*mockedsignalr.Manager, *mockedcache.Cache) {
	t.Helper()

	managerMock := mockedsignalr.NewManager(t)
	managerMock.On("Connected", "test-charger").Return(true, signalr.DisconnectionReason(""))
	managerMock.On("Resync", "test-charger").Maybe()

	cacheMock := mockedcache.NewCache(t)
	cacheMock.On("GridType").Return(types.GridTypeTN, time.Time{})
	cacheMock.On("Phases").Return(3, time.Time{})
	cacheMock.On("PhaseMode").Return(2, time.Time{})
	cacheMock.On("OutputPhaseType").Return(types.PhaseMode(""), time.Time{})
	cacheMock.On("RequestedPhaseMode").Return(types.PhaseMode(""), time.Time{})
	cacheMock.On("SetRequestedPhaseMode", types.PhaseModeNL1, mock.AnythingOfType("time.Time")).Return(true)
	cacheMock.On("SetPhaseMode", 1, time.Time{}).Return(true).Once()
	cacheMock.On("TotalPower").Return(3000.0, time.Time{})
	cacheMock.On("ChargerState").Return(chargepoint.StateCharging, time.Time{})
	cacheMock.On("MaxCurrent").Return(maxCurrent, time.Time{})
	cacheMock.On("RequestedOfferedCurrent").Return(requested, time.Time{})
	cacheMock.On("OfferedCurrent").Return(offered, time.Time{}).Maybe()

	return managerMock, cacheMock
}

// The defect from the customer log: the resume used to follow the pause 10 ms later and Easee
// ignored it, parking the charger at 0A while the adapter reported success. The pause opens
// the window, so the resume is stored and sent at the deadline; the command succeeds once
// the pause is accepted.
func TestController_SetChargepointPhaseMode_DefersTheResume(t *testing.T) {
	t0 := time.Date(2026, time.September, 20, 1, 0, 0, 0, time.UTC)
	clk := clock.Mock(t0)
	t.Cleanup(clock.Restore)

	done := make(chan struct{}, 1)

	managerMock, cacheMock := chargingCharger(t, 16, 0, 16)
	cacheMock.On("SetRequestedOfferedCurrent", 16, t0.Add(20*time.Second)).Return(true).Once()
	cacheMock.On("WaitForOfferedCurrent", 16, mock.Anything).Return(true).Run(signal(done)).Once()

	clientMock := mockapi.NewClient(t)
	clientMock.On("SetPhaseMode", "test-charger", 1).Return(nil).Once()
	clientMock.On("StopCharging", "test-charger").Return(nil).Once()
	clientMock.On("UpdateDynamicCurrent", "test-charger", float64(16)).Return(nil).Once()

	ctrl := newTestController(t, managerMock, cacheMock, clientMock, mockeddb.NewChargingSessionStorage(t), pacedConfig())

	require.NoError(t, ctrl.SetChargepointPhaseMode(types.PhaseModeNL1))
	clientMock.AssertCalled(t, "StopCharging", "test-charger")
	clientMock.AssertNotCalled(t, "UpdateDynamicCurrent", mock.Anything, mock.Anything)

	clk.Add(20 * time.Second)
	awaitDeferred(t, done)
	clientMock.AssertNumberOfCalls(t, "UpdateDynamicCurrent", 1)
	cacheMock.AssertCalled(t, "SetRequestedOfferedCurrent", 16, t0.Add(20*time.Second))
}

// Bouncing a session must put back the current that was running. Resuming through a
// non-slow start floored it to initial_charging_current, silently pushing a 6A slow session
// to 16A; and after an adapter restart only the charger's own observation still describes the
// session, so falling through to the user's maximum would raise it to 32A.
func TestController_SetChargepointPhaseMode_ResumesAtTheSessionCurrent(t *testing.T) {
	tests := []struct {
		name      string
		requested int
		offered   int
	}{
		{name: "the requested current", requested: 6},
		{name: "the charger's own current after a restart", offered: 6},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			clk := clock.Mock(time.Date(2026, time.September, 20, 1, 0, 0, 0, time.UTC))
			t.Cleanup(clock.Restore)

			done := make(chan struct{}, 1)

			managerMock, cacheMock := chargingCharger(t, tt.requested, tt.offered, 32)
			cacheMock.On("SetRequestedOfferedCurrent", 6, mock.AnythingOfType("time.Time")).Return(true).Once()
			cacheMock.On("WaitForOfferedCurrent", 6, mock.Anything).Return(true).Run(signal(done)).Once()

			clientMock := mockapi.NewClient(t)
			clientMock.On("SetPhaseMode", "test-charger", 1).Return(nil).Once()
			clientMock.On("StopCharging", "test-charger").Return(nil).Once()
			clientMock.On("UpdateDynamicCurrent", "test-charger", float64(6)).Return(nil).Once()

			cfg := pacedConfig()
			cfg.InitialChargingCurrent = 16

			ctrl := newTestController(t, managerMock, cacheMock, clientMock, mockeddb.NewChargingSessionStorage(t), cfg)

			require.NoError(t, ctrl.SetChargepointPhaseMode(types.PhaseModeNL1))

			clk.Add(20 * time.Second)
			awaitDeferred(t, done)
			clientMock.AssertCalled(t, "UpdateDynamicCurrent", "test-charger", float64(6))
			clientMock.AssertNotCalled(t, "UpdateDynamicCurrent", "test-charger", float64(16))
			clientMock.AssertNotCalled(t, "UpdateDynamicCurrent", "test-charger", float64(32))
		})
	}
}

// The command answered when the resume was stored, so whatever the deferred send meets -
// Easee refusing it, or the charger never echoing it back - can only be logged.
func TestController_SetChargepointPhaseMode_DeferredResumeOutcomesAreLogOnly(t *testing.T) {
	tests := []struct {
		name    string
		refused error
		echoed  bool
	}{
		{name: "refused", refused: errors.New("cloud rejected the resume")},
		{name: "unconfirmed", echoed: false},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			clk := clock.Mock(time.Date(2026, time.September, 20, 1, 0, 0, 0, time.UTC))
			t.Cleanup(clock.Restore)

			done := make(chan struct{}, 1)

			managerMock, cacheMock := chargingCharger(t, 16, 0, 16)

			clientMock := mockapi.NewClient(t)
			clientMock.On("SetPhaseMode", "test-charger", 1).Return(nil).Once()
			clientMock.On("StopCharging", "test-charger").Return(nil).Once()

			if tt.refused != nil {
				clientMock.On("UpdateDynamicCurrent", "test-charger", float64(16)).Return(tt.refused).Run(signal(done)).Once()
			} else {
				clientMock.On("UpdateDynamicCurrent", "test-charger", float64(16)).Return(nil).Once()
				cacheMock.On("SetRequestedOfferedCurrent", 16, mock.AnythingOfType("time.Time")).Return(true).Once()
				cacheMock.On("WaitForOfferedCurrent", 16, mock.Anything).Return(tt.echoed).Run(signal(done)).Once()
			}

			ctrl := newTestController(t, managerMock, cacheMock, clientMock, mockeddb.NewChargingSessionStorage(t), pacedConfig())

			require.NoError(t, ctrl.SetChargepointPhaseMode(types.PhaseModeNL1))

			clk.Add(20 * time.Second)
			awaitDeferred(t, done)
			clientMock.AssertNumberOfCalls(t, "UpdateDynamicCurrent", 1)
		})
	}
}

// The phase-lock re-send bounces from the observation path while another command may be bound, so a
// refused bounce half must not answer that command.
func TestController_SetChargepointPhaseMode_BounceAnswersNoBoundCommand(t *testing.T) {
	clk := clock.Mock(time.Date(2026, time.September, 20, 1, 0, 0, 0, time.UTC))
	t.Cleanup(clock.Restore)

	managerMock, cacheMock := chargingCharger(t, 16, 0, 16)

	clientMock := mockapi.NewClient(t)
	clientMock.On("SetPhaseMode", "test-charger", 1).Return(nil).Once()
	clientMock.On("StopCharging", "test-charger").Return(nil).Once()
	failed := make(chan struct{})
	clientMock.On("UpdateDynamicCurrent", "test-charger", float64(16)).Return(errors.New("cloud rejected the resume")).
		Run(func(mock.Arguments) { close(failed) }).Once()

	sessionStorage := mockeddb.NewChargingSessionStorage(t)
	keepUserStop(sessionStorage)

	published := make(chan *fimpgo.FimpMessage, 1)
	ctrl := easee.NewController(managerMock, clientMock, "test-charger", cacheMock,
		config.NewService(fakes.NewConfigStorage(t, pacedConfig(), config.Factory)), sessionStorage,
		func() types.PhaseMode { return "" },
		func(_ *fimpgo.Address, msg *fimpgo.FimpMessage) error { published <- msg; return nil })
	t.Cleanup(ctrl.Teardown)

	addr, err := fimpgo.NewAddressFromString("pt:j1/mt:cmd/rt:dev/rn:easee/ad:1/sv:chargepoint/ad:1")
	require.NoError(t, err)

	ctrl.Bind(&fimpgo.Message{
		Topic:   addr.Serialize(),
		Addr:    addr,
		Payload: fimpgo.NewIntMessage(chargepoint.CmdCurrentSessionSetCurrent, chargepoint.Chargepoint, 12, nil, nil, nil),
	})
	require.NoError(t, ctrl.SetChargepointPhaseMode(types.PhaseModeNL1))

	clk.Add(20 * time.Second)
	<-failed
	ctrl.Teardown()
	assert.Empty(t, published)
}

// Failing to pause changes nothing on the charger, so it stays a warning.
func TestController_SetChargepointPhaseMode_TolerateFailedPause(t *testing.T) {
	t.Parallel()

	managerMock := mockedsignalr.NewManager(t)
	managerMock.On("Connected", "test-charger").Return(true, signalr.DisconnectionReason(""))
	managerMock.On("Resync", "test-charger").Maybe()

	cacheMock := mockedcache.NewCache(t)
	cacheMock.On("GridType").Return(types.GridTypeTN, time.Time{})
	cacheMock.On("Phases").Return(3, time.Time{})
	cacheMock.On("PhaseMode").Return(2, time.Time{})
	cacheMock.On("OutputPhaseType").Return(types.PhaseMode(""), time.Time{})
	cacheMock.On("RequestedPhaseMode").Return(types.PhaseMode(""), time.Time{})
	cacheMock.On("SetRequestedPhaseMode", types.PhaseModeNL1, mock.AnythingOfType("time.Time")).Return(true)
	cacheMock.On("SetPhaseMode", 1, time.Time{}).Return(true).Once()
	cacheMock.On("TotalPower").Return(3000.0, time.Time{})
	cacheMock.On("ChargerState").Return(chargepoint.StateCharging, time.Time{})
	// Read before the pause is attempted, so it is consulted even when the pause fails.
	cacheMock.On("RequestedOfferedCurrent").Return(16, time.Time{})
	cacheMock.On("MaxCurrent").Return(32, time.Time{})

	clientMock := mockapi.NewClient(t)
	clientMock.On("SetPhaseMode", "test-charger", 1).Return(nil).Once()
	clientMock.On("StopCharging", "test-charger").Return(errors.New("too many requests")).Once()

	ctrl := newTestController(t, managerMock, cacheMock, clientMock, mockeddb.NewChargingSessionStorage(t), nil)

	assert.NoError(t, ctrl.SetChargepointPhaseMode(types.PhaseModeNL1))
}

func TestController_UpdateState(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name         string
		initialState *easee.State
		mockClient   func(c *mockapi.Client)
		wantState    *easee.State
		wantErr      bool
	}{
		{
			name:         "rated current above 32 is clamped to 32",
			initialState: &easee.State{},
			mockClient: func(c *mockapi.Client) {
				c.On("ChargerConfig", "test-charger").Return(&model.ChargerConfig{}, nil)
				c.On("ChargerSiteInfo", "test-charger").Return(&model.ChargerSiteInfo{RatedCurrent: 40}, nil)
			},
			wantState: &easee.State{SupportedMaxCurrent: 32},
		},
		{
			name:         "rated current below 32 is kept as-is",
			initialState: &easee.State{},
			mockClient: func(c *mockapi.Client) {
				c.On("ChargerConfig", "test-charger").Return(&model.ChargerConfig{}, nil)
				c.On("ChargerSiteInfo", "test-charger").Return(&model.ChargerSiteInfo{RatedCurrent: 20}, nil)
			},
			wantState: &easee.State{SupportedMaxCurrent: 20},
		},
		{
			name:         "rated current exactly 32 stays at 32",
			initialState: &easee.State{},
			mockClient: func(c *mockapi.Client) {
				c.On("ChargerConfig", "test-charger").Return(&model.ChargerConfig{}, nil)
				c.On("ChargerSiteInfo", "test-charger").Return(&model.ChargerSiteInfo{RatedCurrent: 32}, nil)
			},
			wantState: &easee.State{SupportedMaxCurrent: 32},
		},
		{
			name:         "site info error when state needs update returns error",
			initialState: &easee.State{},
			mockClient: func(c *mockapi.Client) {
				c.On("ChargerConfig", "test-charger").Return(&model.ChargerConfig{}, nil)
				c.On("ChargerSiteInfo", "test-charger").Return((*model.ChargerSiteInfo)(nil), errors.New("api error"))
			},
			wantErr: true,
		},
		{
			name:         "config error when state needs update returns error",
			initialState: &easee.State{},
			mockClient: func(c *mockapi.Client) {
				c.On("ChargerConfig", "test-charger").Return((*model.ChargerConfig)(nil), errors.New("api error"))
				c.On("ChargerSiteInfo", "test-charger").Return(&model.ChargerSiteInfo{RatedCurrent: 20}, nil)
			},
			wantErr: true,
		},
		{
			name:         "config error is ignored when state is already populated",
			initialState: &easee.State{SupportedMaxCurrent: 20, Phases: 3, GridType: "TN"},
			mockClient: func(c *mockapi.Client) {
				c.On("ChargerConfig", "test-charger").Return((*model.ChargerConfig)(nil), errors.New("api error"))
				c.On("ChargerSiteInfo", "test-charger").Return(&model.ChargerSiteInfo{RatedCurrent: 20}, nil)
			},
			wantState: &easee.State{SupportedMaxCurrent: 20, Phases: 3, GridType: "TN"},
		},
		{
			// #164: grid types 50/51/52 map to zero phases. Writing one deletes phases and
			// sup_phase_modes, so a restart during a wiring fault used to outlive the fault.
			name:         "a wiring fault keeps the stored topology",
			initialState: &easee.State{SupportedMaxCurrent: 20, Phases: 3, GridType: "TN", PhaseMode: 3},
			mockClient: func(c *mockapi.Client) {
				c.On("ChargerConfig", "test-charger").Return(&model.ChargerConfig{
					DetectedPowerGridType: model.GridTypeErrorTN400VNeutralOnWrongPin,
					PhaseMode:             1,
				}, nil)
				c.On("ChargerSiteInfo", "test-charger").Return(&model.ChargerSiteInfo{RatedCurrent: 20}, nil)
			},
			wantState: &easee.State{SupportedMaxCurrent: 20, Phases: 3, GridType: "TN", PhaseMode: 3},
		},
		{
			name:         "an undetected grid keeps the stored topology",
			initialState: &easee.State{SupportedMaxCurrent: 20, Phases: 1, GridType: "IT", PhaseMode: 1},
			mockClient: func(c *mockapi.Client) {
				c.On("ChargerConfig", "test-charger").Return(&model.ChargerConfig{
					DetectedPowerGridType: model.GridTypeErrorNoValidPowerGridFound,
				}, nil)
				c.On("ChargerSiteInfo", "test-charger").Return(&model.ChargerSiteInfo{RatedCurrent: 20}, nil)
			},
			wantState: &easee.State{SupportedMaxCurrent: 20, Phases: 1, GridType: "IT", PhaseMode: 1},
		},
		{
			name:         "a healthy reading still replaces the stored topology",
			initialState: &easee.State{SupportedMaxCurrent: 20, Phases: 1, GridType: "IT", PhaseMode: 1},
			mockClient: func(c *mockapi.Client) {
				c.On("ChargerConfig", "test-charger").Return(&model.ChargerConfig{
					DetectedPowerGridType: model.GridTypeTN3Phase,
					PhaseMode:             3,
				}, nil)
				c.On("ChargerSiteInfo", "test-charger").Return(&model.ChargerSiteInfo{RatedCurrent: 20}, nil)
			},
			wantState: &easee.State{SupportedMaxCurrent: 20, Phases: 3, GridType: "TN", PhaseMode: 3, DetectedGridType: model.GridTypeTN3Phase},
		},
	}

	for _, tt := range tests {
		tt := tt
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			clientMock := mockapi.NewClient(t)
			tt.mockClient(clientMock)

			ctrl := newTestController(t, nil, mockedcache.NewCache(t), clientMock, mockeddb.NewChargingSessionStorage(t), nil)

			err := ctrl.UpdateState("test-charger", tt.initialState)

			if tt.wantErr {
				assert.Error(t, err)
				return
			}

			assert.NoError(t, err)
			assert.Equal(t, tt.wantState, tt.initialState)
		})
	}
}

// logHook removes its hook at cleanup: logtest.NewLocal on the global logger would otherwise keep it for the
// whole package run.
func logHook(t *testing.T) *logtest.Hook {
	t.Helper()

	logger := log.StandardLogger()
	hooks := make(log.LevelHooks)

	for level, levelHooks := range logger.Hooks {
		hooks[level] = slices.Clone(levelHooks)
	}

	t.Cleanup(func() { logger.ReplaceHooks(hooks) })

	return logtest.NewLocal(logger)
}

func logged(hook *logtest.Hook, level log.Level, parts ...string) bool {
	for _, entry := range hook.AllEntries() {
		if entry.Level != level {
			continue
		}

		matched := true
		for _, part := range parts {
			matched = matched && strings.Contains(entry.Message, part)
		}

		if matched {
			return true
		}
	}

	return false
}

// A refresh that fails while the stored state still holds its data keeps the stored data, but
// the failure must be visible: the thing is then created from topology that may be stale.
func TestController_UpdateState_LogsARefreshFailureKeptAsStoredState(t *testing.T) {
	tests := []struct {
		name       string
		mockClient func(c *mockapi.Client)
		detected   model.GridType
	}{
		{
			name: "charger config",
			mockClient: func(c *mockapi.Client) {
				c.On("ChargerConfig", "test-charger").Return((*model.ChargerConfig)(nil), errors.New("config down"))
				c.On("ChargerSiteInfo", "test-charger").Return(&model.ChargerSiteInfo{RatedCurrent: 20}, nil)
			},
		},
		{
			name: "site info",
			mockClient: func(c *mockapi.Client) {
				c.On("ChargerConfig", "test-charger").Return(&model.ChargerConfig{DetectedPowerGridType: model.GridTypeTN3Phase, PhaseMode: 3}, nil)
				c.On("ChargerSiteInfo", "test-charger").Return((*model.ChargerSiteInfo)(nil), errors.New("site down"))
			},
			detected: model.GridTypeTN3Phase,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			hook := logHook(t)

			clientMock := mockapi.NewClient(t)
			tt.mockClient(clientMock)

			ctrl := newTestController(t, nil, mockedcache.NewCache(t), clientMock, mockeddb.NewChargingSessionStorage(t), nil)

			state := &easee.State{SupportedMaxCurrent: 20, Phases: 3, GridType: "TN", PhaseMode: 3}
			require.NoError(t, ctrl.UpdateState("test-charger", state))
			assert.Equal(t, &easee.State{SupportedMaxCurrent: 20, Phases: 3, GridType: "TN", PhaseMode: 3, DetectedGridType: tt.detected}, state)
			assert.True(t, logged(hook, log.WarnLevel, "test-charger", " down"), "the dropped refresh error is not logged")
		})
	}
}

func TestController_ChargepointCurrentSessionReport(t *testing.T) {
	t.Parallel()

	now := time.Date(2024, 1, 1, 10, 0, 0, 0, time.UTC)

	tests := []struct {
		name       string
		sessions   db.ChargingSessions
		energy     float64
		maxCurrent int
		offered    int
		wantReport *chargepoint.SessionReport
	}{
		{
			name:       "no session row still reports the cached offered current",
			sessions:   db.ChargingSessions{},
			energy:     1.5,
			maxCurrent: 32,
			offered:    10,
			wantReport: &chargepoint.SessionReport{SessionEnergy: 1.5, OfferedCurrent: 10},
		},
		{
			name: "active session includes offered current",
			sessions: db.ChargingSessions{
				{Start: now},
			},
			energy:     2.0,
			maxCurrent: 32,
			offered:    20,
			wantReport: &chargepoint.SessionReport{
				SessionEnergy:  2.0,
				StartedAt:      now,
				OfferedCurrent: 20,
			},
		},
		{
			name: "active session clamps offered current to maxCurrent",
			sessions: db.ChargingSessions{
				{Start: now},
			},
			energy:     2.0,
			maxCurrent: 16,
			offered:    20,
			wantReport: &chargepoint.SessionReport{
				SessionEnergy:  2.0,
				StartedAt:      now,
				OfferedCurrent: 16,
			},
		},
		{
			name: "closed session row still reports the cached offered current",
			sessions: db.ChargingSessions{
				{Start: now, Stop: now.Add(time.Hour), Energy: 5},
			},
			energy:     5.0,
			maxCurrent: 32,
			offered:    10,
			wantReport: &chargepoint.SessionReport{
				SessionEnergy:  5.0,
				StartedAt:      now,
				FinishedAt:     now.Add(time.Hour),
				OfferedCurrent: 10,
			},
		},
		{
			name:       "charger genuinely offering nothing reports zero",
			sessions:   db.ChargingSessions{},
			energy:     0,
			maxCurrent: 32,
			offered:    0,
			wantReport: &chargepoint.SessionReport{},
		},
		{
			name: "previous session energy is included",
			sessions: db.ChargingSessions{
				{Start: now},
				{Start: now.Add(-2 * time.Hour), Stop: now.Add(-time.Hour), Energy: 7},
			},
			energy:     2.0,
			maxCurrent: 32,
			offered:    16,
			wantReport: &chargepoint.SessionReport{
				SessionEnergy:         2.0,
				StartedAt:             now,
				OfferedCurrent:        16,
				PreviousSessionEnergy: 7,
			},
		},
	}

	for _, tt := range tests {
		tt := tt
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			cacheMock := mockedcache.NewCache(t)
			clientMock := mockapi.NewClient(t)
			managerMock := mockedsignalr.NewManager(t)
			sessionMock := mockeddb.NewChargingSessionStorage(t)

			managerMock.On("Connected", "test-charger").Return(true, signalr.DisconnectionReason(""))
			cacheMock.On("EnergySession").Return(tt.energy, time.Now())
			sessionMock.On("LatestSessionsByChargerID", "test-charger").Return(tt.sessions, nil)

			cacheMock.On("OfferedCurrent").Return(tt.offered, time.Now())
			cacheMock.On("MaxCurrent").Return(tt.maxCurrent, time.Now())

			ctrl := newTestController(t, managerMock, cacheMock, clientMock, sessionMock, nil)

			report, err := ctrl.ChargepointCurrentSessionReport()

			assert.NoError(t, err)
			assert.Equal(t, tt.wantReport, report)
		})
	}
}

// A grid with one settable mode has nothing to switch between: the command must not flip
// Easee's internal mode and bounce a session for a change nothing can observe.
func TestController_SetChargepointPhaseMode_SingleSettableModeIsNoOp(t *testing.T) {
	t.Parallel()

	managerMock := mockedsignalr.NewManager(t)
	managerMock.On("Connected", "test-charger").Return(true, signalr.DisconnectionReason(""))

	cacheMock := mockedcache.NewCache(t)
	cacheMock.On("GridType").Return(types.GridTypeTN, time.Time{})
	cacheMock.On("Phases").Return(1, time.Time{})

	clientMock := mockapi.NewClient(t)

	ctrl := newTestController(t, managerMock, cacheMock, clientMock, mockeddb.NewChargingSessionStorage(t), nil)

	assert.NoError(t, ctrl.SetChargepointPhaseMode(types.PhaseModeNL1))
	clientMock.AssertNotCalled(t, "SetPhaseMode", mock.Anything, mock.Anything)
	clientMock.AssertNotCalled(t, "StopCharging", mock.Anything)
	cacheMock.AssertNotCalled(t, "SetRequestedPhaseMode", mock.Anything, mock.Anything)
}

// Observation timestamps come from Easee's feed, so a hub clock behind it would let a live
// observation outrank a request just issued. The request is stamped in the observation clock
// instead - it is only ever compared against those - so it wins whatever the hub clock says.
func TestController_SetChargepointPhaseMode_OutranksObservationsUnderClockSkew(t *testing.T) {
	t.Parallel()

	outputPhaseSet := time.Now().Add(time.Hour)
	internalAt := outputPhaseSet.Add(-30 * time.Minute)

	managerMock := mockedsignalr.NewManager(t)
	managerMock.On("Connected", "test-charger").Return(true, signalr.DisconnectionReason(""))

	var requestedAt time.Time

	cacheMock := mockedcache.NewCache(t)
	cacheMock.On("GridType").Return(types.GridTypeTN, time.Time{})
	cacheMock.On("Phases").Return(3, time.Time{})
	cacheMock.On("PhaseMode").Return(2, internalAt)
	cacheMock.On("OutputPhaseType").Return(types.PhaseModeNL3, outputPhaseSet)
	cacheMock.On("RequestedPhaseMode").Return(types.PhaseMode(""), time.Time{}).Once()
	cacheMock.On("SetRequestedPhaseMode", types.PhaseModeNL1, mock.AnythingOfType("time.Time")).
		Run(func(args mock.Arguments) { requestedAt, _ = args.Get(1).(time.Time) }).Return(true)
	cacheMock.On("SetPhaseMode", 1, internalAt).Return(true).Once()
	cacheMock.On("TotalPower").Return(float64(0), time.Time{})
	cacheMock.On("ChargerState").Return(chargepoint.StateReadyToCharge, time.Time{})

	clientMock := mockapi.NewClient(t)
	clientMock.On("SetPhaseMode", "test-charger", 1).Return(nil).Once()

	ctrl := newTestController(t, managerMock, cacheMock, clientMock, mockeddb.NewChargingSessionStorage(t), nil)

	assert.NoError(t, ctrl.SetChargepointPhaseMode(types.PhaseModeNL1))
	assert.True(t, requestedAt.After(outputPhaseSet), "the request has to outrank the newest observation")

	cacheMock.On("RequestedPhaseMode").Return(types.PhaseModeNL1, requestedAt)

	mode, err := ctrl.ChargepointPhaseModeReport()
	assert.NoError(t, err)
	assert.Equal(t, types.PhaseModeNL1, mode)
}

// Auto is not pinned to a leg, and the setter maps a three-phase request onto it. Falling back to
// the first supported mode would answer that request with a single leg once the cache is empty.
func TestController_ChargepointPhaseModeReport_AutoFallbackPrefersMultiPhase(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name     string
		gridType model.GridType
		internal int
		want     types.PhaseMode
	}{
		{"auto on a 3-phase grid", model.GridTypeTN3Phase, model.EaseePhaseModeAuto, types.PhaseModeNL1L2L3},
		{"locked to a single phase", model.GridTypeTN3Phase, 1, types.PhaseModeNL1},
		{"auto on a 1-phase grid", model.GridTypeTN1Phase, model.EaseePhaseModeAuto, types.PhaseModeNL1},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			managerMock := mockedsignalr.NewManager(t)
			managerMock.On("Connected", "test-charger").Return(true, signalr.DisconnectionReason(""))

			cacheMock := mockedcache.NewCache(t)
			cacheMock.On("OutputPhaseType").Return(types.PhaseMode(""), time.Time{})
			cacheMock.On("RequestedPhaseMode").Return(types.PhaseMode(""), time.Time{})

			clientMock := mockapi.NewClient(t)
			clientMock.On("ChargerConfig", "test-charger").
				Return(&model.ChargerConfig{DetectedPowerGridType: tt.gridType, PhaseMode: tt.internal}, nil)
			clientMock.On("ChargerSiteInfo", "test-charger").Return(&model.ChargerSiteInfo{RatedCurrent: 32}, nil)

			ctrl := newTestController(t, managerMock, cacheMock, clientMock, mockeddb.NewChargingSessionStorage(t), nil)

			mode, err := ctrl.ChargepointPhaseModeReport()
			assert.NoError(t, err)
			assert.Equal(t, tt.want, mode)
		})
	}
}

// Some models leave the internal phase mode unset in the charger config while sup_phase_modes is
// still advertised from the grid alone, so the report must answer from that list, not fail.
func TestController_ChargepointPhaseModeReport_InternalModeUnset(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name      string
		gridType  model.GridType
		persisted types.PhaseMode
		want      types.PhaseMode
	}{
		{"TN 1-phase", model.GridTypeTN1Phase, "", types.PhaseModeNL1},
		// An unset mode reads as auto: a single leg would let energy guard load the other two.
		{"TN 3-phase, persisted leg", model.GridTypeTN3Phase, types.PhaseModeNL3, types.PhaseModeNL1L2L3},
		{"TN 3-phase, nothing persisted", model.GridTypeTN3Phase, "", types.PhaseModeNL1L2L3},
		{"IT 3-phase, persisted leg", model.GridTypeIT3Phase, types.PhaseModeL2L3, types.PhaseModeL1L2L3},
		{"grid not detected", model.GridTypeNotYetDetected, "", ""},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			managerMock := mockedsignalr.NewManager(t)
			managerMock.On("Connected", "test-charger").Return(true, signalr.DisconnectionReason(""))

			cacheMock := mockedcache.NewCache(t)
			cacheMock.On("OutputPhaseType").Return(types.PhaseMode(""), time.Time{})
			cacheMock.On("RequestedPhaseMode").Return(types.PhaseMode(""), time.Time{})

			clientMock := mockapi.NewClient(t)
			clientMock.On("ChargerConfig", "test-charger").
				Return(&model.ChargerConfig{DetectedPowerGridType: tt.gridType}, nil)
			clientMock.On("ChargerSiteInfo", "test-charger").Return(&model.ChargerSiteInfo{RatedCurrent: 32}, nil)

			ctrl := newTestController(t, managerMock, cacheMock, clientMock, mockeddb.NewChargingSessionStorage(t), nil, tt.persisted)

			mode, err := ctrl.ChargepointPhaseModeReport()
			assert.Equal(t, tt.want == "", err != nil, err)
			assert.Equal(t, tt.want, mode)

			var coded *router.Error
			if tt.want == "" && assert.ErrorAs(t, err, &coded) {
				assert.Equal(t, fimptype.ErrorCodeUnavailable, coded.Code)
				assert.NotContains(t, coded.Msg, "test-charger")
			}
		})
	}
}

// An idle charger answers every phase-mode report from the REST charger config, so a warning in
// the grid type mapping repeated a lasting wiring fault on every poll - every 30 s in the field.
func TestController_ChargepointPhaseModeReport_FaultyGridTypeDoesNotWarn(t *testing.T) {
	hook := logtest.NewLocal(log.StandardLogger())
	t.Cleanup(hook.Reset)

	managerMock := mockedsignalr.NewManager(t)
	managerMock.On("Connected", "test-charger").Return(true, signalr.DisconnectionReason(""))

	cacheMock := mockedcache.NewCache(t)
	cacheMock.On("OutputPhaseType").Return(types.PhaseMode(""), time.Time{})
	cacheMock.On("RequestedPhaseMode").Return(types.PhaseMode(""), time.Time{})

	clientMock := mockapi.NewClient(t)
	clientMock.On("ChargerConfig", "test-charger").
		Return(&model.ChargerConfig{DetectedPowerGridType: model.GridTypeWarningTN1PhaseNeutralOnPin3, PhaseMode: model.EaseePhaseModeAuto}, nil)
	clientMock.On("ChargerSiteInfo", "test-charger").Return(&model.ChargerSiteInfo{RatedCurrent: 32}, nil)

	ctrl := newTestController(t, managerMock, cacheMock, clientMock, mockeddb.NewChargingSessionStorage(t), nil)

	for range 3 {
		_, err := ctrl.ChargepointPhaseModeReport()
		require.NoError(t, err)
	}

	for _, entry := range hook.AllEntries() {
		assert.NotContains(t, strings.ToLower(entry.Message), "faulty grid type")
	}
}

// Observations carry Easee's clock while the seed is written by the hub, so seeding at
// time.Now() lets a hub running ahead of the server suppress the authoritative value in the
// cache's timestamp guard. The zero time keeps the optimistic echo without ever outranking
// an observation.
func TestController_SetParameter_SeedsCableLock(t *testing.T) {
	t.Parallel()

	clientMock := mockapi.NewClient(t)
	clientMock.On("SetCableAlwaysLocked", "test-charger", true).Return(nil).Once()

	cacheMock := mockedcache.NewCache(t)
	cacheMock.On("SeedCableAlwaysLocked", true).Once()

	ctrl := newTestController(t, mockedsignalr.NewManager(t), cacheMock, clientMock, mockeddb.NewChargingSessionStorage(t), nil)

	require.NoError(t, ctrl.SetParameter(&parameters.Parameter{
		ID:        model.CableAlwaysLockedParameter,
		ValueType: parameters.ValueTypeBool,
		Value:     json.RawMessage("true"),
	}))
}

// A paused charger can echo a resume well after current_wait_duration - the 3.1.4 beta saw 13s on
// a start the charger acted on - and waiting longer would hold the service lock that a stop or a
// lower current needs. A start Easee accepted therefore succeeds; the state report shows whether
// the charger resumed.
func TestController_StartChargepointCharging_UnconfirmedStartSucceeds(t *testing.T) {
	t.Parallel()

	cacheMock := mockedcache.NewCache(t)
	cacheMock.On("MaxCurrent").Return(16, time.Time{})
	cacheMock.On("RequestedOfferedCurrent").Return(0, time.Time{})
	cacheMock.On("SetRequestedOfferedCurrent", 16, mock.AnythingOfType("time.Time")).Return(true)
	// The charger did not echo the current back within current_wait_duration.
	cacheMock.On("WaitForOfferedCurrent", 16, 3*time.Second).Return(false).Once()

	clientMock := mockapi.NewClient(t)
	clientMock.On("UpdateDynamicCurrent", "test-charger", float64(16)).Return(nil).Once()

	cfg := &config.Config{PublicConfig: config.PublicConfig{CurrentWaitDuration: "3s", OfferedCurrentWaitTime: "20s"}}
	ctrl := newTestController(t, nil, cacheMock, clientMock, mockeddb.NewChargingSessionStorage(t), cfg)

	require.NoError(t, ctrl.StartChargepointCharging(&chargepoint.ChargingSettings{Mode: model.ChargingModeNormal}))
}

func TestController_StartChargepointCharging_UnconfirmedStartLogsTheClampedCurrent(t *testing.T) {
	hook := logtest.NewLocal(log.StandardLogger())
	t.Cleanup(hook.Reset)

	cacheMock := mockedcache.NewCache(t)
	cacheMock.On("SessionCharged").Return(false).Maybe()
	cacheMock.On("MaxCurrent").Return(10, time.Time{})
	cacheMock.On("RequestedOfferedCurrent").Return(7, time.Time{})
	cacheMock.On("SetRequestedOfferedCurrent", 10, mock.AnythingOfType("time.Time")).Return(true)
	cacheMock.On("WaitForOfferedCurrent", 10, 3*time.Second).Return(false).Once()

	clientMock := mockapi.NewClient(t)
	clientMock.On("UpdateDynamicCurrent", "test-charger", float64(10)).Return(nil).Once()

	cfg := &config.Config{PublicConfig: config.PublicConfig{CurrentWaitDuration: "3s", OfferedCurrentWaitTime: "20s"}}
	ctrl := newTestController(t, nil, cacheMock, clientMock, mockeddb.NewChargingSessionStorage(t), cfg)

	require.NoError(t, ctrl.StartChargepointCharging(&chargepoint.ChargingSettings{}))
	assert.Contains(t, hook.LastEntry().Message, "Start at 10A not echoed back")
}

// Issue 37: energy guard resumes a paused charger with a start without a mode, and the mode of
// the running session is in no observation, so the controller remembers a slow start until the
// cached current is cleared by the end of the session.
func TestController_StartChargepointCharging_StartWithoutModeKeepsASlowSession(t *testing.T) {
	clk := clock.Mock(time.Date(2026, time.November, 23, 1, 0, 0, 0, time.UTC))
	t.Cleanup(clock.Restore)

	requested := 0

	var requestedAt time.Time

	cacheMock := mockedcache.NewCache(t)
	cacheMock.On("SessionCharged").Return(false).Maybe()
	cacheMock.On("MaxCurrent").Return(32, time.Time{})
	cacheMock.On("RequestedOfferedCurrent").Return(func() (int, time.Time) { return requested, requestedAt })
	cacheMock.On("SetRequestedOfferedCurrent", mock.Anything, mock.AnythingOfType("time.Time")).Return(true)
	cacheMock.On("WaitForOfferedCurrent", mock.Anything, mock.Anything).Return(true)

	clientMock := mockapi.NewClient(t)
	clientMock.On("UpdateDynamicCurrent", "test-charger", mock.Anything).Return(nil)

	cfg := pacedConfig()
	cfg.SlowChargingCurrentInAmperes = 8
	ctrl := newTestController(t, nil, cacheMock, clientMock, mockeddb.NewChargingSessionStorage(t), cfg)

	for i, step := range []struct {
		name      string
		mode      string
		requested int
		want      float64
	}{
		{"slow start", model.ChargingModeSlow, 0, 8},
		{"resume of the slow session after a cut to 6A", "", 6, 6},
		{"first start of the next session", "", 0, 32},
		{"start without a mode before that session charged, 7A cached", "", 7, 16},
		{"slow start with a known current", model.ChargingModeSlow, 16, 8},
		{"normal start ends the slow session", model.ChargingModeNormal, 8, 16},
		{"start without a mode before the session charged, 9A cached", "", 9, 16},
		{"slow start again", model.ChargingModeSlow, 16, 8},
		{"the next session begins with a current, not a start", "set", 0, 7},
		{"start without a mode before that session charged", "", 7, 16},
	} {
		requested = step.requested

		// The end of a session clears the cached current at that time.
		if requested == 0 {
			requestedAt = clk.Now()
		}

		if step.mode == "set" {
			require.NoError(t, ctrl.SetChargepointOfferedCurrent(int(step.want)), step.name)
		} else {
			require.NoError(t, ctrl.StartChargepointCharging(&chargepoint.ChargingSettings{Mode: step.mode}), step.name)
		}

		clientMock.AssertNumberOfCalls(t, "UpdateDynamicCurrent", i+1)
		assert.Equal(t, step.want, clientMock.Calls[len(clientMock.Calls)-1].Arguments.Get(1), step.name)

		clk.Add(time.Minute)
	}
}

// Issue 53: a slow session is exempt from the initial current, not from the minimum.
func TestController_StartChargepointCharging_SlowResumeOfAKeptSubMinimumValueStartsAtTheMinimum(t *testing.T) {
	clk := clock.Mock(time.Date(2026, time.December, 3, 1, 0, 0, 0, time.UTC))
	t.Cleanup(clock.Restore)

	clientMock := mockapi.NewClient(t)
	clientMock.On("UpdateDynamicCurrent", "test-charger", mock.Anything).Return(nil).Twice()
	clientMock.On("StopCharging", "test-charger").Return(nil).Once()

	ctrl := newTestController(t, nil, sessionCache(t, 32, true), clientMock, mockeddb.NewChargingSessionStorage(t), pacedConfig())

	require.NoError(t, ctrl.StartChargepointCharging(&chargepoint.ChargingSettings{Mode: model.ChargingModeSlow}))
	clk.Add(20 * time.Second)
	require.NoError(t, ctrl.StopChargepointCharging())
	clk.Add(20 * time.Second)
	require.NoError(t, ctrl.SetChargepointOfferedCurrent(3))
	clk.Add(20 * time.Second)
	require.NoError(t, ctrl.StartChargepointCharging(&chargepoint.ChargingSettings{}))

	assert.Equal(t, float64(6), clientMock.Calls[len(clientMock.Calls)-1].Arguments.Get(1))
}

// The cached current is written when a command is sent, so while a slow start waits in the
// channel it still reads as unknown. A set_current in that time is not the first command of a
// new session and must not end the memory of the slow start.
func TestController_SetOfferedCurrent_KeepsAPendingSlowStart(t *testing.T) {
	clk := clock.Mock(time.Date(2026, time.November, 23, 1, 0, 0, 0, time.UTC))
	t.Cleanup(clock.Restore)

	requested := 0
	sent := make(chan struct{}, 4)

	cacheMock := mockedcache.NewCache(t)
	cacheMock.On("MaxCurrent").Return(32, time.Time{})
	cacheMock.On("RequestedOfferedCurrent").Return(func() (int, time.Time) { return requested, time.Time{} })
	cacheMock.On("SetRequestedOfferedCurrent", 7, mock.AnythingOfType("time.Time")).Return(true)
	cacheMock.On("WaitForOfferedCurrent", 7, mock.Anything).Return(true)

	clientMock := mockapi.NewClient(t)
	clientMock.On("StopCharging", "test-charger").Return(nil).Once()
	clientMock.On("UpdateDynamicCurrent", "test-charger", float64(7)).Return(nil).Run(signal(sent))

	cfg := pacedConfig()
	cfg.SlowChargingCurrentInAmperes = 8
	ctrl := newTestController(t, nil, cacheMock, clientMock, mockeddb.NewChargingSessionStorage(t), cfg)

	require.NoError(t, ctrl.StopChargepointCharging())

	clk.Add(5 * time.Second)
	require.NoError(t, ctrl.StartChargepointCharging(&chargepoint.ChargingSettings{Mode: model.ChargingModeSlow}))

	clk.Add(5 * time.Second)
	require.NoError(t, ctrl.SetChargepointOfferedCurrent(7))

	clk.Add(10 * time.Second)
	<-sent

	requested = 7

	clk.Add(time.Minute)
	require.NoError(t, ctrl.StartChargepointCharging(&chargepoint.ChargingSettings{}))
	clientMock.AssertNumberOfCalls(t, "UpdateDynamicCurrent", 2)
}

// The same while the slow start is being sent: it has left the channel, and the cached current
// is written only when Easee has answered.
func TestController_SetOfferedCurrent_KeepsASlowStartBeingSent(t *testing.T) {
	clk := clock.Mock(time.Date(2026, time.November, 23, 1, 0, 0, 0, time.UTC))
	t.Cleanup(clock.Restore)

	requested := 0
	sent := make(chan struct{}, 4)

	var ctrl easee.Controller

	cacheMock := mockedcache.NewCache(t)
	cacheMock.On("MaxCurrent").Return(32, time.Time{})
	cacheMock.On("RequestedOfferedCurrent").Return(func() (int, time.Time) { return requested, time.Time{} })
	cacheMock.On("SetRequestedOfferedCurrent", mock.Anything, mock.AnythingOfType("time.Time")).Return(true)
	cacheMock.On("WaitForOfferedCurrent", mock.Anything, mock.Anything).Return(true)

	clientMock := mockapi.NewClient(t)
	clientMock.On("StopCharging", "test-charger").Return(nil).Once()
	clientMock.On("UpdateDynamicCurrent", "test-charger", float64(8)).Return(nil).Once().
		Run(func(mock.Arguments) {
			assert.NoError(t, ctrl.SetChargepointOfferedCurrent(7))
			sent <- struct{}{}
		})
	clientMock.On("UpdateDynamicCurrent", "test-charger", float64(7)).Return(nil).Run(signal(sent))

	cfg := pacedConfig()
	cfg.SlowChargingCurrentInAmperes = 8
	ctrl = newTestController(t, nil, cacheMock, clientMock, mockeddb.NewChargingSessionStorage(t), cfg)

	require.NoError(t, ctrl.StopChargepointCharging())

	clk.Add(5 * time.Second)
	require.NoError(t, ctrl.StartChargepointCharging(&chargepoint.ChargingSettings{Mode: model.ChargingModeSlow}))

	clk.Add(15 * time.Second)
	<-sent

	clk.Add(20 * time.Second)
	<-sent

	requested = 7

	clk.Add(time.Minute)
	require.NoError(t, ctrl.StartChargepointCharging(&chargepoint.ChargingSettings{}))
	clientMock.AssertNumberOfCalls(t, "UpdateDynamicCurrent", 3)
}

// A start Easee refused started nothing, so it does not change the mode of the running session.
func TestController_StartChargepointCharging_FailedStartKeepsTheSessionMode(t *testing.T) {
	clk := clock.Mock(time.Date(2026, time.November, 23, 1, 0, 0, 0, time.UTC))
	t.Cleanup(clock.Restore)

	requested := 0

	cacheMock := mockedcache.NewCache(t)
	cacheMock.On("SessionCharged").Return(false).Maybe()
	cacheMock.On("MaxCurrent").Return(32, time.Time{})
	cacheMock.On("RequestedOfferedCurrent").Return(func() (int, time.Time) { return requested, time.Time{} })
	cacheMock.On("SetRequestedOfferedCurrent", 8, mock.AnythingOfType("time.Time")).Return(true)
	cacheMock.On("WaitForOfferedCurrent", 8, mock.Anything).Return(true)

	clientMock := mockapi.NewClient(t)
	clientMock.On("UpdateDynamicCurrent", "test-charger", float64(8)).Return(nil)
	clientMock.On("UpdateDynamicCurrent", "test-charger", float64(16)).Return(errors.New("easee refused")).Once()

	cfg := pacedConfig()
	cfg.SlowChargingCurrentInAmperes = 8
	ctrl := newTestController(t, nil, cacheMock, clientMock, mockeddb.NewChargingSessionStorage(t), cfg)

	require.NoError(t, ctrl.StartChargepointCharging(&chargepoint.ChargingSettings{Mode: model.ChargingModeSlow}))

	requested = 8

	clk.Add(time.Minute)
	require.Error(t, ctrl.StartChargepointCharging(&chargepoint.ChargingSettings{Mode: model.ChargingModeNormal}))

	clk.Add(time.Minute)
	require.NoError(t, ctrl.StartChargepointCharging(&chargepoint.ChargingSettings{}))
	clientMock.AssertNumberOfCalls(t, "UpdateDynamicCurrent", 3)
}

// A start the channel stores has to report success at once: the echo it would wait for
// cannot arrive before the deadline, and failing cmd.charge.start would leave the user
// re-pressing Start against a write that is already on its way.
func TestController_StartChargepointCharging_DeferredStartReportsSuccess(t *testing.T) {
	clk := clock.Mock(time.Date(2026, time.September, 20, 1, 0, 0, 0, time.UTC))
	t.Cleanup(clock.Restore)

	done := make(chan struct{}, 1)

	cacheMock := mockedcache.NewCache(t)
	cacheMock.On("MaxCurrent").Return(16, time.Time{})
	cacheMock.On("RequestedOfferedCurrent").Return(0, time.Time{})
	cacheMock.On("SetRequestedOfferedCurrent", mock.Anything, mock.AnythingOfType("time.Time")).Return(true)
	cacheMock.On("WaitForOfferedCurrent", 10, mock.Anything).Return(true).Once()
	cacheMock.On("WaitForOfferedCurrent", 16, mock.Anything).Return(true).Run(signal(done)).Once()

	clientMock := mockapi.NewClient(t)
	clientMock.On("UpdateDynamicCurrent", "test-charger", float64(10)).Return(nil).Once()
	clientMock.On("UpdateDynamicCurrent", "test-charger", float64(16)).Return(nil).Once()

	ctrl := newTestController(t, nil, cacheMock, clientMock, mockeddb.NewChargingSessionStorage(t), pacedConfig())

	require.NoError(t, ctrl.SetChargepointOfferedCurrent(10))

	clk.Add(5 * time.Second)
	require.NoError(t, ctrl.StartChargepointCharging(&chargepoint.ChargingSettings{Mode: model.ChargingModeNormal}))
	cacheMock.AssertNotCalled(t, "WaitForOfferedCurrent", 16, mock.Anything)

	clk.Add(15 * time.Second)
	awaitDeferred(t, done)
	clientMock.AssertCalled(t, "UpdateDynamicCurrent", "test-charger", float64(16))
}

// Every report goes through the connection gate; a disconnected charger answers with the reason.
func TestController_Reports_RequireAConnectedCharger(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name string
		call func(c easee.Controller) error
	}{
		{"cable lock", func(c easee.Controller) error { _, err := c.ChargepointCableLockReport(); return err }},
		{"phase mode", func(c easee.Controller) error { _, err := c.ChargepointPhaseModeReport(); return err }},
		{"max current", func(c easee.Controller) error { _, err := c.ChargepointMaxCurrentReport(); return err }},
		{"session", func(c easee.Controller) error { _, err := c.ChargepointCurrentSessionReport(); return err }},
		{"alarm", func(c easee.Controller) error { _, err := c.AlarmReport("evt"); return err }},
		{"state", func(c easee.Controller) error { _, err := c.ChargepointStateReport(); return err }},
		{"meter", func(c easee.Controller) error { _, err := c.MeterReport(numericmeter.UnitW); return err }},
		{"extended meter", func(c easee.Controller) error { _, err := c.MeterExtendedReport(nil); return err }},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			managerMock := mockedsignalr.NewManager(t)
			managerMock.On("Connected", "test-charger").Return(false, signalr.DisconnectionReason("offline"))

			ctrl := newTestController(t, managerMock, mockedcache.NewCache(t), mockapi.NewClient(t), mockeddb.NewChargingSessionStorage(t), nil)

			err := tt.call(ctrl)
			require.Error(t, err)
			assert.Contains(t, err.Error(), "offline")
		})
	}
}

func TestController_ChargepointCableLockReport(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name        string
		locked      bool
		cable       int
		cableAt     time.Time
		wantCurrent *int
	}{
		{name: "unlocked reports zero", locked: false, cable: 32, cableAt: time.Now(), wantCurrent: new(int)},
		{name: "locked with an observed rating", locked: true, cable: 20, cableAt: time.Now(), wantCurrent: ptr(20)},
		{name: "locked with no rating observed", locked: true, cable: 20},
		{name: "locked with a negative rating", locked: true, cable: -1, cableAt: time.Now()},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			managerMock := mockedsignalr.NewManager(t)
			managerMock.On("Connected", "test-charger").Return(true, signalr.DisconnectionReason(""))

			cacheMock := mockedcache.NewCache(t)
			cacheMock.On("CableLocked").Return(tt.locked, time.Time{})
			cacheMock.On("CableCurrent").Return(tt.cable, tt.cableAt).Maybe()

			ctrl := newTestController(t, managerMock, cacheMock, mockapi.NewClient(t), mockeddb.NewChargingSessionStorage(t), nil)

			report, err := ctrl.ChargepointCableLockReport()
			require.NoError(t, err)
			assert.Equal(t, tt.locked, report.CableLock)
			assert.Equal(t, tt.wantCurrent, report.CableCurrent)
		})
	}
}

func ptr(v int) *int { return &v }

func TestController_MaxCurrent(t *testing.T) {
	t.Parallel()

	managerMock := mockedsignalr.NewManager(t)
	managerMock.On("Connected", "test-charger").Return(true, signalr.DisconnectionReason(""))

	cacheMock := mockedcache.NewCache(t)
	cacheMock.On("WaitForMaxCurrent", 20, mock.AnythingOfType("time.Duration")).Return(true).Once()
	cacheMock.On("MaxCurrent").Return(20, time.Time{})

	boom := errors.New("cloud down")

	clientMock := mockapi.NewClient(t)
	clientMock.On("UpdateMaxCurrent", "test-charger", float64(20)).Return(nil).Once()
	clientMock.On("UpdateMaxCurrent", "test-charger", float64(25)).Return(boom).Once()

	ctrl := newTestController(t, managerMock, cacheMock, clientMock, mockeddb.NewChargingSessionStorage(t), nil)

	require.NoError(t, ctrl.SetChargepointMaxCurrent(20))
	assert.ErrorIs(t, ctrl.SetChargepointMaxCurrent(25), boom)
	cacheMock.AssertNumberOfCalls(t, "WaitForMaxCurrent", 1)

	current, err := ctrl.ChargepointMaxCurrentReport()
	require.NoError(t, err)
	assert.Equal(t, 20, current)
}

func TestController_MaxCurrent_LogsAMissingEcho(t *testing.T) {
	hook := logHook(t)

	cacheMock := mockedcache.NewCache(t)
	cacheMock.On("WaitForMaxCurrent", 20, mock.AnythingOfType("time.Duration")).Return(false).Once()

	clientMock := mockapi.NewClient(t)
	clientMock.On("UpdateMaxCurrent", "test-charger", float64(20)).Return(nil).Once()

	ctrl := newTestController(t, nil, cacheMock, clientMock, mockeddb.NewChargingSessionStorage(t), nil)

	require.NoError(t, ctrl.SetChargepointMaxCurrent(20))
	assert.True(t, logged(hook, log.WarnLevel, "test-charger", "20A"), "the missing echo is not logged")
}

func TestController_SetChargepointOfferedCurrent_LogsAMissingEcho(t *testing.T) {
	hook := logHook(t)

	cacheMock := mockedcache.NewCache(t)
	cacheMock.On("MaxCurrent").Return(32, time.Time{})
	cacheMock.On("RequestedOfferedCurrent").Return(0, time.Time{})
	cacheMock.On("SetRequestedOfferedCurrent", 16, mock.AnythingOfType("time.Time")).Return(true)
	cacheMock.On("WaitForOfferedCurrent", 16, mock.AnythingOfType("time.Duration")).Return(false).Once()

	clientMock := mockapi.NewClient(t)
	clientMock.On("UpdateDynamicCurrent", "test-charger", float64(16)).Return(nil).Once()

	ctrl := newTestController(t, nil, cacheMock, clientMock, mockeddb.NewChargingSessionStorage(t), nil)

	require.NoError(t, ctrl.SetChargepointOfferedCurrent(16))
	assert.True(t, logged(hook, log.InfoLevel, "test-charger", "16A"), "the missing echo is not logged")
}

func TestController_SetChargepointOfferedCurrent_LogsTheClampedCurrentNotEchoed(t *testing.T) {
	hook := logHook(t)

	cacheMock := mockedcache.NewCache(t)
	cacheMock.On("MaxCurrent").Return(13, time.Time{}).Once()
	cacheMock.On("MaxCurrent").Return(16, time.Time{})
	cacheMock.On("RequestedOfferedCurrent").Return(0, time.Time{})
	cacheMock.On("SetRequestedOfferedCurrent", 13, mock.AnythingOfType("time.Time")).Return(true)
	cacheMock.On("WaitForOfferedCurrent", 13, mock.AnythingOfType("time.Duration")).Return(false).Once()

	clientMock := mockapi.NewClient(t)
	clientMock.On("UpdateDynamicCurrent", "test-charger", float64(13)).Return(nil).Once()

	ctrl := newTestController(t, nil, cacheMock, clientMock, mockeddb.NewChargingSessionStorage(t), nil)

	require.NoError(t, ctrl.SetChargepointOfferedCurrent(20))
	assert.True(t, logged(hook, log.InfoLevel, "Offered current 13A not echoed"), "the missing echo does not name the sent current")
}

func TestConnector_Ping_LogsTheFailure(t *testing.T) {
	hook := logHook(t)

	clientMock := mockapi.NewClient(t)
	clientMock.On("Ping").Return(errors.New("get token err: not logged in")).Once()

	connector := easee.NewConnector(mockedsignalr.NewManager(t), clientMock, "test-charger", nil, nil, nil, nil, nil)

	assert.Equal(t, adapter.PingResultFailed, connector.Ping().Status)
	assert.True(t, logged(hook, log.WarnLevel, "test-charger", "not logged in"), "the ping error is not logged")
}

func TestController_AlarmReport(t *testing.T) {
	t.Parallel()

	managerMock := mockedsignalr.NewManager(t)
	managerMock.On("Connected", "test-charger").Return(true, signalr.DisconnectionReason(""))

	cacheMock := mockedcache.NewCache(t)
	cacheMock.On("AlarmActive", "burglar").Return(true)
	cacheMock.On("AlarmActive", "smoke").Return(false)

	ctrl := newTestController(t, managerMock, cacheMock, mockapi.NewClient(t), mockeddb.NewChargingSessionStorage(t), nil)

	report, err := ctrl.AlarmReport("burglar")
	require.NoError(t, err)
	assert.Equal(t, &alarm.Report{Event: "burglar", Status: alarm.StatusActivate}, report)

	report, err = ctrl.AlarmReport("smoke")
	require.NoError(t, err)
	assert.Equal(t, &alarm.Report{Event: "smoke", Status: alarm.StatusDeactivate}, report)
}

func TestController_MeterReport(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name     string
		unit     numericmeter.Unit
		energyAt time.Time
		want     float64
		wantErr  string
	}{
		{name: "power", unit: numericmeter.UnitW, want: 2300},
		{name: "energy", unit: numericmeter.UnitKWh, energyAt: time.Now(), want: 12.5},
		{name: "energy never observed", unit: numericmeter.UnitKWh, wantErr: "energy value not updated"},
		{name: "unsupported unit", unit: numericmeter.UnitA, wantErr: "unsupported unit"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			managerMock := mockedsignalr.NewManager(t)
			managerMock.On("Connected", "test-charger").Return(true, signalr.DisconnectionReason(""))

			cacheMock := mockedcache.NewCache(t)
			cacheMock.On("TotalPower").Return(2300.0, time.Time{}).Maybe()
			cacheMock.On("LifetimeEnergy").Return(12.5, tt.energyAt).Maybe()

			ctrl := newTestController(t, managerMock, cacheMock, mockapi.NewClient(t), mockeddb.NewChargingSessionStorage(t), nil)

			got, err := ctrl.MeterReport(tt.unit)
			if tt.wantErr != "" {
				require.ErrorContains(t, err, tt.wantErr)

				return
			}

			require.NoError(t, err)
			assert.InDelta(t, tt.want, got, 0)
		})
	}
}

// Lifetime energy has no meaningful zero, so it is the one value left out until observed;
// unknown values are skipped rather than failing the report.
func TestController_MeterExtendedReport(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name     string
		energyAt time.Time
		want     numericmeter.ValuesReport
	}{
		{
			name:     "energy observed",
			energyAt: time.Now(),
			want:     numericmeter.ValuesReport{numericmeter.ValueCurrentPhase1: 10, numericmeter.ValuePowerImport: 2300, numericmeter.ValueEnergyImport: 12.5},
		},
		{
			name: "energy never observed",
			want: numericmeter.ValuesReport{numericmeter.ValueCurrentPhase1: 10, numericmeter.ValuePowerImport: 2300},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			managerMock := mockedsignalr.NewManager(t)
			managerMock.On("Connected", "test-charger").Return(true, signalr.DisconnectionReason(""))

			cacheMock := mockedcache.NewCache(t)
			cacheMock.On("Phase1Current").Return(10.0, time.Time{})
			cacheMock.On("TotalPower").Return(2300.0, time.Time{})
			cacheMock.On("LifetimeEnergy").Return(12.5, tt.energyAt)

			ctrl := newTestController(t, managerMock, cacheMock, mockapi.NewClient(t), mockeddb.NewChargingSessionStorage(t), nil)

			got, err := ctrl.MeterExtendedReport(numericmeter.Values{
				numericmeter.ValueCurrentPhase1, numericmeter.ValuePowerImport, numericmeter.ValueEnergyImport, numericmeter.Value("unknown"),
			})
			require.NoError(t, err)
			assert.Equal(t, tt.want, got)
		})
	}
}

func TestController_Parameters(t *testing.T) {
	t.Parallel()

	cacheMock := mockedcache.NewCache(t)
	cacheMock.On("CableAlwaysLocked").Return(true, time.Time{})

	ctrl := newTestController(t, nil, cacheMock, mockapi.NewClient(t), mockeddb.NewChargingSessionStorage(t), nil)

	specs, err := ctrl.GetParameterSpecifications()
	require.NoError(t, err)
	require.Len(t, specs, 1)
	assert.Equal(t, model.CableAlwaysLockedParameter, specs[0].ID)

	param, err := ctrl.GetParameter(model.CableAlwaysLockedParameter)
	require.NoError(t, err)
	assert.Equal(t, parameters.NewBoolParameter(model.CableAlwaysLockedParameter, true), param)

	_, err = ctrl.GetParameter("other")
	assert.ErrorContains(t, err, "parameter: other not supported")

	err = ctrl.SetParameter(parameters.NewBoolParameter("other", true))
	assert.ErrorContains(t, err, "parameter: other not supported")

	err = ctrl.SetParameter(parameters.NewStringParameter(model.CableAlwaysLockedParameter, "yes"))
	assert.Error(t, err, "a non-boolean value is rejected before anything is sent")
}

// The re-record on the no-op path stamps the known leg off the stale request it displaces, so it
// can sit ahead of both observations. A later three-phase request stamped off those observations
// alone would be dropped by the cache's monotonic guard, leaving the report on the single leg.
func TestController_SetChargepointPhaseMode_ThreePhaseOutranksTheReRecordedLeg(t *testing.T) {
	t.Parallel()

	observed := time.Now().Add(-2 * time.Hour)

	c := cache.NewCache("test-charger")
	c.SetInstallationParameters(types.GridTypeTN, 3, observed)
	c.SetPhaseMode(1, observed)
	c.SetTotalPower(3000.0, observed)
	c.SetOfferedCurrent(16, observed)
	c.SetOutputPhaseType(types.PhaseModeNL3, observed.Add(time.Minute))
	c.SetRequestedPhaseMode(types.PhaseModeNL1L2L3, observed.Add(2*time.Minute))

	clientMock := mockapi.NewClient(t)
	clientMock.On("SetPhaseMode", "test-charger", model.EaseePhaseModeAuto).Return(nil).Once()
	clientMock.On("StopCharging", "test-charger").Return(nil).Maybe()
	clientMock.On("StartCharging", "test-charger").Return(nil).Maybe()
	clientMock.On("UpdateDynamicCurrent", "test-charger", mock.Anything).Return(nil).Maybe()

	ctrl := newLiveCacheController(t, c, clientMock)

	assert.NoError(t, ctrl.SetChargepointPhaseMode(types.PhaseModeNL1))
	assert.NoError(t, ctrl.SetChargepointPhaseMode(types.PhaseModeNL1L2L3))

	got, err := ctrl.ChargepointPhaseModeReport()
	assert.NoError(t, err)
	assert.Equal(t, types.PhaseModeNL1L2L3, got)
}

// Field log, IT grid: energy guard answers a user's three-phase request within a second, before
// the charger echoes auto, so the cache still holds single phase when the second request arrives.
func TestController_SetChargepointPhaseMode_SendsTheNextModeBeforeTheFirstIsObserved(t *testing.T) {
	t.Parallel()

	observed := time.Now().Add(-2 * time.Hour)

	c := cache.NewCache("test-charger")
	c.SetInstallationParameters(types.GridTypeIT, 3, observed)
	c.SetPhaseMode(1, observed)

	clientMock := mockapi.NewClient(t)
	clientMock.On("SetPhaseMode", "test-charger", model.EaseePhaseModeAuto).Return(nil).Once()
	clientMock.On("SetPhaseMode", "test-charger", 1).Return(nil).Once()

	ctrl := newLiveCacheController(t, c, clientMock)

	require.NoError(t, ctrl.SetChargepointPhaseMode(types.PhaseModeL1L2L3))
	require.NoError(t, ctrl.SetChargepointPhaseMode(types.PhaseModeL3L1))
}

// The charger's next report must win over the mode just sent even when its clock is behind the
// hub's: here it went back to single phase, so a repeated three-phase request is sent again.
func TestController_SetChargepointPhaseMode_ANewerObservationReplacesTheSentMode(t *testing.T) {
	t.Parallel()

	observed := time.Now().Add(-2 * time.Hour)

	c := cache.NewCache("test-charger")
	c.SetInstallationParameters(types.GridTypeIT, 3, observed)
	c.SetPhaseMode(1, observed)

	clientMock := mockapi.NewClient(t)
	clientMock.On("SetPhaseMode", "test-charger", model.EaseePhaseModeAuto).Return(nil).Twice()

	ctrl := newLiveCacheController(t, c, clientMock)

	require.NoError(t, ctrl.SetChargepointPhaseMode(types.PhaseModeL1L2L3))
	require.True(t, c.SetPhaseMode(1, observed.Add(time.Minute)))
	require.NoError(t, ctrl.SetChargepointPhaseMode(types.PhaseModeL1L2L3))
}

func TestController_SetChargepointPhaseMode_RejectedSetCachesNothing(t *testing.T) {
	t.Parallel()

	observed := time.Now().Add(-2 * time.Hour)

	c := cache.NewCache("test-charger")
	c.SetInstallationParameters(types.GridTypeIT, 3, observed)
	c.SetPhaseMode(1, observed)

	clientMock := mockapi.NewClient(t)
	clientMock.On("SetPhaseMode", "test-charger", model.EaseePhaseModeAuto).Return(errors.New("rejected")).Once()

	ctrl := newLiveCacheController(t, c, clientMock)

	require.Error(t, ctrl.SetChargepointPhaseMode(types.PhaseModeL1L2L3))

	mode, _ := c.PhaseMode()
	requested, _ := c.RequestedPhaseMode()
	assert.Equal(t, 1, mode)
	assert.Empty(t, requested)
}

// phaseResyncController drives the live cache of an idle TN charger in auto, on the mocked clock.
// The manager expects no re-sync until the caller says so.
func phaseResyncController(t *testing.T, clientMock *mockapi.Client) (easee.Controller, cache.Cache, *mockedsignalr.Manager) {
	t.Helper()

	observed := clock.Now().Add(-2 * time.Hour)

	c := cache.NewCache("test-charger")
	c.SetInstallationParameters(types.GridTypeTN, 3, observed)
	c.SetPhaseMode(model.EaseePhaseModeAuto, observed)

	managerMock := mockedsignalr.NewManager(t)
	managerMock.On("Connected", "test-charger").Return(true, signalr.DisconnectionReason(""))

	storage := fakes.NewConfigStorage(t, &config.Config{}, config.Factory)
	ctrl := easee.NewController(managerMock, clientMock, "test-charger", c, config.NewService(storage),
		newSessionStorage(t), func() types.PhaseMode { return "" }, nil)
	t.Cleanup(ctrl.Teardown)

	return ctrl, c, managerMock
}

func TestController_SetChargepointPhaseMode_RejectedSetArmsNoResync(t *testing.T) {
	clk := clock.Mock(time.Date(2026, time.November, 17, 0, 0, 0, 0, time.UTC))
	t.Cleanup(clock.Restore)

	clientMock := mockapi.NewClient(t)
	clientMock.On("SetPhaseMode", "test-charger", 1).Return(errors.New("rejected")).Once()

	ctrl, _, managerMock := phaseResyncController(t, clientMock)

	require.Error(t, ctrl.SetChargepointPhaseMode(types.PhaseModeNL1))
	clk.Add(time.Minute)
	managerMock.AssertNotCalled(t, "Resync", mock.Anything)
}

// A bounce re-syncs from its own stop and resume. A re-sync armed at the phase send would run
// before a stop the window stored, and a replay beating the echo would put the old mode back.
func TestController_SetChargepointPhaseMode_StoredBounceArmsNoResyncBeforeItsStop(t *testing.T) {
	clk := clock.Mock(time.Date(2026, time.November, 17, 0, 0, 0, 0, time.UTC))
	t.Cleanup(clock.Restore)

	clientMock := mockapi.NewClient(t)
	clientMock.On("UpdateDynamicCurrent", "test-charger", float64(16)).Return(nil).Once()
	clientMock.On("SetPhaseMode", "test-charger", 1).Return(nil).Once()

	ctrl, c, managerMock := phaseResyncController(t, clientMock)
	c.SetTotalPower(3000.0, clk.Now())
	c.SetOfferedCurrent(16, clk.Now())

	// Opens the 30 s window, so the pause is stored until it closes.
	require.NoError(t, ctrl.SetChargepointOfferedCurrent(16))
	clk.Add(5 * time.Second)
	require.NoError(t, ctrl.SetChargepointPhaseMode(types.PhaseModeNL1))

	clk.Add(24 * time.Second)
	managerMock.AssertNotCalled(t, "Resync", mock.Anything)
}

// Phase sets are not paced: replacing the pending re-sync, a run of them would hold back the one a
// start or a stop armed past energy guard's wait.
func TestController_SetChargepointPhaseMode_KeepsAPendingResync(t *testing.T) {
	clk := clock.Mock(time.Date(2026, time.November, 17, 0, 0, 0, 0, time.UTC))
	t.Cleanup(clock.Restore)

	clientMock := mockapi.NewClient(t)
	clientMock.On("StopCharging", "test-charger").Return(nil).Once()
	clientMock.On("SetPhaseMode", "test-charger", 1).Return(nil).Once()

	ctrl, _, managerMock := phaseResyncController(t, clientMock)

	resynced := make(chan struct{}, 1)
	managerMock.On("Resync", "test-charger").Run(signal(resynced)).Once()

	require.NoError(t, ctrl.StopChargepointCharging())
	clk.Add(14 * time.Second)
	require.NoError(t, ctrl.SetChargepointPhaseMode(types.PhaseModeNL1))
	clk.Add(time.Second)
	awaitDeferred(t, resynced)
}

// cmd.thing.delete can arrive while the set is still waiting for Easee.
func TestController_Teardown_APhaseModeAnsweredLaterArmsNoResync(t *testing.T) {
	clk := clock.Mock(time.Date(2026, time.November, 17, 0, 0, 0, 0, time.UTC))
	t.Cleanup(clock.Restore)

	var ctrl easee.Controller

	clientMock := mockapi.NewClient(t)
	clientMock.On("SetPhaseMode", "test-charger", 1).Run(func(mock.Arguments) { ctrl.Teardown() }).Return(nil).Once()

	ctrl, _, managerMock := phaseResyncController(t, clientMock)

	require.NoError(t, ctrl.SetChargepointPhaseMode(types.PhaseModeNL1))
	clk.Add(time.Minute)
	managerMock.AssertNotCalled(t, "Resync", mock.Anything)
}

// Easee can accept a mode the charger never applies. No echo follows, so the cached target skips
// every repeat until the re-sync replays the mode the charger is really in.
func TestController_SetChargepointPhaseMode_ResyncsSoAnUnappliedModeIsSentAgain(t *testing.T) {
	clk := clock.Mock(time.Date(2026, time.November, 17, 0, 0, 0, 0, time.UTC))
	t.Cleanup(clock.Restore)

	clientMock := mockapi.NewClient(t)
	clientMock.On("SetPhaseMode", "test-charger", 1).Return(nil).Twice()

	ctrl, c, managerMock := phaseResyncController(t, clientMock)
	_, observed := c.PhaseMode()

	resynced := make(chan struct{}, 1)
	managerMock.On("Resync", "test-charger").Run(func(mock.Arguments) {
		c.SetPhaseMode(model.EaseePhaseModeAuto, observed)
		resynced <- struct{}{}
	}).Once()

	require.NoError(t, ctrl.SetChargepointPhaseMode(types.PhaseModeNL1))
	require.NoError(t, ctrl.SetChargepointPhaseMode(types.PhaseModeNL1))
	clientMock.AssertNumberOfCalls(t, "SetPhaseMode", 1)

	clk.Add(14 * time.Second)
	managerMock.AssertNotCalled(t, "Resync", mock.Anything)
	clk.Add(time.Second)
	awaitDeferred(t, resynced)

	require.NoError(t, ctrl.SetChargepointPhaseMode(types.PhaseModeNL1))
	clientMock.AssertNumberOfCalls(t, "SetPhaseMode", 2)
}

// Issue 11: the auto echo lands after single phase went out, newer than the observation the
// single-phase target replaced, so the cache is back on auto while the charger may still apply
// single phase.
func TestController_SetChargepointPhaseMode_SendsAModeAnOlderEchoPutBack(t *testing.T) {
	clk := clock.Mock(time.Date(2026, time.November, 21, 0, 0, 0, 0, time.UTC))
	t.Cleanup(clock.Restore)

	clientMock := mockapi.NewClient(t)
	clientMock.On("SetPhaseMode", "test-charger", model.EaseePhaseModeAuto).Return(nil).Twice()
	clientMock.On("SetPhaseMode", "test-charger", 1).Return(nil).Once()

	ctrl, c, _ := phaseResyncController(t, clientMock)
	_, observed := c.PhaseMode()
	require.True(t, c.SetPhaseMode(1, observed))

	require.NoError(t, ctrl.SetChargepointPhaseMode(types.PhaseModeNL1L2L3))
	require.NoError(t, ctrl.SetChargepointPhaseMode(types.PhaseModeNL1))
	clk.Add(2 * time.Second)
	require.True(t, c.SetPhaseMode(model.EaseePhaseModeAuto, clk.Now()))

	require.NoError(t, ctrl.SetChargepointPhaseMode(types.PhaseModeNL1L2L3))
	clientMock.AssertNumberOfCalls(t, "SetPhaseMode", 3)
}

// Issue 10: a replay beating the echo puts the pre-send mode back at the stamp the target took.
func TestController_SetChargepointPhaseMode_SendsAModeAReplayPutBack(t *testing.T) {
	clk := clock.Mock(time.Date(2026, time.November, 21, 0, 0, 0, 0, time.UTC))
	t.Cleanup(clock.Restore)

	clientMock := mockapi.NewClient(t)
	clientMock.On("SetPhaseMode", "test-charger", 1).Return(nil).Once()
	clientMock.On("SetPhaseMode", "test-charger", model.EaseePhaseModeAuto).Return(nil).Once()

	ctrl, c, _ := phaseResyncController(t, clientMock)
	_, observed := c.PhaseMode()

	require.NoError(t, ctrl.SetChargepointPhaseMode(types.PhaseModeNL1))
	clk.Add(14 * time.Second)
	require.True(t, c.SetPhaseMode(model.EaseePhaseModeAuto, observed))

	require.NoError(t, ctrl.SetChargepointPhaseMode(types.PhaseModeNL1L2L3))
	clientMock.AssertNumberOfCalls(t, "SetPhaseMode", 2)
}

// Only the last send vetoes a skip: an earlier, different one inside the window does not.
func TestController_SetChargepointPhaseMode_SkipsARepeatOfTheLastSend(t *testing.T) {
	clk := clock.Mock(time.Date(2026, time.November, 21, 0, 0, 0, 0, time.UTC))
	t.Cleanup(clock.Restore)

	clientMock := mockapi.NewClient(t)
	clientMock.On("SetPhaseMode", "test-charger", 1).Return(nil).Once()
	clientMock.On("SetPhaseMode", "test-charger", model.EaseePhaseModeAuto).Return(nil).Once()

	ctrl, _, _ := phaseResyncController(t, clientMock)

	require.NoError(t, ctrl.SetChargepointPhaseMode(types.PhaseModeNL1))
	require.NoError(t, ctrl.SetChargepointPhaseMode(types.PhaseModeNL1L2L3))
	clk.Add(5 * time.Second)
	require.NoError(t, ctrl.SetChargepointPhaseMode(types.PhaseModeNL1L2L3))
	clientMock.AssertNumberOfCalls(t, "SetPhaseMode", 2)
}

// Once the re-sync has replayed the mode the charger is really in, a request for it is a no-op again.
func TestController_SetChargepointPhaseMode_SkipsTheReplayedModeAfterTheWindow(t *testing.T) {
	clk := clock.Mock(time.Date(2026, time.November, 21, 0, 0, 0, 0, time.UTC))
	t.Cleanup(clock.Restore)

	clientMock := mockapi.NewClient(t)
	clientMock.On("SetPhaseMode", "test-charger", 1).Return(nil).Once()

	ctrl, c, managerMock := phaseResyncController(t, clientMock)
	_, observed := c.PhaseMode()

	resynced := make(chan struct{}, 1)
	managerMock.On("Resync", "test-charger").Run(func(mock.Arguments) {
		c.SetPhaseMode(model.EaseePhaseModeAuto, observed)
		resynced <- struct{}{}
	}).Once()

	require.NoError(t, ctrl.SetChargepointPhaseMode(types.PhaseModeNL1))
	clk.Add(15 * time.Second)
	awaitDeferred(t, resynced)

	require.NoError(t, ctrl.SetChargepointPhaseMode(types.PhaseModeNL1L2L3))
	clientMock.AssertNumberOfCalls(t, "SetPhaseMode", 1)
}

// The customer case: an energy-guard refresh landing inside the window after a user stop. The stop
// holds and is sent at the deadline; the value is only kept for the next start.
func TestController_OfferedCurrentChannel_DifferentCurrentDisplacesAPendingStop(t *testing.T) {
	clk := clock.Mock(time.Date(2026, time.September, 20, 1, 0, 0, 0, time.UTC))
	t.Cleanup(clock.Restore)

	done := make(chan struct{}, 1)

	lastSent, lastSentAt := 0, time.Time{}

	cacheMock := mockedcache.NewCache(t)
	cacheMock.On("MaxCurrent").Return(32, time.Time{})
	cacheMock.On("RequestedOfferedCurrent").Return(func() int { return lastSent }, func() time.Time { return lastSentAt })
	cacheMock.On("SetRequestedOfferedCurrent", mock.Anything, mock.AnythingOfType("time.Time")).
		Run(func(a mock.Arguments) { lastSent, lastSentAt = a.Int(0), clk.Now() }).Return(true)
	cacheMock.On("WaitForOfferedCurrent", 10, mock.Anything).Return(true).Once()

	clientMock := mockapi.NewClient(t)
	clientMock.On("UpdateDynamicCurrent", "test-charger", float64(10)).Return(nil).Once()
	clientMock.On("StopCharging", "test-charger").Return(nil).Run(signal(done)).Once()

	ctrl := newTestController(t, nil, cacheMock, clientMock, mockeddb.NewChargingSessionStorage(t), pacedConfig())

	require.NoError(t, ctrl.SetChargepointOfferedCurrent(10))

	clk.Add(5 * time.Second)
	require.NoError(t, ctrl.StopChargepointCharging())

	// A different current: energy guard re-balancing inside the window.
	clk.Add(5 * time.Second)
	require.NoError(t, ctrl.SetChargepointOfferedCurrent(16))

	clk.Add(10 * time.Second)
	awaitDeferred(t, done)

	clientMock.AssertNumberOfCalls(t, "StopCharging", 1)
	clientMock.AssertNumberOfCalls(t, "UpdateDynamicCurrent", 1)
	assert.Equal(t, 16, lastSent)
}

// A stop must still be able to take the slot from a stored current write - the protection runs
// one way only.
func TestController_OfferedCurrentChannel_StopReplacesAPendingCurrent(t *testing.T) {
	clk := clock.Mock(time.Date(2026, time.September, 20, 1, 0, 0, 0, time.UTC))
	t.Cleanup(clock.Restore)

	done := make(chan struct{}, 1)

	lastSent, lastSentAt := 0, time.Time{}

	cacheMock := mockedcache.NewCache(t)
	cacheMock.On("MaxCurrent").Return(32, time.Time{})
	cacheMock.On("RequestedOfferedCurrent").Return(func() int { return lastSent }, func() time.Time { return lastSentAt })
	cacheMock.On("SetRequestedOfferedCurrent", mock.Anything, mock.AnythingOfType("time.Time")).
		Run(func(a mock.Arguments) { lastSent, lastSentAt = a.Int(0), clk.Now() }).Return(true)
	cacheMock.On("WaitForOfferedCurrent", 10, mock.Anything).Return(true).Once()

	clientMock := mockapi.NewClient(t)
	clientMock.On("UpdateDynamicCurrent", "test-charger", float64(10)).Return(nil).Once()
	clientMock.On("StopCharging", "test-charger").Return(nil).Run(signal(done)).Once()

	ctrl := newTestController(t, nil, cacheMock, clientMock, mockeddb.NewChargingSessionStorage(t), pacedConfig())

	require.NoError(t, ctrl.SetChargepointOfferedCurrent(10))

	clk.Add(5 * time.Second)
	require.NoError(t, ctrl.SetChargepointOfferedCurrent(16))

	clk.Add(5 * time.Second)
	require.NoError(t, ctrl.StopChargepointCharging())

	clk.Add(10 * time.Second)
	awaitDeferred(t, done)

	clientMock.AssertNumberOfCalls(t, "StopCharging", 1)
	clientMock.AssertNumberOfCalls(t, "UpdateDynamicCurrent", 1)
}

// #161: dispatch armed the timer and discarded the handle, so cmd.thing.delete left a send
// pending against a charger the hub no longer owns.
func TestController_Teardown_CancelsADeferredSend(t *testing.T) {
	clk := clock.Mock(time.Date(2026, time.September, 20, 1, 0, 0, 0, time.UTC))
	t.Cleanup(clock.Restore)

	lastSent, lastSentAt := 0, time.Time{}

	cacheMock := mockedcache.NewCache(t)
	cacheMock.On("MaxCurrent").Return(32, time.Time{})
	cacheMock.On("RequestedOfferedCurrent").Return(func() int { return lastSent }, func() time.Time { return lastSentAt })
	cacheMock.On("SetRequestedOfferedCurrent", mock.Anything, mock.AnythingOfType("time.Time")).
		Run(func(a mock.Arguments) { lastSent, lastSentAt = a.Int(0), clk.Now() }).Return(true)
	cacheMock.On("WaitForOfferedCurrent", 10, mock.Anything).Return(true).Once()

	clientMock := mockapi.NewClient(t)
	clientMock.On("UpdateDynamicCurrent", "test-charger", float64(10)).Return(nil).Once()

	ctrl := newTestController(t, nil, cacheMock, clientMock, mockeddb.NewChargingSessionStorage(t), pacedConfig())

	require.NoError(t, ctrl.SetChargepointOfferedCurrent(10))

	clk.Add(5 * time.Second)
	require.NoError(t, ctrl.StopChargepointCharging())

	ctrl.Teardown()

	// Past the deadline the stop would have fired at. Teardown stopped the timer before this
	// advances the mock clock, so sendPending is never scheduled - nothing to await.
	clk.Add(30 * time.Second)

	clientMock.AssertNotCalled(t, "StopCharging", "test-charger")
	clientMock.AssertNumberOfCalls(t, "UpdateDynamicCurrent", 1)
}

// The timer can win the race for the slot before Teardown ever runs: it already copied the
// command and dropped the lock by the time Teardown takes it, so clearing pending cannot stop
// this send. Teardown has to wait it out instead, so a caller relying on "Teardown returned" as
// "nothing more reaches the charger" is not lied to.
func TestController_Teardown_WaitsOutASendThatAlreadyWonTheRace(t *testing.T) {
	clk := clock.Mock(time.Date(2026, time.September, 20, 1, 0, 0, 0, time.UTC))
	t.Cleanup(clock.Restore)

	sending := make(chan struct{})
	release := make(chan struct{})

	lastSent, lastSentAt := 0, time.Time{}

	cacheMock := mockedcache.NewCache(t)
	cacheMock.On("MaxCurrent").Return(32, time.Time{})
	cacheMock.On("RequestedOfferedCurrent").Return(func() int { return lastSent }, func() time.Time { return lastSentAt })
	cacheMock.On("SetRequestedOfferedCurrent", mock.Anything, mock.AnythingOfType("time.Time")).
		Run(func(a mock.Arguments) { lastSent, lastSentAt = a.Int(0), clk.Now() }).Return(true)
	cacheMock.On("WaitForOfferedCurrent", 10, mock.Anything).Return(true).Once()

	clientMock := mockapi.NewClient(t)
	clientMock.On("UpdateDynamicCurrent", "test-charger", float64(10)).Return(nil).Once()
	clientMock.On("StopCharging", "test-charger").
		Run(func(mock.Arguments) {
			close(sending)
			<-release
		}).
		Return(nil).Once()

	resynced := make(chan struct{}, 1)
	managerMock := mockedsignalr.NewManager(t)
	managerMock.On("Resync", "test-charger").Run(signal(resynced)).Maybe()

	ctrl := newTestController(t, managerMock, cacheMock, clientMock, mockeddb.NewChargingSessionStorage(t), pacedConfig())

	require.NoError(t, ctrl.SetChargepointOfferedCurrent(10))

	clk.Add(5 * time.Second)
	require.NoError(t, ctrl.StopChargepointCharging())

	// Fires sendPending on its own goroutine; it claims the slot and enters send() - blocked on
	// release - before Teardown below ever takes the lock.
	clk.Add(20 * time.Second)
	awaitDeferred(t, sending)

	teardownDone := make(chan struct{})

	go func() {
		ctrl.Teardown()
		close(teardownDone)
	}()

	select {
	case <-teardownDone:
		t.Fatal("Teardown returned while the send it should have waited for was still blocked")
	case <-time.After(50 * time.Millisecond):
	}

	close(release)
	awaitDeferred(t, teardownDone)

	// The stop armed its re-sync only once Easee answered, after Teardown was already waiting.
	clk.Add(time.Minute)

	select {
	case <-resynced:
		t.Fatal("a re-sync armed by the in-flight stop fired after Teardown")
	case <-time.After(50 * time.Millisecond):
	}

	clientMock.AssertNumberOfCalls(t, "StopCharging", 1)
}

// A stop sent at once is in flight just like a deferred one: Teardown must wait it out, or the
// re-sync it arms once Easee answers fires on a charger that is gone.
func TestController_Teardown_WaitsOutAnImmediateSend(t *testing.T) {
	clk := clock.Mock(time.Date(2026, time.September, 20, 1, 0, 0, 0, time.UTC))
	t.Cleanup(clock.Restore)

	sending := make(chan struct{})
	release := make(chan struct{})

	clientMock := mockapi.NewClient(t)
	clientMock.On("StopCharging", "test-charger").
		Run(func(mock.Arguments) {
			close(sending)
			<-release
		}).
		Return(nil).Once()

	resynced := make(chan struct{}, 1)
	managerMock := mockedsignalr.NewManager(t)
	managerMock.On("Resync", "test-charger").Run(signal(resynced)).Maybe()

	ctrl := newTestController(t, managerMock, mockedcache.NewCache(t), clientMock, mockeddb.NewChargingSessionStorage(t), pacedConfig())

	go func() { _ = ctrl.StopChargepointCharging() }()

	awaitDeferred(t, sending)

	teardownDone := make(chan struct{})

	go func() {
		ctrl.Teardown()
		close(teardownDone)
	}()

	select {
	case <-teardownDone:
		t.Fatal("Teardown returned while the immediate send was still blocked")
	case <-time.After(50 * time.Millisecond):
	}

	close(release)
	awaitDeferred(t, teardownDone)

	clk.Add(time.Minute)

	select {
	case <-resynced:
		t.Fatal("a re-sync armed by the immediate stop fired after Teardown")
	case <-time.After(50 * time.Millisecond):
	}
}

// The router runs several messages at once, so a command for the deleted charger can reach the
// controller after Teardown: it must not go out, or arm a re-sync Teardown already cancelled.
func TestController_Teardown_RefusesLaterCommands(t *testing.T) {
	clock.Mock(time.Date(2026, time.September, 20, 1, 0, 0, 0, time.UTC))
	t.Cleanup(clock.Restore)

	clientMock := mockapi.NewClient(t)
	ctrl := newTestController(t, mockedsignalr.NewManager(t), mockedcache.NewCache(t), clientMock, mockeddb.NewChargingSessionStorage(t), pacedConfig())

	ctrl.Teardown()

	require.Error(t, ctrl.StopChargepointCharging())
	clientMock.AssertNotCalled(t, "StopCharging", "test-charger")
}

// The 3.1.4 beta warned that deferred writes were not echoed, and every echo landed 1-3s past
// current_wait_duration. Nothing waits on a deferred send's answer, so it gives the charger the
// channel's whole window to echo.
func TestController_DeferredSend_WaitsTheWindowForTheEcho(t *testing.T) {
	clk := clock.Mock(time.Date(2026, time.September, 20, 1, 0, 0, 0, time.UTC))
	t.Cleanup(clock.Restore)

	waited := make(chan any, 1)

	cacheMock := mockedcache.NewCache(t)
	cacheMock.On("SessionCharged").Return(false).Maybe()
	cacheMock.On("MaxCurrent").Return(32, time.Time{})
	cacheMock.On("RequestedOfferedCurrent").Return(20, time.Time{})
	cacheMock.On("SetRequestedOfferedCurrent", 20, mock.AnythingOfType("time.Time")).Return(true)
	cacheMock.On("WaitForOfferedCurrent", 20, mock.Anything).
		Run(func(a mock.Arguments) { waited <- a.Get(1) }).Return(true).Once()

	clientMock := mockapi.NewClient(t)
	clientMock.On("StopCharging", "test-charger").Return(nil).Once()
	clientMock.On("UpdateDynamicCurrent", "test-charger", float64(20)).Return(nil).Once()

	ctrl := newTestController(t, nil, cacheMock, clientMock, mockeddb.NewChargingSessionStorage(t), pacedConfig())

	require.NoError(t, ctrl.StopChargepointCharging())
	clk.Add(time.Second)
	require.NoError(t, ctrl.StartChargepointCharging(&chargepoint.ChargingSettings{}))
	clk.Add(19 * time.Second)

	select {
	case d := <-waited:
		assert.Equal(t, 20*time.Second, d)
	case <-time.After(5 * time.Second):
		t.Fatal("the deferred send did not run")
	}
}

// The echo wait only feeds a log line, so Teardown must not sit through it once the write is out.
func TestController_Teardown_DoesNotWaitForTheEcho(t *testing.T) {
	clk := clock.Mock(time.Date(2026, time.September, 20, 1, 0, 0, 0, time.UTC))
	t.Cleanup(clock.Restore)

	waiting := make(chan struct{})
	release := make(chan struct{})

	defer close(release)

	cacheMock := mockedcache.NewCache(t)
	cacheMock.On("SessionCharged").Return(false).Maybe()
	cacheMock.On("MaxCurrent").Return(32, time.Time{})
	cacheMock.On("RequestedOfferedCurrent").Return(20, time.Time{})
	cacheMock.On("SetRequestedOfferedCurrent", 20, mock.AnythingOfType("time.Time")).Return(true)
	cacheMock.On("WaitForOfferedCurrent", 20, mock.Anything).
		Run(func(mock.Arguments) {
			close(waiting)
			<-release
		}).Return(true).Once()

	clientMock := mockapi.NewClient(t)
	clientMock.On("StopCharging", "test-charger").Return(nil).Once()
	clientMock.On("UpdateDynamicCurrent", "test-charger", float64(20)).Return(nil).Once()

	ctrl := newTestController(t, nil, cacheMock, clientMock, mockeddb.NewChargingSessionStorage(t), pacedConfig())

	require.NoError(t, ctrl.StopChargepointCharging())
	clk.Add(time.Second)
	require.NoError(t, ctrl.StartChargepointCharging(&chargepoint.ChargingSettings{}))
	clk.Add(19 * time.Second)
	awaitDeferred(t, waiting)

	teardownDone := make(chan struct{})

	go func() {
		ctrl.Teardown()
		close(teardownDone)
	}()

	select {
	case <-teardownDone:
	case <-time.After(time.Second):
		t.Fatal("Teardown waited for the echo of a write already sent")
	}
}

// The phase-mode bounce when the pause itself lands inside the window. The old "latest wins"
// rule had the resume replace the stored pause, so the session was never bounced and the mode
// took effect at the next session boundary. With the stop holding the slot the pause is what
// goes out, so the session ends here and the mode applies when the user plugs in again - the
// outcome the spec already accepts for a failed pause, reached by a different route.
func TestController_SetChargepointPhaseMode_DeferredPauseIsNotCancelledByTheResume(t *testing.T) {
	t0 := time.Date(2026, time.September, 20, 1, 0, 0, 0, time.UTC)
	clk := clock.Mock(t0)
	t.Cleanup(clock.Restore)

	done := make(chan struct{}, 1)

	managerMock, cacheMock := chargingCharger(t, 16, 0, 16)
	cacheMock.On("SetRequestedOfferedCurrent", 10, mock.AnythingOfType("time.Time")).Return(true).Once()
	cacheMock.On("WaitForOfferedCurrent", 10, mock.Anything).Return(true).Once()

	clientMock := mockapi.NewClient(t)
	clientMock.On("UpdateDynamicCurrent", "test-charger", float64(10)).Return(nil).Once()
	clientMock.On("SetPhaseMode", "test-charger", 1).Return(nil).Once()
	clientMock.On("StopCharging", "test-charger").Return(nil).Run(signal(done)).Once()

	ctrl := newTestController(t, managerMock, cacheMock, clientMock, mockeddb.NewChargingSessionStorage(t), pacedConfig())

	// Opens the window, so the pause that follows is stored rather than sent.
	require.NoError(t, ctrl.SetChargepointOfferedCurrent(10))

	clk.Add(5 * time.Second)
	require.NoError(t, ctrl.SetChargepointPhaseMode(types.PhaseModeNL1))

	clk.Add(20 * time.Second)
	awaitDeferred(t, done)

	clientMock.AssertNumberOfCalls(t, "StopCharging", 1)
	clientMock.AssertNumberOfCalls(t, "UpdateDynamicCurrent", 1)
}

// The requirement a phase-mode change must meet: it bounces the session, so it has to stop AND
// start again. Both halves ride one slot, so before the pair they competed and one was always
// lost - the resume against its own pause, leaving the charger paused for good.
func TestController_SetChargepointPhaseMode_RestartResumesCharging(t *testing.T) {
	t0 := time.Date(2026, time.September, 20, 1, 0, 0, 0, time.UTC)
	clk := clock.Mock(t0)
	t.Cleanup(clock.Restore)

	done := make(chan struct{}, 1)

	managerMock, cacheMock := chargingCharger(t, 16, 0, 32)
	cacheMock.On("SetRequestedOfferedCurrent", mock.Anything, mock.AnythingOfType("time.Time")).Return(true)
	cacheMock.On("WaitForOfferedCurrent", 10, mock.Anything).Return(true).Once()
	cacheMock.On("WaitForOfferedCurrent", 16, mock.Anything).Return(true).Once()

	clientMock := mockapi.NewClient(t)
	clientMock.On("SetPhaseMode", "test-charger", 1).Return(nil).Once()
	clientMock.On("StopCharging", "test-charger").Return(nil).Once()
	clientMock.On("UpdateDynamicCurrent", "test-charger", float64(10)).Return(nil).Once()
	clientMock.On("UpdateDynamicCurrent", "test-charger", float64(16)).Return(nil).Run(signal(done)).Once()

	ctrl := newTestController(t, managerMock, cacheMock, clientMock, mockeddb.NewChargingSessionStorage(t), pacedConfig())

	// Opens the window, so the pause is stored rather than sent - the case that used to strand it.
	require.NoError(t, ctrl.SetChargepointOfferedCurrent(10))

	clk.Add(5 * time.Second)
	require.NoError(t, ctrl.SetChargepointPhaseMode(types.PhaseModeNL1))

	clk.Add(15 * time.Second)
	clk.Add(20 * time.Second)
	awaitDeferred(t, done)

	clientMock.AssertNumberOfCalls(t, "StopCharging", 1)
	clientMock.AssertCalled(t, "UpdateDynamicCurrent", "test-charger", float64(16))
}

// A restart is preempted whole: resuming at a superseded current would undo the write that
// displaced it, and pausing with no resume to follow would strand the charger.
func TestController_SetChargepointPhaseMode_RestartIsPreemptedWhole(t *testing.T) {
	clk := clock.Mock(time.Date(2026, time.September, 20, 1, 0, 0, 0, time.UTC))
	t.Cleanup(clock.Restore)

	done := make(chan struct{}, 1)

	managerMock, cacheMock := chargingCharger(t, 16, 0, 32)
	cacheMock.On("SetRequestedOfferedCurrent", mock.Anything, mock.AnythingOfType("time.Time")).Return(true)
	cacheMock.On("WaitForOfferedCurrent", 16, mock.Anything).Return(true).Once()
	cacheMock.On("WaitForOfferedCurrent", 10, mock.Anything).Return(true).Once()

	clientMock := mockapi.NewClient(t)
	clientMock.On("SetPhaseMode", "test-charger", 1).Return(nil).Once()
	clientMock.On("UpdateDynamicCurrent", "test-charger", float64(16)).Return(nil).Once()
	clientMock.On("UpdateDynamicCurrent", "test-charger", float64(10)).Return(nil).Run(signal(done)).Once()

	ctrl := newTestController(t, managerMock, cacheMock, clientMock, mockeddb.NewChargingSessionStorage(t), pacedConfig())

	require.NoError(t, ctrl.SetChargepointOfferedCurrent(16))

	clk.Add(5 * time.Second)
	require.NoError(t, ctrl.SetChargepointPhaseMode(types.PhaseModeNL1))

	// Arrives while both halves are still stored.
	clk.Add(5 * time.Second)
	require.NoError(t, ctrl.SetChargepointOfferedCurrent(10))

	clk.Add(10 * time.Second)
	clk.Add(20 * time.Second)
	awaitDeferred(t, done)

	clientMock.AssertNotCalled(t, "StopCharging", mock.Anything)
	clientMock.AssertNumberOfCalls(t, "UpdateDynamicCurrent", 2)
}

func TestController_Teardown_ClearsAStoredRestart(t *testing.T) {
	clk := clock.Mock(time.Date(2026, time.September, 20, 1, 0, 0, 0, time.UTC))
	t.Cleanup(clock.Restore)

	managerMock, cacheMock := chargingCharger(t, 16, 0, 32)
	cacheMock.On("SetRequestedOfferedCurrent", 16, mock.AnythingOfType("time.Time")).Return(true).Once()
	cacheMock.On("WaitForOfferedCurrent", 16, mock.Anything).Return(true).Once()

	clientMock := mockapi.NewClient(t)
	clientMock.On("SetPhaseMode", "test-charger", 1).Return(nil).Once()
	clientMock.On("UpdateDynamicCurrent", "test-charger", float64(16)).Return(nil).Once()

	ctrl := newTestController(t, managerMock, cacheMock, clientMock, mockeddb.NewChargingSessionStorage(t), pacedConfig())

	require.NoError(t, ctrl.SetChargepointOfferedCurrent(16))

	clk.Add(5 * time.Second)
	require.NoError(t, ctrl.SetChargepointPhaseMode(types.PhaseModeNL1))

	ctrl.Teardown()

	clk.Add(20 * time.Second)
	clk.Add(20 * time.Second)

	clientMock.AssertNotCalled(t, "StopCharging", mock.Anything)
	clientMock.AssertNumberOfCalls(t, "UpdateDynamicCurrent", 1)
}

// Whatever arrives inside one window, exactly one command reaches Easee at the deadline and it is
// the last one the hub asked for - kinds alternating included.
func TestController_OfferedCurrentChannel_LastCommandWins(t *testing.T) {
	tests := []struct {
		name     string
		commands []string
		wantStop bool
		wantLast float64
	}{
		{"start stop start stop", []string{"start", "stop", "start", "stop"}, true, 0},
		{"set_current stop set_current stop", []string{"set", "stop", "set", "stop"}, true, 0},
		{"stop set_current stop set_current", []string{"stop", "set", "stop", "set"}, true, 0},
		{"start stop start", []string{"start", "stop", "start"}, false, 32},
		{"stop start", []string{"stop", "start"}, false, 32},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			clk := clock.Mock(time.Date(2026, time.September, 20, 1, 0, 0, 0, time.UTC))
			t.Cleanup(clock.Restore)

			done := make(chan struct{}, 1)

			cacheMock := mockedcache.NewCache(t)
			cacheMock.On("MaxCurrent").Return(32, time.Time{}).Maybe()
			cacheMock.On("RequestedOfferedCurrent").Return(0, time.Time{}).Maybe()
			cacheMock.On("SetRequestedOfferedCurrent", mock.Anything, mock.AnythingOfType("time.Time")).Return(true).Maybe()
			cacheMock.On("WaitForOfferedCurrent", mock.Anything, mock.Anything).Return(true).Maybe()

			clientMock := mockapi.NewClient(t)
			// The opening stop, then the one send the window is allowed. signal fires on the
			// second call, which is the one under test.
			// Atomic: the second send runs on the timer goroutine, not the test's.
			var sends atomic.Int32

			fire := func(mock.Arguments) {
				if sends.Add(1) == 2 {
					done <- struct{}{}
				}
			}
			clientMock.On("StopCharging", "test-charger").Return(nil).Run(fire).Maybe()
			clientMock.On("UpdateDynamicCurrent", "test-charger", mock.Anything).Return(nil).Run(fire).Maybe()

			ctrl := newTestController(t, nil, cacheMock, clientMock, mockeddb.NewChargingSessionStorage(t), pacedConfig())

			// A stop on a quiet channel goes out at once and opens the window, so every command
			// below lands inside it and displaces whatever is stored.
			require.NoError(t, ctrl.StopChargepointCharging())

			for i, cmd := range tt.commands {
				clk.Add(2 * time.Second)

				switch cmd {
				case "stop":
					require.NoError(t, ctrl.StopChargepointCharging())
				case "start":
					require.NoError(t, ctrl.StartChargepointCharging(&chargepoint.ChargingSettings{Mode: model.ChargingModeNormal}))
				case "set":
					require.NoError(t, ctrl.SetChargepointOfferedCurrent(7+i))
				}
			}

			// Nothing but the opening stop has reached Easee yet.
			clientMock.AssertNumberOfCalls(t, "StopCharging", 1)
			clientMock.AssertNumberOfCalls(t, "UpdateDynamicCurrent", 0)

			clk.Add(20 * time.Second)
			awaitDeferred(t, done)

			if tt.wantStop {
				clientMock.AssertNumberOfCalls(t, "StopCharging", 2)
				clientMock.AssertNumberOfCalls(t, "UpdateDynamicCurrent", 0)
			} else {
				clientMock.AssertNumberOfCalls(t, "StopCharging", 1)
				clientMock.AssertCalled(t, "UpdateDynamicCurrent", "test-charger", tt.wantLast)
				clientMock.AssertNumberOfCalls(t, "UpdateDynamicCurrent", 1)
			}
		})
	}
}

// set_current X then set_current Y inside one window: the last value is what must reach the
// charger. The dedup compares against the last value SENT, so a write equal to it was dropped even
// though a different, newer value sat in the slot - the charger then kept the superseded value.
func TestController_OfferedCurrentChannel_LaterCurrentPreemptsEarlier(t *testing.T) {
	clk := clock.Mock(time.Date(2026, time.September, 20, 1, 0, 0, 0, time.UTC))
	t.Cleanup(clock.Restore)

	done := make(chan struct{}, 1)

	lastSent, lastSentAt := 0, time.Time{}

	cacheMock := mockedcache.NewCache(t)
	cacheMock.On("MaxCurrent").Return(32, time.Time{})
	cacheMock.On("RequestedOfferedCurrent").Return(func() int { return lastSent }, func() time.Time { return lastSentAt })
	cacheMock.On("SetRequestedOfferedCurrent", mock.Anything, mock.AnythingOfType("time.Time")).
		Run(func(a mock.Arguments) { lastSent, lastSentAt = a.Int(0), clk.Now() }).Return(true)
	cacheMock.On("WaitForOfferedCurrent", mock.Anything, mock.Anything).Return(true).Maybe()

	clientMock := mockapi.NewClient(t)
	clientMock.On("UpdateDynamicCurrent", "test-charger", float64(16)).Return(nil).Once()
	clientMock.On("UpdateDynamicCurrent", "test-charger", float64(16)).Return(nil).Run(signal(done)).Once()

	ctrl := newTestController(t, nil, cacheMock, clientMock, mockeddb.NewChargingSessionStorage(t), pacedConfig())

	require.NoError(t, ctrl.SetChargepointOfferedCurrent(16))

	clk.Add(2 * time.Second)
	require.NoError(t, ctrl.SetChargepointOfferedCurrent(10))

	// Equal to the value last SENT, which is what the dedup compares against - but a different,
	// newer value is sitting in the slot, so dropping this one would send the superseded 10.
	clk.Add(2 * time.Second)
	require.NoError(t, ctrl.SetChargepointOfferedCurrent(16))

	clk.Add(20 * time.Second)
	awaitDeferred(t, done)

	// 16 is the last thing the hub asked for, so 16 is what the charger gets.
	clientMock.AssertCalled(t, "UpdateDynamicCurrent", "test-charger", float64(16))
	clientMock.AssertNumberOfCalls(t, "UpdateDynamicCurrent", 2)
}

// Ten writes in quick succession must not push the deadline out ten times: displacing the stored
// command replaces the payload only, never re-arms the timer. Otherwise a balancer writing faster
// than the wait time would starve the charger of updates for as long as it kept writing.
func TestController_OfferedCurrentChannel_DisplacingDoesNotMoveTheDeadline(t *testing.T) {
	clk := clock.Mock(time.Date(2026, time.September, 20, 1, 0, 0, 0, time.UTC))
	t.Cleanup(clock.Restore)

	done := make(chan struct{}, 1)

	lastSent, lastSentAt := 0, time.Time{}

	cacheMock := mockedcache.NewCache(t)
	cacheMock.On("MaxCurrent").Return(32, time.Time{})
	cacheMock.On("RequestedOfferedCurrent").Return(func() int { return lastSent }, func() time.Time { return lastSentAt })
	cacheMock.On("SetRequestedOfferedCurrent", mock.Anything, mock.AnythingOfType("time.Time")).
		Run(func(a mock.Arguments) { lastSent, lastSentAt = a.Int(0), clk.Now() }).Return(true)
	cacheMock.On("WaitForOfferedCurrent", mock.Anything, mock.Anything).Return(true).Maybe()

	clientMock := mockapi.NewClient(t)
	clientMock.On("UpdateDynamicCurrent", "test-charger", float64(6)).Return(nil).Once()
	clientMock.On("UpdateDynamicCurrent", "test-charger", float64(16)).Return(nil).Run(signal(done)).Once()

	ctrl := newTestController(t, nil, cacheMock, clientMock, mockeddb.NewChargingSessionStorage(t), pacedConfig())

	// Opens the window at t0; the deadline is t0+20s and must stay there.
	require.NoError(t, ctrl.SetChargepointOfferedCurrent(6))

	// Ten writes, one every second, each displacing the last.
	for i := range 10 {
		clk.Add(time.Second)
		require.NoError(t, ctrl.SetChargepointOfferedCurrent(7+i))
	}

	// t0+10s: still inside the window, nothing sent yet.
	clientMock.AssertNumberOfCalls(t, "UpdateDynamicCurrent", 1)

	// t0+20s: the original deadline. If displacing had re-armed the timer this would be t0+30s
	// and nothing would have gone out yet.
	clk.Add(10 * time.Second)
	awaitDeferred(t, done)

	clientMock.AssertNumberOfCalls(t, "UpdateDynamicCurrent", 2)
	clientMock.AssertCalled(t, "UpdateDynamicCurrent", "test-charger", float64(16))
}

// A pair's resume is armed before the pause is sent, so it has to be cleared when that send
// fails - otherwise half an atomic pair goes out on its own and holds the slot for a window
// against the next write. TolerateFailedPause covers the error being tolerated; this covers
// what the channel is left holding afterwards.
func TestController_SetChargepointPhaseMode_FailedPauseLeavesNoResume(t *testing.T) {
	clk := clock.Mock(time.Date(2026, time.September, 20, 1, 0, 0, 0, time.UTC))
	t.Cleanup(clock.Restore)

	managerMock, cacheMock := chargingCharger(t, 16, 0, 32)

	clientMock := mockapi.NewClient(t)
	clientMock.On("SetPhaseMode", "test-charger", 1).Return(nil).Once()
	clientMock.On("StopCharging", "test-charger").Return(errors.New("too many requests")).Once()

	ctrl := newTestController(t, managerMock, cacheMock, clientMock, mockeddb.NewChargingSessionStorage(t), pacedConfig())

	// The channel is quiet, so the pause goes out at once and fails there.
	require.NoError(t, ctrl.SetChargepointPhaseMode(types.PhaseModeNL1))

	// Past the deadline the orphaned resume would have fired on.
	clk.Add(40 * time.Second)

	clientMock.AssertNumberOfCalls(t, "UpdateDynamicCurrent", 0)

	// The slot is free, so the next write goes out immediately rather than waiting a window
	// behind the orphan.
	cacheMock.On("SetRequestedOfferedCurrent", 10, mock.AnythingOfType("time.Time")).Return(true).Once()
	cacheMock.On("WaitForOfferedCurrent", 10, mock.Anything).Return(true).Once()
	clientMock.On("UpdateDynamicCurrent", "test-charger", float64(10)).Return(nil).Once()

	require.NoError(t, ctrl.SetChargepointOfferedCurrent(10))
	clientMock.AssertNumberOfCalls(t, "UpdateDynamicCurrent", 1)
}

// #176: when the pause itself was stored, sendPending promoted the resume and armed its timer
// before sending the pause. A pause Easee then refused only logged and returned, leaving the
// promoted resume armed - so half an atomic pair went out on its own, raising the current on a
// charger that was never paused. The immediate-send path already called clearFollowUp here.
func TestController_SetChargepointPhaseMode_DeferredFailedPauseLeavesNoResume(t *testing.T) {
	clk := clock.Mock(time.Date(2026, time.September, 20, 1, 0, 0, 0, time.UTC))
	t.Cleanup(clock.Restore)

	done := make(chan struct{}, 1)

	managerMock, cacheMock := chargingCharger(t, 16, 0, 32)
	cacheMock.On("SetRequestedOfferedCurrent", mock.Anything, mock.AnythingOfType("time.Time")).Return(true)
	cacheMock.On("WaitForOfferedCurrent", 10, mock.Anything).Return(true).Once()

	clientMock := mockapi.NewClient(t)
	clientMock.On("SetPhaseMode", "test-charger", 1).Return(nil).Once()
	clientMock.On("UpdateDynamicCurrent", "test-charger", float64(10)).Return(nil).Once()
	// The deferred pause is refused; the resume behind it must never reach Easee.
	clientMock.On("StopCharging", "test-charger").
		Return(errors.New("cloud refused the pause")).Run(signal(done)).Once()

	ctrl := newTestController(t, managerMock, cacheMock, clientMock, mockeddb.NewChargingSessionStorage(t), pacedConfig())

	// Opens the window, so the pause is stored rather than sent.
	require.NoError(t, ctrl.SetChargepointOfferedCurrent(10))

	clk.Add(5 * time.Second)
	require.NoError(t, ctrl.SetChargepointPhaseMode(types.PhaseModeNL1))

	// The deadline fires the stored pause, which fails.
	clk.Add(15 * time.Second)
	awaitDeferred(t, done)

	// Past the window the promoted resume would have fired in.
	clk.Add(20 * time.Second)
	time.Sleep(100 * time.Millisecond)

	clientMock.AssertNumberOfCalls(t, "StopCharging", 1)
	clientMock.AssertNotCalled(t, "UpdateDynamicCurrent", "test-charger", float64(16))
}

// #176: Disconnect cancelled the controller's deferred-command timer only after
// manager.Unregister returned, and Unregister blocks - it closes the observation handler and
// calls UnsubscribeCharger, up to SignalRInvokeTimeout. A stored stop or current write armed
// before cmd.thing.delete stayed armed for that whole window and reached a charger the hub was
// already deleting. Teardown belongs before the blocking call.
func TestConnector_DisconnectStopsDeferredCommandsBeforeUnregistering(t *testing.T) {
	clk := clock.Mock(time.Date(2026, time.September, 20, 1, 0, 0, 0, time.UTC))
	t.Cleanup(clock.Restore)

	managerMock := mockedsignalr.NewManager(t)
	managerMock.On("Connected", "test-charger").Return(true, signalr.DisconnectionReason("")).Maybe()

	cacheMock := mockedcache.NewCache(t)
	cacheMock.On("MaxCurrent").Return(32, time.Time{}).Maybe()
	cacheMock.On("RequestedOfferedCurrent").Return(10, time.Time{}).Maybe()
	cacheMock.On("OfferedCurrent").Return(0, time.Time{}).Maybe()
	cacheMock.On("SetRequestedOfferedCurrent", mock.Anything, mock.AnythingOfType("time.Time")).Return(true).Maybe()
	cacheMock.On("WaitForOfferedCurrent", 10, mock.Anything).Return(true).Maybe()

	clientMock := mockapi.NewClient(t)
	clientMock.On("UpdateDynamicCurrent", "test-charger", float64(10)).Return(nil).Once()

	ctrl := newTestController(t, managerMock, cacheMock, clientMock, mockeddb.NewChargingSessionStorage(t), pacedConfig())

	// Opens the window, then stores a write that the deadline would send.
	require.NoError(t, ctrl.SetChargepointOfferedCurrent(10))

	clk.Add(5 * time.Second)
	require.NoError(t, ctrl.SetChargepointOfferedCurrent(20))

	// Unregister blocks, standing in for UnsubscribeCharger's invoke timeout, and advances the
	// clock past the stored write's deadline while it is parked there.
	managerMock.On("Unregister", "test-charger").Return(nil).Once().
		Run(func(mock.Arguments) {
			clk.Add(20 * time.Second)
			time.Sleep(100 * time.Millisecond)
		})

	connector, ok := easee.NewConnector(
		managerMock, clientMock, "test-charger", cacheMock, config.NewService(
			fakes.NewConfigStorage(t, pacedConfig(), config.Factory)),
		mockeddb.NewChargingSessionStorage(t), nil, ctrl).(adapter.ControllableConnector)
	require.True(t, ok)

	connector.Disconnect(nil)

	clientMock.AssertNotCalled(t, "UpdateDynamicCurrent", "test-charger", float64(20))
}

func TestConnector_PingFailureIsLogged(t *testing.T) {
	hook := logtest.NewGlobal()

	clientMock := mockapi.NewClient(t)
	clientMock.On("Ping").Return(router.NewError(fimptype.ErrorCodeUnauthorized, "Easee refused the credentials",
		errors.New("GET https://api.easee.com/api/accounts/profile: unexpected status code, status code: 401, body: \"\"")))

	connector := easee.NewConnector(mockedsignalr.NewManager(t), clientMock, "test-charger", nil, nil, nil, nil, nil)

	assert.Equal(t, adapter.PingResultFailed, connector.Ping().Status)

	require.Len(t, hook.AllEntries(), 1)
	assert.Contains(t, hook.LastEntry().Message, "test-charger")
	assert.Contains(t, hook.LastEntry().Message, "GET https://api.easee.com/api/accounts/profile")
	assert.Contains(t, hook.LastEntry().Message, "status code: 401")
}

func resyncConfig() *config.Config {
	return &config.Config{PublicConfig: config.PublicConfig{OfferedCurrentWaitTime: "5s"}}
}

func resyncCache(t *testing.T) *mockedcache.Cache {
	t.Helper()

	cacheMock := mockedcache.NewCache(t)
	cacheMock.On("MaxCurrent").Return(16, time.Time{}).Maybe()
	cacheMock.On("RequestedOfferedCurrent").Return(0, time.Time{}).Maybe()
	cacheMock.On("SetRequestedOfferedCurrent", 16, mock.AnythingOfType("time.Time")).Return(true).Maybe()
	cacheMock.On("WaitForOfferedCurrent", 16, mock.Anything).Return(true).Maybe()

	return cacheMock
}

// Hub 7a18325dc9eaa3b7: after an accepted stop the stream never carried the new state, so the
// charger is re-read once it has had time to act on a start or a stop.
func TestController_StartAndStop_ResyncTheChargerAfterTheSend(t *testing.T) {
	clk := clock.Mock(time.Date(2026, time.September, 24, 0, 46, 0, 0, time.UTC))
	t.Cleanup(clock.Restore)

	resynced := make(chan struct{}, 1)
	managerMock := mockedsignalr.NewManager(t)
	managerMock.On("Resync", "test-charger").Run(signal(resynced))

	clientMock := mockapi.NewClient(t)
	clientMock.On("StopCharging", "test-charger").Return(nil).Once()
	clientMock.On("UpdateDynamicCurrent", "test-charger", float64(16)).Return(nil).Once()

	ctrl := newTestController(t, managerMock, resyncCache(t), clientMock, mockeddb.NewChargingSessionStorage(t), resyncConfig())

	require.NoError(t, ctrl.StopChargepointCharging())
	clk.Add(14 * time.Second)
	managerMock.AssertNotCalled(t, "Resync", mock.Anything)
	clk.Add(time.Second)
	awaitDeferred(t, resynced)

	require.NoError(t, ctrl.StartChargepointCharging(&chargepoint.ChargingSettings{}))
	clk.Add(15 * time.Second)
	awaitDeferred(t, resynced)
}

func TestController_StartAndStop_ALaterCommandPushesTheResyncBack(t *testing.T) {
	clk := clock.Mock(time.Date(2026, time.September, 24, 0, 46, 0, 0, time.UTC))
	t.Cleanup(clock.Restore)

	resynced := make(chan struct{}, 2)
	managerMock := mockedsignalr.NewManager(t)
	managerMock.On("Resync", "test-charger").Run(signal(resynced))

	clientMock := mockapi.NewClient(t)
	clientMock.On("StopCharging", "test-charger").Return(nil).Once()
	clientMock.On("UpdateDynamicCurrent", "test-charger", float64(16)).Return(nil).Once()

	ctrl := newTestController(t, managerMock, resyncCache(t), clientMock, mockeddb.NewChargingSessionStorage(t), resyncConfig())

	require.NoError(t, ctrl.StopChargepointCharging())
	clk.Add(10 * time.Second)
	require.NoError(t, ctrl.StartChargepointCharging(&chargepoint.ChargingSettings{}))

	clk.Add(14 * time.Second)
	managerMock.AssertNotCalled(t, "Resync", mock.Anything)
	clk.Add(time.Second)
	awaitDeferred(t, resynced)
	managerMock.AssertNumberOfCalls(t, "Resync", 1)
}

// A write that displaces a stored start resumes the charger just the same.
func TestController_StartAndStop_AWriteDisplacingAStartKeepsItsResync(t *testing.T) {
	clk := clock.Mock(time.Date(2026, time.September, 24, 0, 46, 0, 0, time.UTC))
	t.Cleanup(clock.Restore)

	resynced := make(chan struct{}, 2)
	managerMock := mockedsignalr.NewManager(t)
	managerMock.On("Resync", "test-charger").Run(signal(resynced))

	clientMock := mockapi.NewClient(t)
	clientMock.On("StopCharging", "test-charger").Return(nil).Once()
	clientMock.On("UpdateDynamicCurrent", "test-charger", float64(12)).Return(nil).Once()

	cacheMock := resyncCache(t)
	cacheMock.On("SetRequestedOfferedCurrent", 12, mock.AnythingOfType("time.Time")).Return(true).Once()

	sent := make(chan struct{}, 1)
	cacheMock.On("WaitForOfferedCurrent", 12, mock.Anything).Return(true).Run(signal(sent)).Once()

	ctrl := newTestController(t, managerMock, cacheMock, clientMock, mockeddb.NewChargingSessionStorage(t), resyncConfig())

	require.NoError(t, ctrl.StopChargepointCharging())
	clk.Add(time.Second)
	require.NoError(t, ctrl.StartChargepointCharging(&chargepoint.ChargingSettings{}))
	require.NoError(t, ctrl.SetChargepointOfferedCurrent(12))

	clk.Add(4 * time.Second)
	awaitDeferred(t, sent)
	clk.Add(14 * time.Second)
	managerMock.AssertNotCalled(t, "Resync", mock.Anything)
	clk.Add(time.Second)
	awaitDeferred(t, resynced)
}

func TestController_StopChargepointCharging_FailedStopSchedulesNoResync(t *testing.T) {
	clk := clock.Mock(time.Date(2026, time.September, 24, 0, 46, 0, 0, time.UTC))
	t.Cleanup(clock.Restore)

	managerMock := mockedsignalr.NewManager(t)

	clientMock := mockapi.NewClient(t)
	clientMock.On("StopCharging", "test-charger").Return(errors.New("timeout")).Once()

	ctrl := newTestController(t, managerMock, resyncCache(t), clientMock, mockeddb.NewChargingSessionStorage(t), resyncConfig())

	require.Error(t, ctrl.StopChargepointCharging())
	clk.Add(time.Minute)
	managerMock.AssertNotCalled(t, "Resync", mock.Anything)
}

// The stream can stop updating power while the state moves on, so a newer state wins.
func TestController_ChargepointStateReport_PowerOverridesOnlyANotNewerState(t *testing.T) {
	t.Parallel()

	stateAt := time.Date(2026, time.September, 24, 0, 46, 0, 0, time.UTC)

	tests := []struct {
		name    string
		powerAt time.Time
		want    chargepoint.State
	}{
		{"power older than the state", stateAt.Add(-time.Second), chargepoint.StateReadyToCharge},
		{"power observed with the state", stateAt, chargepoint.StateCharging},
		{"power newer than the state", stateAt.Add(time.Second), chargepoint.StateCharging},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			managerMock := mockedsignalr.NewManager(t)
			managerMock.On("Connected", "test-charger").Return(true, signalr.DisconnectionReason(""))

			cacheMock := mockedcache.NewCache(t)
			cacheMock.On("TotalPower").Return(7000.0, tt.powerAt)
			cacheMock.On("ChargerState").Return(chargepoint.StateReadyToCharge, stateAt)

			ctrl := newTestController(t, managerMock, cacheMock, mockapi.NewClient(t), mockeddb.NewChargingSessionStorage(t), nil)

			state, err := ctrl.ChargepointStateReport()
			require.NoError(t, err)
			assert.Equal(t, tt.want, state)
		})
	}
}

func TestController_SetChargepointPhaseMode_UseLocked3Phases(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name     string
		lock     bool
		state    chargepoint.State
		internal int
		mode     types.PhaseMode
		want     int
	}{
		{name: "charging locks three phases", lock: true, state: chargepoint.StateCharging, internal: 1, mode: types.PhaseModeNL1L2L3, want: 3},
		{name: "a session start moves auto to the lock", lock: true, state: chargepoint.StateReadyToCharge, internal: 2, mode: types.PhaseModeNL1L2L3, want: 3},
		{name: "suspended by the EV is still a session", lock: true, state: chargepoint.StateSuspendedByEV, internal: 1, mode: types.PhaseModeNL1L2L3, want: 3},
		{name: "a finished session keeps the lock", lock: true, state: chargepoint.StateFinished, internal: 1, mode: types.PhaseModeNL1L2L3, want: 3},
		{name: "awaiting authentication is still a session", lock: true, state: chargepoint.StateRequesting, internal: 1, mode: types.PhaseModeNL1L2L3, want: 3},
		{name: "an error is still a session", lock: true, state: chargepoint.StateError, internal: 1, mode: types.PhaseModeNL1L2L3, want: 3},
		{name: "a disconnected charger goes back to auto", lock: true, state: chargepoint.StateDisconnected, internal: 3, mode: types.PhaseModeNL1L2L3, want: 2},
		{name: "a single leg stays single phase", lock: true, state: chargepoint.StateReadyToCharge, internal: 2, mode: types.PhaseModeNL2, want: 1},
		{name: "setting off keeps auto during a session", state: chargepoint.StateReadyToCharge, internal: 1, mode: types.PhaseModeNL1L2L3, want: 2},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			observed := time.Now().Add(-2 * time.Hour)

			c := cache.NewCache("test-charger")
			c.SetInstallationParameters(types.GridTypeTN, 3, observed)
			c.SetPhaseMode(tt.internal, observed)
			c.SetChargerState(tt.state, observed)
			c.SetMaxCurrent(16, observed)

			clientMock := mockapi.NewClient(t)
			clientMock.On("SetPhaseMode", "test-charger", tt.want).Return(nil).Once()
			clientMock.On("StopCharging", "test-charger").Return(nil).Maybe()

			managerMock := mockedsignalr.NewManager(t)
			managerMock.On("Connected", "test-charger").Return(true, signalr.DisconnectionReason(""))
			managerMock.On("Resync", "test-charger").Maybe()

			cfg := &config.Config{}
			cfg.UseLocked3Phases = tt.lock

			ctrl := easee.NewController(managerMock, clientMock, "test-charger", c,
				config.NewService(fakes.NewConfigStorage(t, cfg, config.Factory)),
				newSessionStorage(t), func() types.PhaseMode { return "" }, nil)
			t.Cleanup(ctrl.Teardown)

			require.NoError(t, ctrl.SetChargepointPhaseMode(tt.mode))

			got, _ := c.PhaseMode()
			assert.Equal(t, tt.want, got)
		})
	}
}

// A power reading stamped at or after the disconnect reads as charging; the release must not
// stop and resume a charger no car is on.
func TestController_SetChargepointPhaseMode_ReleaseAfterASessionDoesNotBounce(t *testing.T) {
	t.Parallel()

	observed := time.Now().Add(-2 * time.Hour)

	c := cache.NewCache("test-charger")
	c.SetInstallationParameters(types.GridTypeTN, 3, observed)
	c.SetPhaseMode(3, observed)
	c.SetChargerState(chargepoint.StateDisconnected, observed)
	c.SetTotalPower(3000, observed)
	c.SetMaxCurrent(16, observed)

	clientMock := mockapi.NewClient(t)
	clientMock.On("SetPhaseMode", "test-charger", 2).Return(nil).Once()

	managerMock := mockedsignalr.NewManager(t)
	managerMock.On("Connected", "test-charger").Return(true, signalr.DisconnectionReason(""))
	managerMock.On("Resync", "test-charger").Maybe()

	cfg := &config.Config{}
	cfg.UseLocked3Phases = true

	ctrl := easee.NewController(managerMock, clientMock, "test-charger", c,
		config.NewService(fakes.NewConfigStorage(t, cfg, config.Factory)),
		mockeddb.NewChargingSessionStorage(t), func() types.PhaseMode { return "" }, nil)
	t.Cleanup(ctrl.Teardown)

	require.NoError(t, ctrl.SetChargepointPhaseMode(types.PhaseModeNL1L2L3))
	clientMock.AssertNotCalled(t, "StopCharging", mock.Anything)
}

// The echo of the lock is newer than the request, which has to keep answering the report: the
// leg of the bounced session would otherwise stand in for the three phases just set.
func TestController_ChargepointPhaseModeReport_EchoOfTheLockKeepsTheRequest(t *testing.T) {
	t.Parallel()

	managerMock := mockedsignalr.NewManager(t)
	managerMock.On("Connected", "test-charger").Return(true, signalr.DisconnectionReason(""))

	cacheMock := mockedcache.NewCache(t)
	cacheMock.On("OutputPhaseType").Return(types.PhaseModeNL1, time.Now().Add(-time.Hour))
	cacheMock.On("RequestedPhaseMode").Return(types.PhaseModeNL1L2L3, time.Now().Add(-30*time.Minute))
	cacheMock.On("PhaseMode").Return(3, time.Now())
	cacheMock.On("GridType").Return(types.GridTypeTN, time.Time{})
	cacheMock.On("Phases").Return(3, time.Time{})
	cacheMock.On("ChargerState").Return(chargepoint.StateCharging, time.Time{})
	cacheMock.On("TotalPower").Return(3000.0, time.Time{}).Maybe()

	cfg := &config.Config{}
	cfg.UseLocked3Phases = true

	ctrl := newTestController(t, managerMock, cacheMock, mockapi.NewClient(t), mockeddb.NewChargingSessionStorage(t), cfg)

	mode, err := ctrl.ChargepointPhaseModeReport()
	require.NoError(t, err)
	assert.Equal(t, types.PhaseModeNL1L2L3, mode)
}

func minCurrentConfig() *config.Config {
	return &config.Config{PublicConfig: config.PublicConfig{OfferedCurrentWaitTime: "20s", MinChargingCurrent: 10}}
}

// The last write is always recent, so only a bypassed dedup puts 12 A back on the wire.
func recentWriteCache(t *testing.T) *mockedcache.Cache {
	t.Helper()

	cacheMock := mockedcache.NewCache(t)
	cacheMock.On("MaxCurrent").Return(32, time.Time{})
	cacheMock.On("RequestedOfferedCurrent").Return(12, clock.Now).Maybe()

	return cacheMock
}

func TestController_SetChargepointOfferedCurrent_BelowMinimumPausesAndNextValueResumes(t *testing.T) {
	for _, below := range []int{0, 8} {
		t.Run(strconv.Itoa(below), func(t *testing.T) {
			clk := clock.Mock(time.Date(2026, time.November, 22, 1, 0, 0, 0, time.UTC))
			t.Cleanup(clock.Restore)

			cacheMock := recentWriteCache(t)
			cacheMock.On("SetRequestedOfferedCurrent", 12, mock.AnythingOfType("time.Time")).Return(true).Once()
			cacheMock.On("WaitForOfferedCurrent", 12, mock.Anything).Return(true).Once()

			clientMock := mockapi.NewClient(t)
			clientMock.On("StopCharging", "test-charger").Return(nil).Once()
			clientMock.On("UpdateDynamicCurrent", "test-charger", float64(12)).Return(nil).Once()

			ctrl := newTestController(t, nil, cacheMock, clientMock, mockeddb.NewChargingSessionStorage(t), minCurrentConfig())

			require.NoError(t, ctrl.SetChargepointOfferedCurrent(below))
			clientMock.AssertCalled(t, "StopCharging", "test-charger")
			clientMock.AssertNotCalled(t, "UpdateDynamicCurrent", mock.Anything, mock.Anything)

			clk.Add(20 * time.Second)
			require.NoError(t, ctrl.SetChargepointOfferedCurrent(12))
			clientMock.AssertCalled(t, "UpdateDynamicCurrent", "test-charger", float64(12))
		})
	}
}

// Issue 32: an energy manager resends 0 A on every balancing tick; each pause sent schedules a re-sync.
func TestController_SetChargepointOfferedCurrent_RepeatedSubMinimumPausesOnlyACharger(t *testing.T) {
	for _, tt := range []struct {
		state chargepoint.State
		stops int
	}{{chargepoint.StateReadyToCharge, 1}, {chargepoint.StateCharging, 2}} {
		t.Run(string(tt.state), func(t *testing.T) {
			clk := clock.Mock(time.Date(2026, time.December, 3, 1, 0, 0, 0, time.UTC))
			t.Cleanup(clock.Restore)

			resynced := make(chan struct{}, 2)
			managerMock := mockedsignalr.NewManager(t)
			managerMock.On("Resync", "test-charger").Run(signal(resynced))

			cacheMock := mockedcache.NewCache(t)
			cacheMock.On("RequestedOfferedCurrent").Return(0, time.Time{})
			cacheMock.On("ChargerState").Return(tt.state, clk.Now()).Maybe()
			cacheMock.On("TotalPower").Return(0.0, time.Time{}).Maybe()

			clientMock := mockapi.NewClient(t)
			clientMock.On("StopCharging", "test-charger").Return(nil)

			ctrl := newTestController(t, managerMock, cacheMock, clientMock, mockeddb.NewChargingSessionStorage(t), minCurrentConfig())

			require.NoError(t, ctrl.SetChargepointOfferedCurrent(0))
			clk.Add(20 * time.Second)
			awaitDeferred(t, resynced)

			require.NoError(t, ctrl.SetChargepointOfferedCurrent(3))
			clientMock.AssertNumberOfCalls(t, "StopCharging", tt.stops)

			clk.Add(time.Minute)

			for range tt.stops - 1 {
				awaitDeferred(t, resynced)
			}

			managerMock.AssertNumberOfCalls(t, "Resync", tt.stops)
		})
	}
}

// The start came first, so the value after it wins although the charger does not report charging yet.
func TestController_SetChargepointOfferedCurrent_SubMinimumAfterAStartPausesAgain(t *testing.T) {
	clk := clock.Mock(time.Date(2026, time.December, 3, 1, 0, 0, 0, time.UTC))
	t.Cleanup(clock.Restore)

	cacheMock := sessionCache(t, 32, true)
	cacheMock.On("ChargerState").Return(chargepoint.StateReadyToCharge, clk.Now()).Maybe()
	cacheMock.On("TotalPower").Return(0.0, time.Time{}).Maybe()

	clientMock := mockapi.NewClient(t)
	clientMock.On("StopCharging", "test-charger").Return(nil)
	clientMock.On("UpdateDynamicCurrent", "test-charger", float64(16)).Return(nil).Once()

	ctrl := newTestController(t, nil, cacheMock, clientMock, mockeddb.NewChargingSessionStorage(t), minCurrentConfig())

	require.NoError(t, ctrl.SetChargepointOfferedCurrent(0))
	clk.Add(20 * time.Second)
	require.NoError(t, ctrl.StartChargepointCharging(&chargepoint.ChargingSettings{}))
	clk.Add(20 * time.Second)
	require.NoError(t, ctrl.SetChargepointOfferedCurrent(0))

	clientMock.AssertNumberOfCalls(t, "StopCharging", 2)
}

// A refused deferred pause did not pause the charger, so the next value repeats it although no charging is reported.
func TestController_SetChargepointOfferedCurrent_FailedDeferredPauseIsRepeated(t *testing.T) {
	clk := clock.Mock(time.Date(2026, time.December, 3, 1, 0, 0, 0, time.UTC))
	t.Cleanup(clock.Restore)

	cacheMock := requestedCache(t)
	cacheMock.On("ChargerState").Return(chargepoint.StateReadyToCharge, clk.Now()).Maybe()
	cacheMock.On("TotalPower").Return(0.0, time.Time{}).Maybe()

	stopped := make(chan struct{}, 1)
	clientMock := mockapi.NewClient(t)
	clientMock.On("UpdateDynamicCurrent", "test-charger", float64(16)).Return(nil).Once()
	clientMock.On("StopCharging", "test-charger").Return(assert.AnError).Once()
	clientMock.On("StopCharging", "test-charger").Return(nil).Once().Run(signal(stopped))

	ctrl := newTestController(t, nil, cacheMock, clientMock, mockeddb.NewChargingSessionStorage(t), minCurrentConfig())

	require.NoError(t, ctrl.SetChargepointOfferedCurrent(16))
	require.NoError(t, ctrl.SetChargepointOfferedCurrent(0))
	clk.Add(20 * time.Second)
	require.NoError(t, ctrl.SetChargepointOfferedCurrent(0))
	clk.Add(20 * time.Second)
	awaitDeferred(t, stopped)
}

// A newer pause waits in the channel while the older one is refused, so the mark stays and the next valid value resumes.
func TestController_SetChargepointOfferedCurrent_RefusedPauseKeepsTheMarkOfAWaitingOne(t *testing.T) {
	clk := clock.Mock(time.Date(2026, time.December, 3, 1, 0, 0, 0, time.UTC))
	t.Cleanup(clock.Restore)

	cacheMock := requestedCache(t)
	cacheMock.On("ChargerState").Return(chargepoint.StateCharging, time.Time{}).Maybe()
	cacheMock.On("TotalPower").Return(0.0, time.Time{}).Maybe()
	cacheMock.On("OfferedCurrent").Return(16, time.Time{}).Maybe()

	var ctrl easee.Controller

	refused, stopped := make(chan struct{}, 1), make(chan struct{}, 1)
	clientMock := mockapi.NewClient(t)
	clientMock.On("UpdateDynamicCurrent", "test-charger", float64(16)).Return(nil)
	clientMock.On("StopCharging", "test-charger").Return(assert.AnError).Once().Run(func(mock.Arguments) {
		assert.NoError(t, ctrl.SetChargepointOfferedCurrent(0))
		refused <- struct{}{}
	})
	clientMock.On("StopCharging", "test-charger").Return(nil).Once().Run(signal(stopped))

	ctrl = newTestController(t, nil, cacheMock, clientMock, mockeddb.NewChargingSessionStorage(t), minCurrentConfig())

	require.NoError(t, ctrl.SetChargepointOfferedCurrent(16))
	require.NoError(t, ctrl.SetChargepointOfferedCurrent(0))
	clk.Add(20 * time.Second)
	awaitDeferred(t, refused)
	clk.Add(20 * time.Second)
	awaitDeferred(t, stopped)

	clk.Add(20 * time.Second)
	require.NoError(t, ctrl.SetChargepointOfferedCurrent(16))
	clientMock.AssertNumberOfCalls(t, "UpdateDynamicCurrent", 2)
}

// The bounce's resume waits in the channel, so a sub-minimum value displaces it although the charger no longer charges.
func TestController_SetChargepointOfferedCurrent_SubMinimumDisplacesAWaitingBounceResume(t *testing.T) {
	clk := clock.Mock(time.Date(2026, time.December, 3, 1, 0, 0, 0, time.UTC))
	t.Cleanup(clock.Restore)

	var charging atomic.Bool
	charging.Store(true)

	managerMock := mockedsignalr.NewManager(t)
	managerMock.On("Connected", "test-charger").Return(true, signalr.DisconnectionReason(""))
	managerMock.On("Resync", "test-charger").Maybe()

	cacheMock := mockedcache.NewCache(t)
	cacheMock.On("GridType").Return(types.GridTypeTN, time.Time{})
	cacheMock.On("Phases").Return(3, time.Time{})
	cacheMock.On("PhaseMode").Return(2, time.Time{})
	cacheMock.On("OutputPhaseType").Return(types.PhaseMode(""), time.Time{})
	cacheMock.On("RequestedPhaseMode").Return(types.PhaseMode(""), time.Time{}).Maybe()
	cacheMock.On("SetRequestedPhaseMode", types.PhaseModeNL1, mock.AnythingOfType("time.Time")).Return(true)
	cacheMock.On("SetPhaseMode", 1, time.Time{}).Return(true).Once()
	cacheMock.On("TotalPower").Return(0.0, time.Time{})
	cacheMock.On("ChargerState").Return(func() chargepoint.State {
		if charging.Load() {
			return chargepoint.StateCharging
		}

		return chargepoint.StateReadyToCharge
	}, func() time.Time { return time.Time{} })
	cacheMock.On("MaxCurrent").Return(32, time.Time{})
	cacheMock.On("RequestedOfferedCurrent").Return(16, time.Time{})
	cacheMock.On("SetRequestedOfferedCurrent", mock.Anything, mock.AnythingOfType("time.Time")).Return(true).Maybe()
	cacheMock.On("WaitForOfferedCurrent", mock.Anything, mock.Anything).Return(true).Maybe()

	done := make(chan struct{}, 1)
	clientMock := mockapi.NewClient(t)
	clientMock.On("SetPhaseMode", "test-charger", 1).Return(nil).Once()
	clientMock.On("StopCharging", "test-charger").Return(nil).Twice()
	clientMock.On("StopCharging", "test-charger").Return(nil).Once().Run(signal(done))
	clientMock.On("UpdateDynamicCurrent", "test-charger", float64(16)).Return(nil).Maybe().Run(signal(done))

	ctrl := newTestController(t, managerMock, cacheMock, clientMock, mockeddb.NewChargingSessionStorage(t), minCurrentConfig())

	require.NoError(t, ctrl.SetChargepointOfferedCurrent(0))
	clk.Add(20 * time.Second)
	require.NoError(t, ctrl.SetChargepointPhaseMode(types.PhaseModeNL1))

	charging.Store(false)
	clk.Add(5 * time.Second)
	require.NoError(t, ctrl.SetChargepointOfferedCurrent(0))
	clk.Add(15 * time.Second)
	awaitDeferred(t, done)

	clientMock.AssertNotCalled(t, "UpdateDynamicCurrent", "test-charger", float64(16))
}

func TestController_SetChargepointOfferedCurrent_UserStopIsNotResumed(t *testing.T) {
	clk := clock.Mock(time.Date(2026, time.November, 22, 1, 0, 0, 0, time.UTC))
	t.Cleanup(clock.Restore)

	clientMock := mockapi.NewClient(t)
	clientMock.On("StopCharging", "test-charger").Return(nil).Twice()

	ctrl := newTestController(t, nil, requestedCache(t), clientMock, mockeddb.NewChargingSessionStorage(t), minCurrentConfig())

	require.NoError(t, ctrl.SetChargepointOfferedCurrent(8))
	clk.Add(20 * time.Second)
	require.NoError(t, ctrl.StopChargepointCharging())
	clk.Add(20 * time.Second)

	require.NoError(t, ctrl.SetChargepointOfferedCurrent(14))
	clientMock.AssertNotCalled(t, "UpdateDynamicCurrent", mock.Anything, mock.Anything)
}

// A pause that arrives while a valid write is still on its way stays the adapter's own: the write returning must not
// forget it, or the dedup skips the resume.
// An offered current under 6 A arrives outside the chargepoint service lock. Fails only under -race.
func TestController_SetChargepointOfferedCurrent_ConcurrentCallsDoNotRace(t *testing.T) {
	ctrl := newTestController(t, nil, recentWriteCache(t), mockapi.NewClient(t), mockeddb.NewChargingSessionStorage(t), minCurrentConfig())

	var wg sync.WaitGroup

	for range 2 {
		wg.Go(func() {
			for range 100 {
				assert.NoError(t, ctrl.SetChargepointOfferedCurrent(12))
			}
		})
	}

	wg.Wait()
}

// With no known current every offered current checks the slow-start memory, the ones under 6 A outside the chargepoint
// service lock. Fails only under -race.
func TestController_SetChargepointOfferedCurrent_ConcurrentCallsAfterASessionEndDoNotRace(t *testing.T) {
	cacheMock := mockedcache.NewCache(t)
	cacheMock.On("RequestedOfferedCurrent").Return(0, clock.Now)
	cacheMock.On("SetRequestedOfferedCurrent", 12, mock.AnythingOfType("time.Time")).Return(true)

	clientMock := mockapi.NewClient(t)
	clientMock.On("StopCharging", "test-charger").Return(nil).Once()

	ctrl := newTestController(t, nil, cacheMock, clientMock, mockeddb.NewChargingSessionStorage(t), minCurrentConfig())
	require.NoError(t, ctrl.StopChargepointCharging())

	var wg sync.WaitGroup

	for range 2 {
		wg.Go(func() {
			for range 100 {
				assert.NoError(t, ctrl.SetChargepointOfferedCurrent(12))
			}
		})
	}

	wg.Wait()
}

func TestController_SetChargepointOfferedCurrent_PauseDuringWriteIsStillResumed(t *testing.T) {
	clk := clock.Mock(time.Date(2026, time.November, 23, 1, 0, 0, 0, time.UTC))
	t.Cleanup(clock.Restore)

	done := make(chan struct{}, 1)

	cacheMock := recentWriteCache(t)
	cacheMock.On("SetRequestedOfferedCurrent", mock.Anything, mock.AnythingOfType("time.Time")).Return(true).Twice()
	cacheMock.On("WaitForOfferedCurrent", mock.Anything, mock.Anything).Return(true).Twice()

	var ctrl easee.Controller

	clientMock := mockapi.NewClient(t)
	clientMock.On("UpdateDynamicCurrent", "test-charger", float64(14)).
		Run(func(mock.Arguments) { assert.NoError(t, ctrl.SetChargepointOfferedCurrent(0)) }).Return(nil).Once()
	clientMock.On("StopCharging", "test-charger").Run(signal(done)).Return(nil).Once()
	clientMock.On("UpdateDynamicCurrent", "test-charger", float64(12)).Return(nil).Once()

	ctrl = newTestController(t, nil, cacheMock, clientMock, mockeddb.NewChargingSessionStorage(t), minCurrentConfig())

	require.NoError(t, ctrl.SetChargepointOfferedCurrent(14))
	clk.Add(20 * time.Second)
	awaitDeferred(t, done)
	clk.Add(20 * time.Second)

	require.NoError(t, ctrl.SetChargepointOfferedCurrent(12))
	clientMock.AssertCalled(t, "UpdateDynamicCurrent", "test-charger", float64(12))
}

// requestedCache keeps the requested current, so a start after a held value starts at it.
func requestedCache(t *testing.T) *mockedcache.Cache {
	t.Helper()

	return sessionCache(t, 32, false)
}

func sessionCache(t *testing.T, maxCurrent int, charged bool) *mockedcache.Cache {
	t.Helper()

	requested, requestedAt := 0, time.Time{}

	cacheMock := mockedcache.NewCache(t)
	cacheMock.On("MaxCurrent").Return(maxCurrent, time.Time{}).Maybe()
	cacheMock.On("SessionCharged").Return(charged).Maybe()
	cacheMock.On("RequestedOfferedCurrent").Return(func() int { return requested }, func() time.Time { return requestedAt }).Maybe()
	cacheMock.On("SetRequestedOfferedCurrent", mock.Anything, mock.AnythingOfType("time.Time")).
		Run(func(a mock.Arguments) {
			if at, _ := a.Get(1).(time.Time); !at.Before(requestedAt) {
				requested, requestedAt = a.Int(0), at
			}
		}).Return(true).Maybe()
	cacheMock.On("WaitForOfferedCurrent", mock.Anything, mock.Anything).Return(true).Maybe()

	return cacheMock
}

func TestController_UserStop_HoldsUntilAStart(t *testing.T) {
	clk := clock.Mock(time.Date(2026, time.November, 23, 1, 0, 0, 0, time.UTC))
	t.Cleanup(clock.Restore)

	clientMock := mockapi.NewClient(t)
	clientMock.On("StopCharging", "test-charger").Return(nil).Once()
	clientMock.On("UpdateDynamicCurrent", "test-charger", float64(18)).Return(nil).Once()
	clientMock.On("UpdateDynamicCurrent", "test-charger", float64(20)).Return(nil).Once()

	ctrl := newTestController(t, nil, requestedCache(t), clientMock, mockeddb.NewChargingSessionStorage(t), minCurrentConfig())

	require.NoError(t, ctrl.StopChargepointCharging())
	clk.Add(20 * time.Second)
	require.NoError(t, ctrl.SetChargepointOfferedCurrent(18))
	clientMock.AssertNotCalled(t, "UpdateDynamicCurrent", mock.Anything, mock.Anything)

	clk.Add(20 * time.Second)
	require.NoError(t, ctrl.StartChargepointCharging(&chargepoint.ChargingSettings{}))
	clientMock.AssertCalled(t, "UpdateDynamicCurrent", "test-charger", float64(18))

	clk.Add(20 * time.Second)
	require.NoError(t, ctrl.SetChargepointOfferedCurrent(20))
	clientMock.AssertCalled(t, "UpdateDynamicCurrent", "test-charger", float64(20))
}

func TestController_UserStop_SubMinimumValueSendsNothing(t *testing.T) {
	clk := clock.Mock(time.Date(2026, time.November, 23, 1, 0, 0, 0, time.UTC))
	t.Cleanup(clock.Restore)

	clientMock := mockapi.NewClient(t)
	clientMock.On("StopCharging", "test-charger").Return(nil).Once()

	ctrl := newTestController(t, nil, requestedCache(t), clientMock, mockeddb.NewChargingSessionStorage(t), minCurrentConfig())

	require.NoError(t, ctrl.StopChargepointCharging())
	clk.Add(20 * time.Second)
	require.NoError(t, ctrl.SetChargepointOfferedCurrent(0))
	clk.Add(20 * time.Second)
	require.NoError(t, ctrl.SetChargepointOfferedCurrent(14))

	clientMock.AssertNumberOfCalls(t, "StopCharging", 1)
	clientMock.AssertNotCalled(t, "UpdateDynamicCurrent", mock.Anything, mock.Anything)
}

// Issue 44, the operator on 2026-11-24: "when below minimum, charging should start with initial_charging".
func TestController_UserStop_SubMinimumValueStartsAtTheInitialCurrent(t *testing.T) {
	for _, tt := range []struct {
		name       string
		minCurrent int
		kept       int
		want       float64
	}{
		{"under 6 A", 0, 3, 16},
		{"under a minimum above the initial current", 20, 12, 20},
	} {
		t.Run(tt.name, func(t *testing.T) {
			clk := clock.Mock(time.Date(2026, time.November, 24, 1, 0, 0, 0, time.UTC))
			t.Cleanup(clock.Restore)

			clientMock := mockapi.NewClient(t)
			clientMock.On("StopCharging", "test-charger").Return(nil).Once()
			clientMock.On("UpdateDynamicCurrent", "test-charger", mock.Anything).Return(nil).Once()

			cfg := pacedConfig()
			cfg.MinChargingCurrent = tt.minCurrent
			ctrl := newTestController(t, nil, sessionCache(t, 32, true), clientMock, mockeddb.NewChargingSessionStorage(t), cfg)

			require.NoError(t, ctrl.StopChargepointCharging())
			clk.Add(20 * time.Second)
			require.NoError(t, ctrl.SetChargepointOfferedCurrent(tt.kept))
			clk.Add(20 * time.Second)
			require.NoError(t, ctrl.StartChargepointCharging(&chargepoint.ChargingSettings{Mode: model.ChargingModeNormal}))

			assert.Equal(t, tt.want, clientMock.Calls[len(clientMock.Calls)-1].Arguments.Get(1))
		})
	}
}

func TestController_UserStop_FailedStartKeepsIt(t *testing.T) {
	clk := clock.Mock(time.Date(2026, time.November, 23, 1, 0, 0, 0, time.UTC))
	t.Cleanup(clock.Restore)

	clientMock := mockapi.NewClient(t)
	clientMock.On("StopCharging", "test-charger").Return(nil).Once()
	clientMock.On("UpdateDynamicCurrent", "test-charger", float64(32)).Return(errors.New("refused")).Once()

	ctrl := newTestController(t, nil, requestedCache(t), clientMock, mockeddb.NewChargingSessionStorage(t), minCurrentConfig())

	require.NoError(t, ctrl.StopChargepointCharging())
	clk.Add(20 * time.Second)
	require.Error(t, ctrl.StartChargepointCharging(&chargepoint.ChargingSettings{}))
	clk.Add(20 * time.Second)
	require.NoError(t, ctrl.SetChargepointOfferedCurrent(14))

	clientMock.AssertNumberOfCalls(t, "UpdateDynamicCurrent", 1)
}

func TestController_UserStop_SurvivesARestart(t *testing.T) {
	clk := clock.Mock(time.Date(2026, time.November, 23, 1, 0, 0, 0, time.UTC))
	t.Cleanup(clock.Restore)

	clientMock := mockapi.NewClient(t)
	clientMock.On("StopCharging", "test-charger").Return(nil).Once()

	storage := newSessionStorage(t)

	require.NoError(t, newTestController(t, nil, requestedCache(t), clientMock, storage, minCurrentConfig()).StopChargepointCharging())

	clk.Add(20 * time.Second)
	restarted := newTestController(t, nil, requestedCache(t), clientMock, storage, minCurrentConfig())
	require.NoError(t, restarted.SetChargepointOfferedCurrent(14))

	clientMock.AssertNotCalled(t, "UpdateDynamicCurrent", mock.Anything, mock.Anything)
}

// A stop on a charger already stopped is acted on at once, so a resume from the Easee app ends it.
func TestController_UserStop_ActedWhenTheChargerIsAlreadyStopped(t *testing.T) {
	for _, tt := range []struct {
		state chargepoint.State
		acted bool
	}{
		{chargepoint.StateReadyToCharge, true},
		{chargepoint.StateSuspendedByEV, true},
		{chargepoint.StateFinished, true},
		{chargepoint.StateCharging, false},
		{chargepoint.StateRequesting, false},
		{chargepoint.StateUnknown, false},
	} {
		t.Run(string(tt.state), func(t *testing.T) {
			clientMock := mockapi.NewClient(t)
			clientMock.On("StopCharging", "test-charger").Return(nil).Once()

			cacheMock := mockedcache.NewCache(t)
			cacheMock.On("ChargerState").Return(tt.state, time.Now())
			cacheMock.On("TotalPower").Return(0.0, time.Time{})

			storage := newSessionStorage(t)
			ctrl := newTestController(t, nil, cacheMock, clientMock, storage, minCurrentConfig())
			require.NoError(t, ctrl.StopChargepointCharging())

			stop, err := storage.UserStop("test-charger")
			require.NoError(t, err)
			assert.True(t, stop.On())
			assert.Equal(t, tt.acted, stop.Acted)
		})
	}
}

// The charger still reports charging until Easee acts on the stop; a bounce would resume it.
func TestController_UserStop_PhaseModeDoesNotBounce(t *testing.T) {
	clk := clock.Mock(time.Date(2026, time.November, 23, 1, 0, 0, 0, time.UTC))
	t.Cleanup(clock.Restore)

	clientMock := mockapi.NewClient(t)
	clientMock.On("StopCharging", "test-charger").Return(nil).Once()
	clientMock.On("SetPhaseMode", "test-charger", 1).Return(nil).Once()

	ctrl, c, managerMock := phaseResyncController(t, clientMock)
	managerMock.On("Resync", "test-charger").Maybe()
	c.SetChargerState(chargepoint.StateCharging, clk.Now())

	require.NoError(t, ctrl.StopChargepointCharging())
	clk.Add(20 * time.Second)
	require.NoError(t, ctrl.SetChargepointPhaseMode(types.PhaseModeNL1))
	clk.Add(40 * time.Second)

	clientMock.AssertNumberOfCalls(t, "StopCharging", 1)
	clientMock.AssertNotCalled(t, "UpdateDynamicCurrent", mock.Anything, mock.Anything)
}

// A value under 6 A arrives outside the chargepoint service lock, so a user stop can land between its check and its
// write; the write must not follow the stop, the resume of the adapter's own pause included.
func TestController_SetChargepointOfferedCurrent_StopAfterTheCheckHolds(t *testing.T) {
	for _, paused := range []bool{false, true} {
		t.Run("paused="+strconv.FormatBool(paused), func(t *testing.T) {
			clk := clock.Mock(time.Date(2026, time.November, 23, 1, 0, 0, 0, time.UTC))
			t.Cleanup(clock.Restore)

			var ctrl easee.Controller

			written := make(chan struct{}, 1)

			cacheMock := mockedcache.NewCache(t)
			cacheMock.On("MaxCurrent").Return(32, time.Time{}).
				Run(func(mock.Arguments) { assert.NoError(t, ctrl.StopChargepointCharging()) }).Once()
			cacheMock.On("RequestedOfferedCurrent").Return(0, time.Time{}).Maybe()
			cacheMock.On("SetRequestedOfferedCurrent", 12, mock.AnythingOfType("time.Time")).Return(true).Maybe()
			cacheMock.On("WaitForOfferedCurrent", 12, mock.Anything).Return(true).Maybe()

			clientMock := mockapi.NewClient(t)
			clientMock.On("StopCharging", "test-charger").Return(nil)
			clientMock.On("UpdateDynamicCurrent", "test-charger", float64(12)).Run(signal(written)).Return(nil).Maybe()

			ctrl = newTestController(t, nil, cacheMock, clientMock, newSessionStorage(t), pacedConfig())

			if paused {
				require.NoError(t, ctrl.SetChargepointOfferedCurrent(0))
				clk.Add(20 * time.Second)
			}

			require.NoError(t, ctrl.SetChargepointOfferedCurrent(12))
			clk.Add(20 * time.Second)

			select {
			case <-written:
				t.Fatal("the write went out after the user stop")
			case <-time.After(50 * time.Millisecond):
			}
		})
	}
}

// A valid value that arrives while the pause is still on its way must already see the pause as the adapter's own, or
// the dedup skips it and the charger stays paused.
func TestController_SetChargepointOfferedCurrent_ValueDuringPauseResumes(t *testing.T) {
	clk := clock.Mock(time.Date(2026, time.November, 23, 1, 0, 0, 0, time.UTC))
	t.Cleanup(clock.Restore)

	written := make(chan struct{}, 1)

	cacheMock := recentWriteCache(t)
	cacheMock.On("SetRequestedOfferedCurrent", 12, mock.AnythingOfType("time.Time")).Return(true).Maybe()
	cacheMock.On("WaitForOfferedCurrent", 12, mock.Anything).Return(true).Maybe()

	var ctrl easee.Controller

	clientMock := mockapi.NewClient(t)
	clientMock.On("StopCharging", "test-charger").
		Run(func(mock.Arguments) { assert.NoError(t, ctrl.SetChargepointOfferedCurrent(12)) }).Return(nil).Once()
	clientMock.On("UpdateDynamicCurrent", "test-charger", float64(12)).Run(signal(written)).Return(nil).Once()

	ctrl = newTestController(t, nil, cacheMock, clientMock, mockeddb.NewChargingSessionStorage(t), minCurrentConfig())

	require.NoError(t, ctrl.SetChargepointOfferedCurrent(0))
	clk.Add(20 * time.Second)
	awaitDeferred(t, written)
}

// Issue 42, reversed by the operator on 2026-11-24: the initial charging current is for a session start, not a resume.
func TestController_StartChargepointCharging_ResumeAfterAPauseKeepsTheBalancedCurrent(t *testing.T) {
	for _, mode := range []string{"", model.ChargingModeNormal} {
		t.Run("mode "+mode, func(t *testing.T) {
			clk := clock.Mock(time.Date(2026, time.November, 24, 1, 0, 0, 0, time.UTC))
			t.Cleanup(clock.Restore)

			clientMock := mockapi.NewClient(t)
			clientMock.On("UpdateDynamicCurrent", "test-charger", mock.Anything).Return(nil)
			clientMock.On("StopCharging", "test-charger").Return(nil).Once()

			ctrl := newTestController(t, nil, sessionCache(t, 32, true), clientMock, mockeddb.NewChargingSessionStorage(t), pacedConfig())

			require.NoError(t, ctrl.SetChargepointOfferedCurrent(7))
			clk.Add(20 * time.Second)
			require.NoError(t, ctrl.StopChargepointCharging())
			clk.Add(20 * time.Second)
			require.NoError(t, ctrl.StartChargepointCharging(&chargepoint.ChargingSettings{Mode: mode}))

			clientMock.AssertNumberOfCalls(t, "UpdateDynamicCurrent", 2)
			assert.Equal(t, float64(7), clientMock.Calls[len(clientMock.Calls)-1].Arguments.Get(1))
		})
	}
}

// The operator, 2026-11-24, to match Zaptec: whether or not the session charged.
func TestController_StartChargepointCharging_AfterTheAdapterPauseStartsAtTheInitialCurrent(t *testing.T) {
	tests := []struct {
		name       string
		minimum    int
		maxCurrent int
		before     int
		charged    bool
		want       float64
	}{
		{name: "10A before the pause", maxCurrent: 32, before: 10, want: 16},
		{name: "10A before the pause in a session that charged", maxCurrent: 32, before: 10, charged: true, want: 16},
		{name: "20A before the pause", maxCurrent: 32, before: 20, charged: true, want: 16},
		{name: "a minimum above the charger maximum", minimum: 10, maxCurrent: 8, before: 12, charged: true, want: 8},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			clk := clock.Mock(time.Date(2026, time.November, 24, 1, 0, 0, 0, time.UTC))
			t.Cleanup(clock.Restore)

			clientMock := mockapi.NewClient(t)
			clientMock.On("UpdateDynamicCurrent", "test-charger", mock.Anything).Return(nil)
			clientMock.On("StopCharging", "test-charger").Return(nil).Once()

			cfg := pacedConfig()
			cfg.MinChargingCurrent = tt.minimum
			ctrl := newTestController(t, nil, sessionCache(t, tt.maxCurrent, tt.charged), clientMock, mockeddb.NewChargingSessionStorage(t), cfg)

			require.NoError(t, ctrl.SetChargepointOfferedCurrent(tt.before))
			clk.Add(20 * time.Second)
			require.NoError(t, ctrl.SetChargepointOfferedCurrent(3))
			clk.Add(20 * time.Second)
			require.NoError(t, ctrl.StartChargepointCharging(&chargepoint.ChargingSettings{}))

			clientMock.AssertNumberOfCalls(t, "UpdateDynamicCurrent", 2)
			assert.Equal(t, tt.want, clientMock.Calls[len(clientMock.Calls)-1].Arguments.Get(1))
		})
	}
}

// "Unplugging is session finished so session specific values should be reset to default" (the operator, 2026-11-24).
func TestController_EndSession_ForgetsTheAdapterPause(t *testing.T) {
	for _, unplugged := range []bool{true, false} {
		t.Run(strconv.FormatBool(unplugged), func(t *testing.T) {
			clk := clock.Mock(time.Date(2026, time.November, 24, 1, 0, 0, 0, time.UTC))
			t.Cleanup(clock.Restore)

			cacheMock := requestedCache(t)

			clientMock := mockapi.NewClient(t)
			clientMock.On("UpdateDynamicCurrent", "test-charger", mock.Anything).Return(nil)
			clientMock.On("StopCharging", "test-charger").Return(nil).Once()

			ctrl := newTestController(t, nil, cacheMock, clientMock, mockeddb.NewChargingSessionStorage(t), pacedConfig())

			require.NoError(t, ctrl.SetChargepointOfferedCurrent(10))
			clk.Add(20 * time.Second)
			require.NoError(t, ctrl.SetChargepointOfferedCurrent(3))

			// The handler's clear at the session end.
			cacheMock.SetRequestedOfferedCurrent(0, clk.Now())
			ctrl.EndSession(unplugged)

			clk.Add(20 * time.Second)
			require.NoError(t, ctrl.StartChargepointCharging(&chargepoint.ChargingSettings{}))
			assert.Equal(t, float64(32), clientMock.Calls[len(clientMock.Calls)-1].Arguments.Get(1))
		})
	}
}

// A write still waiting would put the finished session's current back into the cache. A charger that is only offline
// or completed keeps the car, so it still gets the hub's last command.
func TestController_EndSession_UnpluggedDropsAWaitingWrite(t *testing.T) {
	for _, tt := range []struct {
		name      string
		unplugged bool
		sent      int
	}{
		{"unplugged", true, 1},
		{"offline", false, 2},
	} {
		t.Run(tt.name, func(t *testing.T) {
			clk := clock.Mock(time.Date(2026, time.November, 24, 1, 0, 0, 0, time.UTC))
			t.Cleanup(clock.Restore)

			written := make(chan struct{}, 2)

			clientMock := mockapi.NewClient(t)
			clientMock.On("UpdateDynamicCurrent", "test-charger", mock.Anything).Return(nil).Run(signal(written))

			ctrl := newTestController(t, nil, requestedCache(t), clientMock, mockeddb.NewChargingSessionStorage(t), pacedConfig())

			require.NoError(t, ctrl.SetChargepointOfferedCurrent(10))
			clk.Add(5 * time.Second)
			require.NoError(t, ctrl.SetChargepointOfferedCurrent(7))

			ctrl.EndSession(tt.unplugged)
			clk.Add(20 * time.Second)

			if !tt.unplugged {
				awaitDeferred(t, written)
			}

			clientMock.AssertNumberOfCalls(t, "UpdateDynamicCurrent", tt.sent)
		})
	}
}

func TestController_EndSession_UnpluggedDropsAWaitingPhaseBounce(t *testing.T) {
	clk := clock.Mock(time.Date(2026, time.November, 24, 1, 0, 0, 0, time.UTC))
	t.Cleanup(clock.Restore)

	managerMock, cacheMock := chargingCharger(t, 16, 0, 32)
	cacheMock.On("SetRequestedOfferedCurrent", mock.Anything, mock.AnythingOfType("time.Time")).Return(true)
	cacheMock.On("WaitForOfferedCurrent", 10, mock.Anything).Return(true).Once()

	clientMock := mockapi.NewClient(t)
	clientMock.On("SetPhaseMode", "test-charger", 1).Return(nil).Once()
	clientMock.On("UpdateDynamicCurrent", "test-charger", float64(10)).Return(nil).Once()

	ctrl := newTestController(t, managerMock, cacheMock, clientMock, mockeddb.NewChargingSessionStorage(t), pacedConfig())

	require.NoError(t, ctrl.SetChargepointOfferedCurrent(10))
	clk.Add(5 * time.Second)
	require.NoError(t, ctrl.SetChargepointPhaseMode(types.PhaseModeNL1))

	ctrl.EndSession(true)
	clk.Add(15 * time.Second)
	clk.Add(20 * time.Second)

	clientMock.AssertNotCalled(t, "StopCharging", "test-charger")
	clientMock.AssertNumberOfCalls(t, "UpdateDynamicCurrent", 1)
}

func TestController_EndSession_BeatsAFailedCommand(t *testing.T) {
	for _, tt := range []struct {
		name    string
		current int
	}{
		{"resume", 10},
		{"repeated pause", 2},
	} {
		t.Run(tt.name, func(t *testing.T) {
			clk := clock.Mock(time.Date(2026, time.November, 24, 1, 0, 0, 0, time.UTC))
			t.Cleanup(clock.Restore)

			cacheMock := requestedCache(t)
			// A repeated pause is sent only to a charger that charges (issue 32).
			cacheMock.On("ChargerState").Return(chargepoint.StateCharging, time.Time{}).Maybe()
			cacheMock.On("TotalPower").Return(0.0, time.Time{}).Maybe()

			var ctrl easee.Controller

			unplug := func(mock.Arguments) {
				ctrl.EndSession(true)
				cacheMock.SetRequestedOfferedCurrent(0, clk.Now())
			}

			clientMock := mockapi.NewClient(t)
			clientMock.On("UpdateDynamicCurrent", "test-charger", float64(10)).Return(nil).Once()
			clientMock.On("StopCharging", "test-charger").Return(nil).Once()

			if tt.current < 6 {
				clientMock.On("StopCharging", "test-charger").Return(assert.AnError).Once().Run(unplug)
			} else {
				clientMock.On("UpdateDynamicCurrent", "test-charger", float64(10)).Return(assert.AnError).Once().Run(unplug)
			}

			clientMock.On("UpdateDynamicCurrent", "test-charger", mock.Anything).Return(nil).Once()

			ctrl = newTestController(t, nil, cacheMock, clientMock, mockeddb.NewChargingSessionStorage(t), pacedConfig())

			require.NoError(t, ctrl.SetChargepointOfferedCurrent(10))
			clk.Add(20 * time.Second)
			require.NoError(t, ctrl.SetChargepointOfferedCurrent(3))
			clk.Add(20 * time.Second)
			require.Error(t, ctrl.SetChargepointOfferedCurrent(tt.current))

			clk.Add(20 * time.Second)
			require.NoError(t, ctrl.StartChargepointCharging(&chargepoint.ChargingSettings{}))
			assert.Equal(t, float64(32), clientMock.Calls[len(clientMock.Calls)-1].Arguments.Get(1))
		})
	}
}

func TestController_EndSession_BeatsASlowStartBeingSent(t *testing.T) {
	clk := clock.Mock(time.Date(2026, time.November, 24, 1, 0, 0, 0, time.UTC))
	t.Cleanup(clock.Restore)

	cacheMock := requestedCache(t)

	var ctrl easee.Controller

	clientMock := mockapi.NewClient(t)
	clientMock.On("UpdateDynamicCurrent", "test-charger", float64(8)).Return(nil).Once().Run(func(mock.Arguments) {
		clk.Add(time.Second)
		ctrl.EndSession(false)
		cacheMock.SetRequestedOfferedCurrent(0, clk.Now())
	})
	clientMock.On("UpdateDynamicCurrent", "test-charger", mock.Anything).Return(nil).Once()

	cfg := pacedConfig()
	cfg.SlowChargingCurrentInAmperes = 8
	ctrl = newTestController(t, nil, cacheMock, clientMock, mockeddb.NewChargingSessionStorage(t), cfg)

	require.NoError(t, ctrl.StartChargepointCharging(&chargepoint.ChargingSettings{Mode: model.ChargingModeSlow}))

	clk.Add(time.Second)
	cacheMock.SetRequestedOfferedCurrent(7, clk.Now())

	clk.Add(time.Minute)
	require.NoError(t, ctrl.StartChargepointCharging(&chargepoint.ChargingSettings{}))
	assert.Equal(t, float64(16), clientMock.Calls[len(clientMock.Calls)-1].Arguments.Get(1))
}

func TestController_EndSession_KeepsTheClearAgainstAWriteInFlight(t *testing.T) {
	clk := clock.Mock(time.Date(2026, time.November, 24, 1, 0, 0, 0, time.UTC))
	t.Cleanup(clock.Restore)

	cacheMock := requestedCache(t)

	clientMock := mockapi.NewClient(t)
	clientMock.On("UpdateDynamicCurrent", "test-charger", float64(7)).Return(nil).Once().Run(func(mock.Arguments) {
		clk.Add(time.Second)
		cacheMock.SetRequestedOfferedCurrent(0, clk.Now())
	})
	clientMock.On("UpdateDynamicCurrent", "test-charger", mock.Anything).Return(nil).Once()

	ctrl := newTestController(t, nil, cacheMock, clientMock, mockeddb.NewChargingSessionStorage(t), pacedConfig())

	require.NoError(t, ctrl.SetChargepointOfferedCurrent(7))

	clk.Add(time.Minute)
	require.NoError(t, ctrl.StartChargepointCharging(&chargepoint.ChargingSettings{}))
	assert.Equal(t, float64(32), clientMock.Calls[len(clientMock.Calls)-1].Arguments.Get(1))
}

func TestController_EndSession_ForgetsTheSlowStart(t *testing.T) {
	clk := clock.Mock(time.Date(2026, time.November, 24, 1, 0, 0, 0, time.UTC))
	t.Cleanup(clock.Restore)

	written := make(chan struct{}, 3)
	cacheMock := requestedCache(t)

	clientMock := mockapi.NewClient(t)
	clientMock.On("UpdateDynamicCurrent", "test-charger", mock.Anything).Return(nil).Run(signal(written))

	cfg := pacedConfig()
	cfg.SlowChargingCurrentInAmperes = 8
	ctrl := newTestController(t, nil, cacheMock, clientMock, mockeddb.NewChargingSessionStorage(t), cfg)

	require.NoError(t, ctrl.StartChargepointCharging(&chargepoint.ChargingSettings{Mode: model.ChargingModeSlow}))
	<-written

	clk.Add(5 * time.Second)
	require.NoError(t, ctrl.SetChargepointOfferedCurrent(7))

	cacheMock.SetRequestedOfferedCurrent(0, clk.Now())
	ctrl.EndSession(false)
	clk.Add(20 * time.Second)
	awaitDeferred(t, written)

	clk.Add(time.Minute)
	require.NoError(t, ctrl.StartChargepointCharging(&chargepoint.ChargingSettings{}))
	assert.Equal(t, float64(16), clientMock.Calls[len(clientMock.Calls)-1].Arguments.Get(1))
}

// A write the channel deferred was answered as accepted; Easee refusing it later answers the command again, with its corid.
// The report's sentence names no charger serial, also when the failure carries no code.
// A resp_to that does not parse gets no report: the failure is only logged.
func TestController_DeferredFailureAnswersTheCommand(t *testing.T) {
	for name, tc := range map[string]struct {
		failure error
		respTo  string
		code    fimptype.ErrorCodeT
	}{
		"device_refused":     {failure: router.NewError(fimptype.ErrorCodeDeviceRefused, "Easee refused the request", nil), code: fimptype.ErrorCodeDeviceRefused},
		"internal":           {failure: errors.New("get token err: not logged in"), code: fimptype.ErrorCodeInternal},
		"unparsable resp_to": {failure: errors.New("get token err: not logged in"), respTo: "pt:j1/not-a-topic"},
	} {
		t.Run(name, func(t *testing.T) {
			clk := clock.Mock(time.Date(2026, time.September, 20, 1, 0, 0, 0, time.UTC))
			t.Cleanup(clock.Restore)

			cacheMock := mockedcache.NewCache(t)
			cacheMock.On("MaxCurrent").Return(32, time.Time{})
			cacheMock.On("RequestedOfferedCurrent").Return(0, time.Time{})
			cacheMock.On("SetRequestedOfferedCurrent", 10, mock.AnythingOfType("time.Time")).Return(true)
			cacheMock.On("WaitForOfferedCurrent", 10, mock.Anything).Return(true)

			clientMock := mockapi.NewClient(t)
			clientMock.On("UpdateDynamicCurrent", "test-charger", float64(10)).Return(nil).Once()
			failed := make(chan struct{})
			clientMock.On("UpdateDynamicCurrent", "test-charger", float64(12)).Return(tc.failure).Once().
				Run(func(mock.Arguments) { close(failed) })

			sessionStorage := mockeddb.NewChargingSessionStorage(t)
			keepUserStop(sessionStorage)

			published := make(chan *fimpgo.FimpMessage, 1)
			ctrl := easee.NewController(mockedsignalr.NewManager(t), clientMock, "test-charger", cacheMock,
				config.NewService(fakes.NewConfigStorage(t, pacedConfig(), config.Factory)), sessionStorage,
				func() types.PhaseMode { return types.PhaseModeNL3 },
				func(_ *fimpgo.Address, msg *fimpgo.FimpMessage) error { published <- msg; return nil })
			t.Cleanup(ctrl.Teardown)

			require.NoError(t, ctrl.SetChargepointOfferedCurrent(10))

			addr, err := fimpgo.NewAddressFromString("pt:j1/mt:cmd/rt:dev/rn:easee/ad:1/sv:chargepoint/ad:1")
			require.NoError(t, err)

			request := &fimpgo.Message{
				Topic:   addr.Serialize(),
				Addr:    addr,
				Payload: fimpgo.NewIntMessage(chargepoint.CmdCurrentSessionSetCurrent, chargepoint.Chargepoint, 12, nil, nil, nil),
			}
			request.Payload.ResponseToTopic = tc.respTo

			ctrl.Bind(request)
			require.NoError(t, ctrl.SetChargepointOfferedCurrent(12))
			ctrl.Unbind(request)

			clk.Add(20 * time.Second)

			if tc.code == "" {
				<-failed
				ctrl.Teardown()
				assert.Empty(t, published)

				return
			}

			select {
			case msg := <-published:
				assert.Equal(t, "evt.error.report", msg.Interface)
				assert.Equal(t, tc.code.Str(), msg.Value)
				assert.Equal(t, request.Payload.UID, msg.CorrelationID)
				assert.NotContains(t, msg.Properties["msg"], "test-charger")
			case <-time.After(5 * time.Second):
				t.Fatal("the deferred failure was not answered")
			}
		})
	}
}

func TestController_DisconnectedIsUnavailable(t *testing.T) {
	t.Parallel()

	manager := mockedsignalr.NewManager(t)
	manager.On("Connected", "test-charger").Return(false, signalr.DisconnectionReason("lost"))

	ctrl := newTestController(t, manager, mockedcache.NewCache(t), mockapi.NewClient(t), mockeddb.NewChargingSessionStorage(t), nil)

	_, err := ctrl.ChargepointStateReport()

	var coded *router.Error
	require.ErrorAs(t, err, &coded)
	assert.Equal(t, fimptype.ErrorCodeUnavailable, coded.Code)
}
