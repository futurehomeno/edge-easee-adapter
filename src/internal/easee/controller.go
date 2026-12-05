package easee

import (
	"errors"
	"fmt"
	"math"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/futurehomeno/cliffhanger/adapter/service/alarm"
	"github.com/futurehomeno/cliffhanger/adapter/service/chargepoint"
	"github.com/futurehomeno/cliffhanger/adapter/service/numericmeter"
	"github.com/futurehomeno/cliffhanger/adapter/service/parameters"
	"github.com/futurehomeno/cliffhanger/router"
	"github.com/futurehomeno/cliffhanger/types"
	"github.com/futurehomeno/fimpgo"
	"github.com/futurehomeno/fimpgo/fimptype"
	"github.com/michalkurzeja/go-clock"
	log "github.com/sirupsen/logrus"

	"github.com/futurehomeno/edge-easee-adapter/internal/api"
	"github.com/futurehomeno/edge-easee-adapter/internal/cache"
	"github.com/futurehomeno/edge-easee-adapter/internal/config"
	"github.com/futurehomeno/edge-easee-adapter/internal/db"
	"github.com/futurehomeno/edge-easee-adapter/internal/model"
	"github.com/futurehomeno/edge-easee-adapter/internal/signalr"
)

const maxCurrentValue = 32

// resyncDelay gives the charger time to act on a command, well inside energy-guard's 60s wait.
const resyncDelay = 15 * time.Second

var extendedReportMapping = map[numericmeter.Value]func(cache.Cache) (float64, time.Time){
	numericmeter.ValueCurrentPhase1: cache.Cache.Phase1Current,
	numericmeter.ValueCurrentPhase2: cache.Cache.Phase2Current,
	numericmeter.ValueCurrentPhase3: cache.Cache.Phase3Current,
	numericmeter.ValuePowerImport:   cache.Cache.TotalPower,
	numericmeter.ValueEnergyImport:  cache.Cache.LifetimeEnergy,
}

type Controller interface {
	chargepoint.Controller
	chargepoint.AdjustablePhaseModeController
	chargepoint.AdjustableMaxCurrentController
	chargepoint.AdjustableOfferedCurrentController
	chargepoint.CableLockAwareController
	parameters.Controller
	numericmeter.Reporter
	numericmeter.ExtendedReporter
	alarm.Reporter
	UpdateState(chargerID string, state *State) error
	EndSession(unplugged bool)
	Teardown()
	// Bind makes request the command a deferred write answers when Easee refuses it later; Unbind ends it.
	Bind(request *fimpgo.Message)
	Unbind(request *fimpgo.Message)
}

func NewController(
	manager signalr.Manager,
	client api.Client,
	chargerID string,
	cache cache.Cache,
	cfgService *config.Service,
	sessionStorage db.ChargingSessionStorage,
	persistedPhase func() types.PhaseMode,
	publish func(*fimpgo.Address, *fimpgo.FimpMessage) error,
) Controller {
	return &controller{
		client:         client,
		manager:        manager,
		cache:          cache,
		cfgService:     cfgService,
		chargerID:      chargerID,
		sessionStorage: sessionStorage,
		persistedPhase: persistedPhase,
		publish:        publish,
	}
}

type controller struct {
	client         api.Client
	manager        signalr.Manager
	cache          cache.Cache
	cfgService     *config.Service
	chargerID      string
	sessionStorage db.ChargingSessionStorage
	persistedPhase func() types.PhaseMode
	publish        func(*fimpgo.Address, *fimpgo.FimpMessage) error
	// bound serialises the commands of one charger from Bind to Unbind; request is guarded by pace.
	bound   sync.Mutex
	request *fimpgo.Message
	// Guarded by pace.
	clamp [2]int
	// When the running session was started in slow mode; zero when it was not. Guarded by pace, like clamp.
	slowSince time.Time
	// The last phase mode Easee accepted and when. It only vetoes skipping a target the cache
	// already holds; the cache stays the only record of the charger's mode.
	sentPhase   int
	sentPhaseAt time.Time

	// Easee ignores a dynamic-current write that reaches the charger within ~20s of the
	// previous one, or of a stop, although the cloud accepts it. Every such write goes through
	// this channel: sent at once on a quiet channel, otherwise stored in the single slot and
	// sent at sentAt + OfferedCurrentWaitTime. A newer command replaces the payload and never
	// moves that deadline.
	pace    sync.Mutex
	sentAt  time.Time
	pending *chargerCommand
	// followUp is sent one wait time after pending. Only a session restart sets it: its pause and
	// resume are always within one window of each other, so through a single slot one of the two
	// is always lost - dropping the resume leaves the charger paused for good, dropping the pause
	// means the mode never applies. A later command discards both halves rather than pausing with
	// no resume to follow, or resuming at a current the hub has since superseded.
	followUp *chargerCommand
	// stopTimer cancels the armed deferred send. Held as a closure rather than the timer so the
	// indirect benbjohnson/clock type this package never otherwise names stays out of the graph.
	stopTimer func() bool
	// inFlight counts sends that have released pace but have not yet finished. stopTimer only
	// cancels a send that has not fired; one that already won the race for pace against Teardown
	// is past the point clearing pending can stop it, so Teardown waits this out instead to keep
	// its "nothing more will reach the charger" guarantee true for a send already in progress.
	inFlight sync.WaitGroup
	// stopResync cancels the pending re-sync and resyncAt is when it runs, both guarded by pace.
	stopResync func() bool
	resyncAt   time.Time
	// offeredPause marks a pause made for a sub-minimum offered current, which the next valid one resumes. Atomic: a
	// session end clears it from the observation path.
	offeredPause atomic.Bool
	// sessionEnds counts session ends, so a command running across one does not put back what the end forgot.
	sessionEnds atomic.Uint64
	// closed is set by Teardown. The router runs messages concurrently, so a command for the
	// deleted charger can still arrive; it must not be sent, nor Add to inFlight under its Wait.
	closed bool
}

type chargerCommand struct {
	stop    bool
	start   bool
	current int
	request *fimpgo.Message
}

func (c chargerCommand) String() string {
	if c.stop {
		return "stop"
	}

	return fmt.Sprintf("set_current %d", c.current)
}

// dispatch sends cmd now or stores it, reporting which. Stamped on the attempt rather than on
// success: a call that timed out may still have reached Easee.
func (c *controller) dispatch(cmd chargerCommand) (bool, error) {
	return c.dispatchPair(cmd, nil)
}

// dispatchPair stores cmd, and follow after it, as one unit: nothing can interleave between the
// two halves. The charger acts on whatever it last heard, so the slot always keeps the newest
// command whatever its kind - a stop displaces a stored write and a write displaces a stored stop.
// This supersedes #162, under which a stop could not be displaced: a balancing refresh inside the
// window now cancels a pause, an emergency pause among them, because nothing on this path tells one
// stop from another.
func (c *controller) dispatchPair(cmd chargerCommand, follow *chargerCommand) (bool, error) {
	c.pace.Lock()

	if c.closed {
		c.pace.Unlock()

		return false, errors.New("charger removed")
	}

	// Checked again in one step with taking the channel, so a user stop landing after the caller's check wins. A start
	// clears it first.
	if !cmd.stop {
		if stopped, err := c.userStopped(); err != nil || stopped {
			c.pace.Unlock()

			return false, err
		}
	}

	// The only pair is a phase-mode bounce, best effort like its pause failing at once, and the phase-lock re-send
	// bounces from the observation path while another command may be bound: it answers no command.
	if follow == nil {
		cmd.request = c.request
	}

	if c.pending != nil {
		// Both halves of a stored pair go, so name the follow-up too: without it a discarded
		// resume leaves no trace and "why did the resume never fire" is unanswerable from logs.
		preempted := c.pending.String()
		if c.followUp != nil {
			preempted += " + " + c.followUp.String()
		}

		log.Infof("[%s] %s preempts %s", c.chargerID, cmd, preempted)

		// A write displacing a stored start still starts the charger, so it inherits the start's re-sync.
		cmd.start = cmd.start || (!cmd.stop && c.pending.start)
	}

	if c.pending == nil && clock.Since(c.sentAt) >= c.cfgService.OfferedCurrentWaitTime() {
		c.sentAt = clock.Now()

		// A pair's first half goes out now, but its second still has to wait a full window, so
		// arm the timer before releasing the lock rather than leaving the follow-up unscheduled.
		if follow != nil {
			c.pending = follow
			c.stopTimer = clock.AfterFunc(c.cfgService.OfferedCurrentWaitTime(), c.sendPending).Stop
		}

		c.inFlight.Add(1)
		c.pace.Unlock()

		err := c.send(cmd)
		if err != nil && follow != nil {
			c.clearFollowUp(follow)
		}

		return true, err
	}

	delay := c.cfgService.OfferedCurrentWaitTime() - clock.Since(c.sentAt)
	if c.pending == nil {
		c.stopTimer = clock.AfterFunc(delay, c.sendPending).Stop
	}

	c.pending = &cmd
	c.followUp = follow
	c.pace.Unlock()

	log.Infof("[%s] %s, delayed %s", c.chargerID, cmd, delay.Round(time.Second))

	return false, nil
}

// Teardown cancels a deferred send. cmd.thing.delete disconnects the thing, and a timer armed
// before it would otherwise issue StopCharging or UpdateDynamicCurrent for a charger the hub no
// longer owns. Clearing the slot stops a send that has not yet fired; a send that already won
// the race for pace against this call is past the point clearing pending can stop, so Teardown
// waits for it to finish instead - outside the lock, since that send needs pace to hand back.
func (c *controller) Teardown() {
	c.pace.Lock()

	c.dropPending()

	if c.stopResync != nil {
		c.stopResync()
	}

	c.closed = true

	c.pace.Unlock()

	c.inFlight.Wait()
}

// EndSession forgets the adapter's own pause and the slow start at every session end, even when a waiting write puts a
// current back into the cache afterwards. An unplugged car also drops a write or phase bounce still waiting in the
// channel: sent later, it would put the finished session's current back into the cache. A charger that is only offline
// or completed keeps the car, so the hub's last command, a cut or a bounce's resume, still goes out.
func (c *controller) EndSession(unplugged bool) {
	c.offeredPause.Store(false)

	c.pace.Lock()
	defer c.pace.Unlock()

	c.slowSince = time.Time{}
	// Counted after the clears: a command that reads the new count has seen them.
	c.sessionEnds.Add(1)

	if !unplugged {
		return
	}

	if c.pending != nil {
		log.Infof("[%s] Car unplugged, %s dropped", c.chargerID, c.pending)
	}

	c.dropPending()
}

// dropPending empties the channel's slot; the caller holds pace.
func (c *controller) dropPending() {
	if c.stopTimer != nil {
		c.stopTimer()
		c.stopTimer = nil
	}

	c.pending = nil
	c.followUp = nil
}

// clearFollowUp drops a pair's second half when the first never reached Easee. Armed before the
// send so the resume cannot be left unscheduled, it would otherwise fire on its own - half an
// atomic pair - and hold the slot for a window against the next write. A command that preempted
// the pair in the meantime keeps the slot.
func (c *controller) clearFollowUp(follow *chargerCommand) {
	c.pace.Lock()
	defer c.pace.Unlock()

	if c.pending == follow {
		c.dropPending()
	}
}

// pendingDiffers reports whether the slot holds a current this write would supersede.
// RequestedOfferedCurrent is stamped only on a send, so the dedup compares against the last
// value on the wire: without this, a write matching that value is dropped while a newer,
// different one stays in the slot and reaches the charger at the deadline instead.
//
// A stored stop always counts as differing: a stop leaves current at zero, so comparing on the
// value alone would read it as a pending 0A write and let the dedup swallow the write that is
// meant to displace it - making displacement depend on which current the write carries.
func (c *controller) pendingDiffers(current int) bool {
	c.pace.Lock()
	defer c.pace.Unlock()

	return c.pending != nil && (c.pending.stop || c.pending.current != current)
}

// forgetEndedSlowSession drops the memory of a slow start once its session has ended: the end
// clears the cached current, later than the start. A slow start still waiting in the channel or
// being sent has not written the cached current, so its time is older than the start, unless the
// previous session's end lands meanwhile (issue 39).
func (c *controller) forgetEndedSlowSession() time.Time {
	c.pace.Lock()
	defer c.pace.Unlock()

	if requested, at := c.cache.RequestedOfferedCurrent(); requested <= 0 && at.After(c.slowSince) {
		c.slowSince = time.Time{}
	}

	return c.slowSince
}

func (c *controller) clampToMax(current int, requested bool) int {
	limit, _ := c.cache.MaxCurrent()
	if limit == 0 {
		limit = maxCurrentValue
	}

	if !requested {
		return min(current, limit)
	}

	c.pace.Lock()
	defer c.pace.Unlock()

	if current <= limit {
		c.clamp = [2]int{}

		return current
	}

	if clamp := [2]int{current, limit}; clamp != c.clamp {
		c.clamp = clamp
		log.Warnf("[%s] Clamp offered current %dA to max %dA", c.chargerID, current, limit)
	}

	return limit
}

// send releases the inFlight slot its caller took under pace.
func (c *controller) send(cmd chargerCommand) error {
	defer c.inFlight.Done()

	var err error

	// Stamped when the write leaves, so a session end cleared while Easee answers stays the newer value.
	at := clock.Now()

	if cmd.stop {
		err = c.client.StopCharging(c.chargerID)
	} else if err = c.client.UpdateDynamicCurrent(c.chargerID, float64(cmd.current)); err == nil {
		c.cache.SetRequestedOfferedCurrent(cmd.current, at)
	}

	if err == nil && (cmd.stop || cmd.start) {
		c.scheduleResync(true)
	}

	return err
}

// scheduleResync re-reads the charger once it has had time to act on a command. Easee's stream can
// stop carrying the state change a start or stop causes (#178), and Easee can accept a phase mode
// the charger never applies: no echo follows, and only the replay puts the real mode back, without
// which every repeat of that request is skipped. A phase mode does not postpone a pending re-sync:
// phase sets are not paced, so a run of them would hold it back past energy guard's wait.
func (c *controller) scheduleResync(postpone bool) {
	c.pace.Lock()
	defer c.pace.Unlock()

	if c.closed || (!postpone && clock.Now().Before(c.resyncAt)) {
		return
	}

	if c.stopResync != nil {
		c.stopResync()
	}

	c.resyncAt = clock.Now().Add(resyncDelay)
	c.stopResync = clock.AfterFunc(resyncDelay, func() { c.manager.Resync(c.chargerID) }).Stop
}

// sendPending runs on the timer goroutine. The command that stored the payload has already
// answered, so the outcome is log-only: the echo shows up in the SignalR-driven reports.
func (c *controller) sendPending() {
	c.pace.Lock()

	cmd := c.pending
	c.pending = nil
	c.stopTimer = nil

	if cmd == nil {
		c.pace.Unlock()

		return
	}

	// Promote the pair's second half before releasing the lock, so a command arriving now
	// displaces the follow-up rather than slipping in ahead of it.
	promoted := c.followUp
	if promoted != nil {
		c.pending = promoted
		c.followUp = nil
		c.stopTimer = clock.AfterFunc(c.cfgService.OfferedCurrentWaitTime(), c.sendPending).Stop
	}

	sentAt := clock.Now()
	c.sentAt = sentAt
	c.inFlight.Add(1)
	c.pace.Unlock()

	err := c.send(*cmd)
	if err != nil {
		// A refused pause must not suppress the next one, unless a newer command, another pause or a bounce's resume,
		// waits or was sent since: that one decides whether the charger is paused.
		c.pace.Lock()
		if cmd.stop && c.pending == nil && c.sentAt.Equal(sentAt) {
			c.offeredPause.Store(false)
		}
		c.pace.Unlock()

		c.answer(cmd, err)

		// The pair's first half never reached Easee, so its promoted second half must not go
		// out alone - the same cleanup the immediate-send path does.
		if promoted != nil {
			c.clearFollowUp(promoted)
		}

		return
	}

	// The echo often lands past CurrentWaitDuration; the next send cannot leave within the window anyway.
	if !cmd.stop && !c.cache.WaitForOfferedCurrent(cmd.current, c.cfgService.OfferedCurrentWaitTime()) {
		log.Warnf("[%s] Deferred %s was not echoed back by the charger", c.chargerID, cmd)
	}
}

// answer sends the late error report to the command the deferred write came from; the report logs it.
func (c *controller) answer(cmd *chargerCommand, err error) {
	if cmd.request == nil {
		log.Errorf("[%s] Deferred %s failed: %v", c.chargerID, cmd, err)

		return
	}

	report := router.NewErrorReport(cmd.request, fmt.Errorf("deferred %s: %w", cmd, err))
	if report == nil {
		return
	}

	if pubErr := c.publish(report.Addr, report.Payload); pubErr != nil {
		log.Errorf("[%s] Publish error report err: %v", c.chargerID, pubErr)
	}
}

func (c *controller) Bind(request *fimpgo.Message) {
	c.bound.Lock()
	c.pace.Lock()
	c.request = request
	c.pace.Unlock()
}

func (c *controller) Unbind(request *fimpgo.Message) {
	c.pace.Lock()
	defer c.pace.Unlock()

	if c.request == request {
		c.request = nil
		c.bound.Unlock()
	}
}

func (c *controller) SetParameter(p *parameters.Parameter) error {
	if p.ID != model.CableAlwaysLockedParameter {
		return fmt.Errorf("parameter: %v not supported", p.ID)
	}

	val, err := p.BoolValue()
	if err != nil {
		return err
	}

	if err := c.client.SetCableAlwaysLocked(c.chargerID, val); err != nil {
		return err
	}

	// Seeded optimistically: cliffhanger answers cmd.param.set with a forced report, which the
	// reporting cache cannot suppress, so without this it echoes the old value and corrects
	// itself only once the observation lands. The seed bypasses the ordering guard rather than
	// picking a timestamp: time.Now() is the hub's clock and would suppress an observation
	// carrying Easee's, while the zero time would itself be rejected against a populated cache.
	c.cache.SeedCableAlwaysLocked(val)

	return nil
}

func (c *controller) GetParameter(id string) (*parameters.Parameter, error) {
	if id != model.CableAlwaysLockedParameter {
		return nil, fmt.Errorf("parameter: %v not supported", id)
	}

	alwaysLocked, _ := c.cache.CableAlwaysLocked()

	return parameters.NewBoolParameter(id, alwaysLocked), nil
}

func (c *controller) GetParameterSpecifications() ([]*parameters.ParameterSpecification, error) {
	return []*parameters.ParameterSpecification{
		parameterSpecificationCableAlwaysLocked(),
	}, nil
}

func (c *controller) ChargepointCableLockReport() (*chargepoint.CableReport, error) {
	if err := c.checkConnection(); err != nil {
		return nil, err
	}

	locked, _ := c.cache.CableLocked()
	report := chargepoint.CableReport{CableLock: locked}

	if !locked {
		zero := 0
		report.CableCurrent = &zero

		return &report, nil
	}

	if cable, cableTime := c.cache.CableCurrent(); !cableTime.IsZero() && cable >= 0 {
		report.CableCurrent = &cable
	}

	return &report, nil
}

func (c *controller) ChargepointPhaseModeReport() (types.PhaseMode, error) {
	if err := c.checkConnection(); err != nil {
		return "", err
	}

	outputPhase, outputPhaseSet := c.cache.OutputPhaseType()

	// A mode we requested ourselves outranks the output phase until the charger reports a
	// newer one: outputPhase goes unassigned between sessions and handleOutPhase drops that
	// observation, so the cached value survives as a stale echo of the previous session.
	if requested, requestedAt := c.cache.RequestedPhaseMode(); requested != "" && requestedAt.After(outputPhaseSet) && c.requestStillHolds(requested, requestedAt) {
		return requested, nil
	}

	if outputPhase != "" && !c.outputPhaseStale(outputPhase, outputPhaseSet) {
		return outputPhase, nil
	}

	// outputPhase is unassigned when not charging
	state := State{}
	if err := c.UpdateState(c.chargerID, &state); err != nil {
		return "", err
	}

	modes := model.SupportedPhaseModes(state.GridType, state.PhaseMode, state.Phases)

	// Some models leave the internal mode unset; answer from what the inclusion report advertises,
	// read as auto - a single leg would let energy guard load the other two.
	unset := state.PhaseMode == 0
	if unset {
		modes = model.SettablePhaseModes(state.GridType, state.Phases)
	}

	if len(modes) > 0 {
		// The auto row ends with the multi-phase mode, which is what the setter maps a
		// three-phase request onto. Reporting modes[0] here would answer a request the user
		// just made with a single leg whenever the cache is empty - after an adapter restart.
		if unset || state.PhaseMode == model.EaseePhaseModeAuto {
			return modes[len(modes)-1], nil
		}

		// The cache is empty after a restart; the persisted phase keeps the report on the
		// leg the charger last used.
		if persisted := c.persistedPhase(); slices.Contains(modes, persisted) {
			return persisted, nil
		}

		return modes[0], nil
	}

	return "", router.NewError(fimptype.ErrorCodeUnavailable, "unable to map phase modes", fmt.Errorf("charger_id=%s grid_type=%s phases=%d internal_phase_mode=%d",
		c.chargerID, state.GridType, state.Phases, state.PhaseMode))
}

// requestStillHolds reports whether the charger is still set to the mode we asked for. A
// newer internal phase mode that maps to something else means it was changed elsewhere, so
// the request stops outranking the charger's own state - nothing else ever clears it.
func (c *controller) requestStillHolds(requested types.PhaseMode, requestedAt time.Time) bool {
	internal, internalAt := c.cache.PhaseMode()
	if !internalAt.After(requestedAt) {
		return true
	}

	gridType, _ := c.cache.GridType()
	phases, _ := c.cache.Phases()

	target, err := model.ToEaseePhaseMode(gridType, phases, requested, c.lock3())

	return err == nil && target == internal
}

// outputPhaseStale reports whether the cached leg predates an internal phase mode that no longer
// covers it. Nothing ever clears outputPhase, so without this an internal mode changed elsewhere -
// in the Easee app - republishes the leg of the previous session. A charging charger keeps its
// leg: Easee applies a new mode only at a session boundary, so the leg in use is still the old one.
func (c *controller) outputPhaseStale(outputPhase types.PhaseMode, outputPhaseSet time.Time) bool {
	internal, internalAt := c.cache.PhaseMode()
	if !internalAt.After(outputPhaseSet) {
		return false
	}

	gridType, _ := c.cache.GridType()
	phases, _ := c.cache.Phases()

	if slices.Contains(model.SupportedPhaseModes(gridType, internal, phases), outputPhase) {
		return false
	}

	return !c.charging()
}

func (c *controller) lock3() bool {
	if !c.cfgService.UseLocked3Phases() {
		return false
	}

	state, _ := c.cache.ChargerState()

	return model.SessionInProgress(state)
}

func (c *controller) charging() bool {
	state, _ := c.ChargepointStateReport()

	return state == chargepoint.StateCharging
}

func (c *controller) SetChargepointPhaseMode(mode types.PhaseMode) error {
	if err := c.checkConnection(); err != nil {
		return err
	}

	gridType, _ := c.cache.GridType()
	phases, _ := c.cache.Phases()

	target, err := model.ToEaseePhaseMode(gridType, phases, mode, c.lock3())
	if err != nil {
		return err
	}

	// A grid offering a single mode has nothing to switch between, yet sup_phase_modes still
	// has to advertise it - the property gates evt.phase_mode.report too. Flipping the internal
	// mode here would bounce a charging session for a change nothing can observe.
	if len(model.SettablePhaseModes(gridType, phases)) < 2 {
		return nil
	}

	current, internalAt := c.cache.PhaseMode()

	// An older echo, a replay or a change made elsewhere can move the cache off the last send
	// while the charger may still apply it. Until the re-sync has replayed the real mode, only a
	// repeat of that send is a no-op.
	unsettled := target != c.sentPhase && clock.Now().Sub(c.sentPhaseAt) < resyncDelay
	if target == current && !unsettled {
		// Nothing to send: Easee stores "one phase", not a chosen leg. Skip the record only
		// while a live observation says which leg is actually in use - the charger picks
		// it, so a request outranking that observation would report a leg it is not on.
		// An idle charger is on no leg at all: its cached value is left over from a
		// finished session, and outputPhaseStale keeps it only because no internal mode
		// change has happened since. Without the record, a mode the charger never echoes
		// (NL1 -> NL2) leaves the report republishing the old leg and the UI reverting
		// the user's choice.
		outputPhase, outputPhaseSet := c.cache.OutputPhaseType()
		if outputPhase == "" || c.outputPhaseStale(outputPhase, outputPhaseSet) || !c.charging() {
			c.cache.SetRequestedPhaseMode(c.legToRecord(mode, gridType, phases), c.recordAt(outputPhaseSet, internalAt))

			return nil
		}

		// The live leg answers the report on its own, but only while it outranks what is
		// already recorded. A three-phase request from the previous balance tick is stamped
		// after it, so re-record the leg over that request rather than leaving it to win.
		if requested, requestedAt := c.cache.RequestedPhaseMode(); requested != "" &&
			requestedAt.After(outputPhaseSet) && c.requestStillHolds(requested, requestedAt) {
			c.cache.SetRequestedPhaseMode(c.legToRecord(mode, gridType, phases), requestedAt.Add(time.Millisecond))
		}

		return nil
	}

	if err := c.client.SetPhaseMode(c.chargerID, target); err != nil {
		return err
	}

	c.sentPhase, c.sentPhaseAt = target, clock.Now()

	// A request landing before the echo must see this target. The replaced observation's timestamp
	// lets any newer observation still win, whatever the hub clock says.
	c.cache.SetPhaseMode(target, internalAt)

	_, outputPhaseSet := c.cache.OutputPhaseType()

	c.cache.SetRequestedPhaseMode(c.legToRecord(mode, gridType, phases), c.recordAt(outputPhaseSet, internalAt))

	// A power reading stamped at or after the disconnect still reads as charging.
	if state, _ := c.cache.ChargerState(); c.charging() && state != chargepoint.StateDisconnected {
		return c.restartForPhaseMode(target)
	}

	// Not for a bounce: its stop and resume re-sync once sent, and a re-sync armed here would run
	// before a stop the window stored.
	c.scheduleResync(false)

	return nil
}

// recordAt stamps a record in the observation clock rather than the hub's: the request is only
// ever compared against SignalR timestamps, so a skewed hub clock would otherwise let a live
// observation outrank a fresh request, or keep a stale request winning after the charger moved on.
func (c *controller) recordAt(outputPhaseSet, internalAt time.Time) time.Time {
	at := outputPhaseSet
	if internalAt.After(at) {
		at = internalAt
	}

	// A re-recorded leg is stamped off an older request, so it can already outrank both
	// observations; the cache drops a record stamped behind it and the report keeps the leg.
	if existing, existingAt := c.cache.RequestedPhaseMode(); existing != "" && existingAt.After(at) {
		at = existingAt
	}

	return at.Add(time.Millisecond)
}

// legToRecord substitutes the leg the charger is known to use for a single-phase request naming
// a different one. The charger picks its leg, not the hub, so the report must name it rather than
// echo the request: the hub learns the leg only from that mismatch, and echoing leaves it
// re-requesting a leg the charger is not on. Recorded rather than left unrecorded,
// because the record is what outranks the other answers - a leftover three-phase request from
// the previous balance tick, or the multi-phase leg of a running auto session, both of which
// would otherwise reach the forced report instead. A leg persisted under another topology is no
// evidence about this one.
func (c *controller) legToRecord(mode types.PhaseMode, gridType types.GridType, phases int) types.PhaseMode {
	if mode.EffectivePhasesCnt() != 1 {
		return mode
	}

	known := c.persistedPhase()

	// The leg the charger is delivering on right now outranks the stored one, which lags it
	// until its queued write has run and for good when that write failed or was dropped:
	// substituting the stale store there would name a leg the charger is demonstrably not on,
	// and the hub would learn that as its fixed phase.
	if outputPhase, outputPhaseSet := c.cache.OutputPhaseType(); outputPhase.EffectivePhasesCnt() == 1 &&
		!c.outputPhaseStale(outputPhase, outputPhaseSet) && c.charging() {
		known = outputPhase
	}

	if known.EffectivePhasesCnt() == 1 && known != mode &&
		slices.Contains(model.SettablePhaseModes(gridType, phases), known) {
		return known
	}

	return mode
}

// restartForPhaseMode bounces an in-progress session, because the charger applies a new
// phase mode only at a session boundary: to protect its relays a session completes on the phase
// configuration it started with. Failing to pause is not fatal - the mode is stored and takes
// effect on the next session anyway. The pause and the resume go into the channel as one pair, so
// the resume cannot be lost against its own pause and the bounce never ends with the charger
// paused.
func (c *controller) restartForPhaseMode(target int) error {
	// The bounce's resume would lift a user stop Easee has not acted on yet.
	if userStopped, err := c.userStopped(); err != nil || userStopped {
		c.scheduleResync(false)

		return err
	}

	// Read before the stop: the session-finished observation clears the cached value
	// asynchronously, so afterwards it may no longer describe the session being bounced.
	resume, _ := c.cache.RequestedOfferedCurrent()

	// Only this adapter writes RequestedOfferedCurrent, so it is empty after a restart even
	// though the session is still running. OfferedCurrent is the charger's own observation of
	// what it is delivering, so it describes that session; falling straight through to
	// MaxCurrent would resume a 6A session at 32A - the silent raise this whole path avoids.
	if resume <= 0 {
		resume, _ = c.cache.OfferedCurrent()
	}

	if resume <= 0 {
		resume, _ = c.cache.MaxCurrent()
	}

	// setOfferedCurrent only clamps the upper bound, so a zero would "resume" the session at
	// 0A and report success while the charger stays paused.
	if resume <= 0 {
		return fmt.Errorf("phase mode set to %d, but no current is known to resume at", target)
	}

	// Resumed at the session's own current rather than through StartChargepointCharging, which
	// knows no cached current after an adapter restart and would start at the max current.
	if _, err := c.dispatchPair(chargerCommand{stop: true}, &chargerCommand{start: true, current: c.clampToMax(resume, false)}); err != nil {
		log.Warnf("[%s] Phase mode set, but pausing to apply it failed: %v", c.chargerID, err)

		return nil
	}

	return nil
}

func (c *controller) SetChargepointMaxCurrent(current int) error {
	err := c.client.UpdateMaxCurrent(c.chargerID, float64(current))
	if err != nil {
		return err
	}

	wait := c.cfgService.CurrentWaitDuration()
	if !c.cache.WaitForMaxCurrent(current, wait) {
		log.Warnf("[%s] Max current %dA not echoed back within %s", c.chargerID, current, wait)
	}

	return nil
}

func (c *controller) ChargepointMaxCurrentReport() (int, error) {
	if err := c.checkConnection(); err != nil {
		return 0, err
	}

	current, _ := c.cache.MaxCurrent()

	return current, nil
}

// SetChargepointOfferedCurrent pauses below min_charging_current. Easee resumes on any dynamic-current write, so the
// resume of the adapter's own pause only bypasses the dedup, which would otherwise skip the pre-pause value, and under
// a user stop the value is only kept for the next start.
func (c *controller) SetChargepointOfferedCurrent(current int) error {
	c.forgetEndedSlowSession()

	userStopped, err := c.userStopped()
	if err != nil {
		return err
	}

	if userStopped {
		c.cache.SetRequestedOfferedCurrent(current, clock.Now())

		return nil
	}

	ends := c.sessionEnds.Load()

	if current < c.cfgService.MinChargingCurrent() {
		// Owned before the send: a value arriving during it must resume.
		owned := c.offeredPause.Swap(true)
		// A command waiting in the channel, a bounce's resume among them, would act after the pause: displace it.
		if owned && !c.pendingDiffers(current) && cache.ReportedState(c.cache) != chargepoint.StateCharging {
			return nil
		}

		if _, err := c.dispatch(chargerCommand{stop: true}); err != nil {
			c.offeredPause.Store(owned && c.sessionEnds.Load() == ends)

			return err
		}

		return nil
	}

	// Taken before the write: a pause arriving during it must stay set.
	resume := c.offeredPause.Swap(false)

	sent, confirmed, err := c.setOfferedCurrent(current, resume)
	if err != nil {
		if resume && c.sessionEnds.Load() == ends {
			c.offeredPause.Store(true)
		}

		return err
	}

	// Info, not Warn: the echo often lands after CurrentWaitDuration.
	if !confirmed {
		log.Infof("[%s] Offered current %dA not echoed back within %s", c.chargerID, sent, c.cfgService.CurrentWaitDuration())
	}

	return nil
}

// setOfferedCurrent is the shared implementation behind SetChargepointOfferedCurrent and the
// Start path. When force is true the recent-value dedup is bypassed - this matters for
// (re)starting a stopped session, where the charger needs the UpdateDynamicCurrent call to
// resume charging even if the cached value matches what was sent before the stop.
//
// The bool reports whether the charger echoed the new current back over SignalR within
// CurrentWaitDuration; a deferred write counts as confirmed, its echo is checked by the
// deferred send. Callers that need to know the change actually landed check it.
func (c *controller) setOfferedCurrent(current int, force bool) (int, bool, error) {
	current = c.clampToMax(current, !force)

	if !force && !c.pendingDiffers(current) {
		lastValue, lastSet := c.cache.RequestedOfferedCurrent()
		skip := current == lastValue

		// Past the window the echo decides: Easee clears the dynamic current when the charger reboots or is unplugged.
		// A reboot during a stream outage shows only in the replay after the reconnect, so until then it is rewritten.
		if skip && clock.Since(lastSet) >= c.cfgService.OfferedCurrentWaitTime() {
			echo, _ := c.cache.OfferedCurrent()
			skip = echo == current && c.checkConnection() == nil
		}

		if skip {
			return current, true, nil
		}
	}

	sent, err := c.dispatch(chargerCommand{start: force, current: current})
	if err != nil {
		return current, false, err
	}

	if !sent {
		return current, true, nil
	}

	return current, c.cache.WaitForOfferedCurrent(current, c.cfgService.CurrentWaitDuration()), nil
}

func (c *controller) StartChargepointCharging(settings *chargepoint.ChargingSettings) error {
	mode := strings.ToLower(settings.Mode)
	slow := mode == model.ChargingModeSlow

	// A start without a mode may be a load balancer resuming the session it paused, so it keeps
	// the session's mode.
	ends := c.sessionEnds.Load()
	slowSince := c.forgetEndedSlowSession()

	startCurrent, _ := c.cache.RequestedOfferedCurrent()

	if mode != "" {
		slowSince = time.Time{}

		if slow {
			slowSince = clock.Now()
		}
	}

	switch {
	case slowSince.IsZero() && (c.offeredPause.Load() || startCurrent > 0 && startCurrent < c.cfgService.MinChargingCurrent()):
		startCurrent = max(c.cfgService.InitialChargingCurrent(), c.cfgService.MinChargingCurrent())
	case startCurrent > 0 && startCurrent < c.cfgService.MinChargingCurrent():
		// A slow session: exempt from the initial current only (issue 53).
		startCurrent = c.cfgService.MinChargingCurrent()
	case startCurrent <= 0:
		// A cached offered current of 0 means "unknown" - either no load balancer ever set one, or
		// the session-finished observation cleared it - so the charger starts at the user's max.
		// Both read 0 until the first observation after a restart seeds them, which is not a
		// charger that cannot charge: fall back to the same ceiling setOfferedCurrent clamps to,
		// rather than refusing to start while the REST API is reachable.
		startCurrent, _ = c.cache.MaxCurrent()
		if startCurrent <= 0 {
			startCurrent = maxCurrentValue
		}
	case slowSince.IsZero() && !c.cache.SessionCharged():
		// Some cars need the higher current to start; the balancer adjusts it afterwards. A resume keeps the current
		// in force, so a balancer's resume does not start above its budget (issue 42).
		startCurrent = max(startCurrent, c.cfgService.InitialChargingCurrent())
	}

	if slow {
		if slowCurrent := c.cfgService.SlowChargingCurrentInAmperes(); slowCurrent > 0 {
			startCurrent = int(math.Round(slowCurrent))
		}
	}

	if startCurrent == 0 {
		return errors.New("invalid start current")
	}

	stop, err := c.sessionStorage.UserStop(c.chargerID)
	if err != nil {
		return err
	}

	if err := c.sessionStorage.SetUserStop(c.chargerID, db.UserStop{}); err != nil {
		return err
	}

	startCurrent = c.clampToMax(startCurrent, false)

	// resume charging request is not used because it clears dynamic current value.
	// update current will resume charging. Bypass the dedup - if the user pressed Start
	// within OfferedCurrentWaitTime of a Stop the cached value still matches startCurrent
	// (cache is only cleared async via the SignalR session-finished observation), and
	// dedup-suppressing the call would leave the charger stopped.
	_, confirmed, err := c.setOfferedCurrent(startCurrent, true)
	if err != nil {
		return errors.Join(err, c.sessionStorage.SetUserStop(c.chargerID, stop))
	}

	c.offeredPause.Store(false)

	c.pace.Lock()
	if c.sessionEnds.Load() == ends {
		c.slowSince = slowSince
	}
	c.pace.Unlock()

	// A paused charger can take well over CurrentWaitDuration to act on the resume, and waiting
	// longer here would hold the service lock a stop or a lower current needs. Easee accepted
	// the write; the state report shows whether the charger resumed.
	if !confirmed {
		log.Infof("[%s] Start at %dA not echoed back within %s", c.chargerID, startCurrent, c.cfgService.CurrentWaitDuration())
	}

	return nil
}

func (c *controller) StopChargepointCharging() error {
	c.offeredPause.Store(false)

	// A charger already stopped will not report a stop: its next charging is the user's resume.
	acted := model.IsStoppedState(cache.ReportedState(c.cache))
	if err := c.sessionStorage.SetUserStop(c.chargerID, db.UserStop{At: clock.Now(), Acted: acted}); err != nil {
		return err
	}

	_, err := c.dispatch(chargerCommand{stop: true})

	return err
}

func (c *controller) userStopped() (bool, error) {
	stop, err := c.sessionStorage.UserStop(c.chargerID)

	return stop.On(), err
}

func (c *controller) ChargepointCurrentSessionReport() (*chargepoint.SessionReport, error) {
	if err := c.checkConnection(); err != nil {
		return nil, err
	}

	energy, _ := c.cache.EnergySession()
	offeredCurrent, _ := c.cache.OfferedCurrent()

	if maxCurrent, _ := c.cache.MaxCurrent(); maxCurrent > 0 {
		offeredCurrent = min(offeredCurrent, maxCurrent)
	}

	// Cliffhanger stamps offered_current on every session report, so gating it on an open
	// session row publishes 0 for a charger that is offering current - energy-guard then
	// anchors its ramp on that zero.
	ret := chargepoint.SessionReport{
		SessionEnergy:  energy,
		OfferedCurrent: offeredCurrent,
	}

	sessions, err := c.sessionStorage.LatestSessionsByChargerID(c.chargerID)
	if err != nil {
		return nil, err
	}

	if latest := sessions.Latest(); latest != nil {
		ret.StartedAt = latest.Start
		ret.FinishedAt = latest.Stop
	}

	if prev := sessions.Previous(); prev != nil {
		ret.PreviousSessionEnergy = prev.Energy
	}

	return &ret, nil
}

func (c *controller) AlarmReport(event string) (*alarm.Report, error) {
	if err := c.checkConnection(); err != nil {
		return nil, err
	}

	status := alarm.StatusDeactivate

	if c.cache.AlarmActive(event) {
		status = alarm.StatusActivate
	}

	return &alarm.Report{Event: event, Status: status}, nil
}

func (c *controller) ChargepointStateReport() (chargepoint.State, error) {
	if err := c.checkConnection(); err != nil {
		return "", err
	}

	return cache.ReportedState(c.cache), nil
}

func (c *controller) MeterReport(unit numericmeter.Unit) (float64, error) {
	if err := c.checkConnection(); err != nil {
		return 0, err
	}

	switch unit { //nolint:exhaustive
	case numericmeter.UnitW:
		power, _ := c.cache.TotalPower()

		return power, nil
	case numericmeter.UnitKWh:
		energy, timestamp := c.cache.LifetimeEnergy()

		if timestamp.IsZero() {
			return 0, errors.New("energy value not updated")
		}

		return energy, nil
	default:
		return 0, fmt.Errorf("unsupported unit: %s", unit)
	}
}

func (c *controller) MeterExtendedReport(values numericmeter.Values) (numericmeter.ValuesReport, error) {
	if err := c.checkConnection(); err != nil {
		return nil, err
	}

	ret := make(numericmeter.ValuesReport, len(values))

	for _, value := range values {
		read, ok := extendedReportMapping[value]
		if !ok {
			continue
		}

		v, timestamp := read(c.cache)

		// Lifetime energy is the one value with no meaningful zero: never having observed it
		// must leave it out of the report rather than report 0 kWh.
		if value == numericmeter.ValueEnergyImport && timestamp.IsZero() {
			continue
		}

		ret[value] = v
	}

	return ret, nil
}

func (c *controller) UpdateState(chargerID string, state *State) error {
	configErr := c.updateChargerConfigState(chargerID, state)
	siteErr := c.updateChargerSiteState(chargerID, state)

	return errors.Join(configErr, siteErr)
}

func (c *controller) updateChargerConfigState(chargerID string, state *State) error {
	cfg, err := c.client.ChargerConfig(chargerID)
	if err != nil {
		if state.IsConfigUpdateNeeded() {
			return fmt.Errorf("failed to fetch a charger config ID %s: %w", chargerID, err)
		}

		log.Warnf("[%s] Fetch charger config, stored topology kept: %v", chargerID, err)

		return nil
	}

	gridType, phases := cfg.DetectedPowerGridType.ToFimpGridType()

	// Zero phases is the absence of a topology, not a new one: an undetected grid yields ("", 0)
	// and the two wiring-fault types yield (TN, 0) / (IT, 0). Persisting any of them deletes
	// phases and sup_phase_modes from the props the next thing creation builds, so cliffhanger
	// rejects every cmd.phase_mode.set and energy guard drops the charger from phase balancing -
	// and because this state is what creation reads, a restart during a fault outlives the fault.
	// The signalR handler refuses the same reading; the alarm is the report for this case.
	if phases == 0 {
		return nil
	}

	state.GridType = gridType
	state.Phases = phases
	state.DetectedGridType = cfg.DetectedPowerGridType
	state.PhaseMode = cfg.PhaseMode

	return nil
}

func (c *controller) updateChargerSiteState(chargerID string, state *State) error {
	siteInfo, err := c.client.ChargerSiteInfo(chargerID)
	if err != nil {
		if state.IsSiteUpdateNeeded() {
			return fmt.Errorf("failed to fetch a charger site info ID %s: %w", chargerID, err)
		}

		log.Warnf("[%s] Fetch charger site info, stored max current kept: %v", chargerID, err)

		return nil
	}

	state.SupportedMaxCurrent = min(int(math.Round(siteInfo.RatedCurrent)), maxCurrentValue)

	return nil
}

func (c *controller) checkConnection() error {
	connected, reason := c.manager.Connected(c.chargerID)
	if !connected {
		return router.NewError(fimptype.ErrorCodeUnavailable, "charger is not connected to Easee",
			fmt.Errorf("charger %s: %s", c.chargerID, reason))
	}

	return nil
}
