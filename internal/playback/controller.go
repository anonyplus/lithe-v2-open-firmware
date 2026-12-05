// Package playback joins trusted producer sessions, PCM ownership and source
// policy. Current registrations are lab candidates, not physical receivers.
package playback

import (
	"context"
	"errors"
	"regexp"
	"sync"
	"sync/atomic"
	"time"

	"speakerplatform/internal/pcm"
	"speakerplatform/internal/receiver"
	"speakerplatform/internal/source"
)

var ErrInput = errors.New("invalid registered playback producer")
var ErrEvidence = errors.New("producer evidence is not bound to the owned session")
var name = regexp.MustCompile(`^[A-Za-z0-9_-]{1,64}$`)
var instance = regexp.MustCompile(`^[a-f0-9]{32}$`)

// Handle identifies a native media session as well as its receiver process.
// Process readiness alone cannot establish session routing or playback.
type Handle struct {
	Process receiver.Token `json:"process"`
	Session string         `json:"session"`
}

func (h Handle) valid() bool {
	return name.MatchString(h.Process.ID) && instance.MatchString(h.Process.Instance) && h.Process.Generation > 0 && name.MatchString(h.Session)
}

type StartRequest struct {
	Lease   source.Ticket
	Session source.Session
	Format  pcm.Format
	Input   *Input
}
type Started struct {
	Lease  source.Ticket
	Handle Handle
	Format pcm.Format
	Routed bool
}
type Stopped struct {
	Handle  Handle
	Stopped bool
}

// Producer is trusted registration code, not an HTTP-supplied executable or raw
// callback. Start must bind routing to this request/handle; listening is not
// Routed. Stop must quiesce that exact session and await its producer work.
// Samples may reach output only through Input. Idle is read-only and cannot
// stop an unidentified native owner. Uncertain operations are never retried.
type Producer interface {
	Idle(context.Context) (bool, error)
	Start(context.Context, StartRequest) (Started, error)
	Stop(context.Context, Handle) (Stopped, error)
}
type Registration struct {
	Source   source.Source
	Format   pcm.Format
	Producer Producer
	Scope    string
	// PrepareOutput configures a temporary hardware profile for this session.
	// The restore callback runs after output release. Return it even on an
	// error if a partial configuration still needs to be restored.
	PrepareOutput func(context.Context, source.Session) (restore func() error, err error)
}
type Binding struct {
	Lease          source.Ticket  `json:"lease"`
	Session        source.Session `json:"session"`
	Handle         Handle         `json:"handle"`
	HandleVerified bool           `json:"handle_verified"`
	PCM            pcm.Token      `json:"pcm"`
	Phase          string         `json:"phase"`
}
type Snapshot struct {
	Scope   string          `json:"scope"`
	Policy  source.Snapshot `json:"policy"`
	PCM     pcm.Snapshot    `json:"pcm"`
	Binding *Binding        `json:"binding"`
}
type active struct {
	binding         Binding
	input           *Input
	producer        Producer
	failed          bool
	earlyHandle     Handle
	stopping        bool
	outputOpened    bool
	startDispatched bool
	restoreOutput   func() error
}
type adapter struct {
	mu            sync.Mutex
	engine        *pcm.Engine
	registrations map[source.Source]Registration
	order         []source.Source
	active        *active
	busy          atomic.Bool
	lost          func(source.Ticket)
}
type Controller struct {
	runner    *source.Runner
	adapter   *adapter
	admission AdmissionChecker
	busy      atomic.Bool
}

// AdmissionChecker validates whether an incoming source session is permitted
// by system policy (e.g. software receiver availability or AUX exclusive mode).
type AdmissionChecker interface {
	CheckAdmission(src source.Source) error
}

func New(bootID string, engine *pcm.Engine, registrations []Registration) (*Controller, error) {
	return NewObserved(bootID, engine, registrations, nil)
}

// NewObserved creates a Controller with an optional state change observer.
func NewObserved(bootID string, engine *pcm.Engine, registrations []Registration, onChange func(source.Snapshot)) (*Controller, error) {
	if engine == nil || len(registrations) == 0 || len(registrations) > 6 {
		return nil, ErrInput
	}
	a := &adapter{engine: engine, registrations: make(map[source.Source]Registration)}
	for _, r := range registrations {
		switch r.Source {
		case source.AirPlay, source.Cast, source.Spotify, source.Bluetooth, source.AUX, source.Announcement:
		default:
			return nil, ErrInput
		}
		if r.Producer == nil || r.Format.FrameBytes() == 0 || r.Scope != "lab_candidate" {
			return nil, ErrInput
		}
		if _, exists := a.registrations[r.Source]; exists {
			return nil, ErrInput
		}
		a.registrations[r.Source] = r
		a.order = append(a.order, r.Source)
	}
	runner, err := source.NewObservedRunner(bootID, a, onChange)
	if err != nil {
		return nil, err
	}
	a.lost = func(lease source.Ticket) { _ = runner.OwnerLost(lease) }
	return &Controller{runner: runner, adapter: a}, nil
}

// Runner returns the underlying source runner.
func (c *Controller) Runner() *source.Runner {
	return c.runner
}
func (c *Controller) Snapshot() Snapshot {
	c.adapter.mu.Lock()
	var binding *Binding
	if c.adapter.active != nil {
		v := c.adapter.active.binding
		binding = &v
	}
	c.adapter.mu.Unlock()
	return Snapshot{Scope: "lab_candidate", Policy: c.runner.Snapshot(), PCM: c.adapter.engine.Snapshot(), Binding: binding}
}
func (c *Controller) run(fn func() (source.Snapshot, error)) (source.Snapshot, error) {
	if !c.busy.CompareAndSwap(false, true) {
		return c.runner.Snapshot(), source.ErrBusy
	}
	defer c.busy.Store(false)
	return fn()
}
func (c *Controller) Reconcile(ctx context.Context, deadline time.Time) (source.Snapshot, error) {
	return c.run(func() (source.Snapshot, error) { return c.runner.Reconcile(ctx, deadline) })
}

// SetAdmissionChecker binds an admission checker to validate incoming source sessions.
func (c *Controller) SetAdmissionChecker(checker AdmissionChecker) {
	c.adapter.mu.Lock()
	defer c.adapter.mu.Unlock()
	c.admission = checker
}

// AdmissionChecker returns the attached admission checker, if any.
func (c *Controller) AdmissionChecker() AdmissionChecker {
	c.adapter.mu.Lock()
	defer c.adapter.mu.Unlock()
	return c.admission
}

func (c *Controller) Select(ctx context.Context, s source.Session, takeover bool, deadline time.Time) (source.Snapshot, error) {
	if _, exists := c.adapter.registrations[s.Source]; !exists {
		return c.runner.Snapshot(), ErrInput
	}
	c.adapter.mu.Lock()
	checker := c.admission
	c.adapter.mu.Unlock()
	if checker != nil {
		if err := checker.CheckAdmission(s.Source); err != nil {
			return c.runner.Snapshot(), err
		}
	}
	return c.run(func() (source.Snapshot, error) { return c.runner.Select(ctx, s, takeover, deadline) })
}
func (c *Controller) Release(ctx context.Context, lease source.Ticket, deadline time.Time) (source.Snapshot, error) {
	return c.run(func() (source.Snapshot, error) { return c.runner.Release(ctx, lease, deadline) })
}

// ReleaseEnded releases a session that finished its audio on its own. It is the
// same verified Stop path as an explicit release: the producer must confirm its
// worker exited and the PCM engine must prove output release. A producer may
// report the end before Start's handle is verified, so a bounded retry covers
// that window; it never invents release evidence.
func (c *Controller) ReleaseEnded(ctx context.Context, lease source.Ticket, handle Handle, deadline time.Time) (source.Snapshot, error) {
	if ctx == nil || handle.Session == "" || lease.Sequence == 0 {
		return c.runner.Snapshot(), source.ErrInput
	}
	if !time.Now().Before(deadline) || time.Until(deadline) > 15*time.Second {
		return c.runner.Snapshot(), source.ErrInput
	}
	var lastErr error
	for attempt := 0; attempt < 25; attempt++ {
		a := c.adapter
		a.mu.Lock()
		owner := a.active
		if owner == nil || owner.binding.Lease != lease {
			a.mu.Unlock()
			// Already released, or never owned here: nothing to do and nothing to claim.
			return c.runner.Snapshot(), nil
		}
		if owner.binding.HandleVerified && owner.binding.Handle != handle {
			a.mu.Unlock()
			return c.runner.Snapshot(), source.ErrStale
		}
		a.mu.Unlock()

		snap, err := c.Release(ctx, lease, deadline)
		if err == nil {
			return snap, nil
		}
		if !errors.Is(err, source.ErrBusy) && !errors.Is(err, source.ErrStale) {
			return snap, err
		}
		lastErr = err
		select {
		case <-ctx.Done():
			return c.runner.Snapshot(), ctx.Err()
		case <-time.After(20 * time.Millisecond):
		}
	}
	if lastErr == nil {
		lastErr = source.ErrBusy
	}
	return c.runner.Snapshot(), lastErr
}

// RecoverOwned explicitly stops/drains only a retained, positively correlated
// handle after an unknown outcome, then performs read-only reconciliation. It
// never searches for an owner, resets a device or starts another source.
func (c *Controller) RecoverOwned(ctx context.Context, lease source.Ticket, deadline time.Time) (source.Snapshot, error) {
	return c.run(func() (source.Snapshot, error) {
		if ctx == nil || !time.Now().Before(deadline) || time.Until(deadline) > 15*time.Second {
			return c.runner.Snapshot(), source.ErrInput
		}
		if c.runner.Snapshot().OutputKnown {
			return c.runner.Snapshot(), source.ErrBusy
		}
		if c.runner.ExecutionActive() {
			return c.runner.Snapshot(), source.ErrBusy
		}
		if !c.adapter.busy.CompareAndSwap(false, true) {
			return c.runner.Snapshot(), source.ErrBusy
		}
		bounded, cancel := context.WithDeadline(ctx, deadline)
		defer cancel()
		finished := make(chan bool, 1)
		go func() { ok := c.adapter.safeStopOwned(bounded, lease); c.adapter.busy.Store(false); finished <- ok }()
		var ok bool
		select {
		case ok = <-finished:
		case <-bounded.Done():
			return c.runner.Snapshot(), bounded.Err()
		}
		if !ok {
			return c.runner.Snapshot(), ErrEvidence
		}
		return c.runner.Reconcile(bounded, deadline)
	})
}

// ObserveLost accepts trusted receiver/session callbacks only. An expected
// process-exit notification during Stop is not a release receipt. Early loss
// during Start fences its late routed reply, before a source lease exists.
func (c *Controller) ObserveLost(lease source.Ticket, handle Handle) error {
	a := c.adapter
	a.mu.Lock()
	owner := a.active
	if owner == nil || owner.binding.Lease != lease || !handle.valid() {
		a.mu.Unlock()
		return source.ErrStale
	}
	if owner.binding.HandleVerified && owner.binding.Handle != handle {
		a.mu.Unlock()
		return source.ErrStale
	}
	if !owner.binding.HandleVerified {
		owner.earlyHandle = handle
	}
	if owner.stopping {
		a.mu.Unlock()
		return nil
	}
	owner.failed = true
	owner.binding.Phase = "unknown"
	owner.input.revoked.Store(true)
	a.mu.Unlock()
	a.lost(lease)
	return nil
}

// Input is a per-lease capability handed only to the registered producer. It
// exposes bounded sample writes, not the engine or another session's token.
type Input struct {
	engine  *pcm.Engine
	token   pcm.Token
	revoked atomic.Bool
	failed  func()
}

func (i *Input) Write(ctx context.Context, data []byte) error {
	return i.WriteTimed(ctx, data, pcm.Timing{})
}

func (i *Input) WriteTimed(ctx context.Context, data []byte, timing pcm.Timing) error {
	if i.revoked.Load() {
		return pcm.ErrClosed
	}
	_, err := i.engine.WriteTimed(ctx, i.token, data, timing)
	if err != nil && !i.revoked.Load() {
		i.failed()
	}
	return err
}
func (a *adapter) fail(owner *active) {
	a.mu.Lock()
	if a.active != owner || owner.stopping {
		a.mu.Unlock()
		return
	}
	owner.failed = true
	owner.binding.Phase = "unknown"
	owner.input.revoked.Store(true)
	lease := owner.binding.Lease
	a.mu.Unlock()
	a.lost(lease)
}
func reply(effect source.Effect) source.Reply {
	return source.Reply{Effect: effect, ObservedAt: time.Now()}
}
func (a *adapter) Execute(ctx context.Context, action source.Action) (result source.Reply) {
	if !a.busy.CompareAndSwap(false, true) {
		return reply(source.EffectUnknown)
	}
	defer a.busy.Store(false)
	defer func() {
		if recover() != nil {
			a.mu.Lock()
			owner := a.active
			a.mu.Unlock()
			if owner != nil {
				a.fail(owner)
			}
			result = reply(source.EffectUnknown)
		}
	}()
	if ctx == nil || ctx.Err() != nil {
		return reply(source.NotApplied)
	}
	switch action.Operation {
	case source.VerifyIdle:
		a.mu.Lock()
		active := a.active != nil
		a.mu.Unlock()
		if active {
			return reply(source.EffectUnknown)
		}
		for _, registered := range a.order {
			r := a.registrations[registered]
			idle, err := r.Producer.Idle(ctx)
			if err != nil || !idle || ctx.Err() != nil {
				return reply(source.EffectUnknown)
			}
		}
		state, err := a.engine.VerifyIdle(ctx)
		if err != nil || !state.OutputReleased || ctx.Err() != nil {
			return reply(source.EffectUnknown)
		}
		return reply(source.IdleVerified)
	case source.Start:
		return a.start(ctx, action)
	case source.Stop:
		if a.stopOwned(ctx, action.Lease) {
			return reply(source.ReleasedVerified)
		}
		return reply(source.EffectUnknown)
	default:
		return reply(source.NotApplied)
	}
}
func (a *adapter) start(ctx context.Context, action source.Action) source.Reply {
	r, exists := a.registrations[action.Session.Source]
	if !exists {
		return reply(source.NotApplied)
	}
	a.mu.Lock()
	if a.active != nil {
		a.mu.Unlock()
		return reply(source.EffectUnknown)
	}
	owner := &active{binding: Binding{Lease: action.Ticket, Session: action.Session, Phase: "starting"}, producer: r.Producer}
	input := &Input{engine: a.engine}
	owner.input = input
	input.failed = func() { a.fail(owner) }
	a.active = owner
	a.mu.Unlock()
	state, err := a.engine.Open(ctx, r.Format)
	a.mu.Lock()
	owner.binding.PCM = state.Token
	input.token = state.Token
	failed := owner.failed
	a.mu.Unlock()
	if err != nil || ctx.Err() != nil || failed {
		if err != nil && state.Phase == "idle" && state.OutputReleased {
			a.mu.Lock()
			if a.active == owner {
				a.active = nil
			}
			a.mu.Unlock()
			return reply(source.NotApplied)
		}
		a.fail(owner)
		return reply(source.EffectUnknown)
	}
	a.mu.Lock()
	owner.outputOpened = true
	a.mu.Unlock()
	if r.PrepareOutput != nil {
		restore, err := r.PrepareOutput(ctx, action.Session)
		owner.restoreOutput = restore
		if err != nil || ctx.Err() != nil {
			if a.safeStopOwned(ctx, action.Ticket) {
				return reply(source.NotApplied)
			}
			return reply(source.EffectUnknown)
		}
	}
	a.mu.Lock()
	owner.startDispatched = true
	a.mu.Unlock()
	started, err := r.Producer.Start(ctx, StartRequest{Lease: action.Ticket, Session: action.Session, Format: r.Format, Input: input})
	a.mu.Lock()
	valid := started.Lease == action.Ticket && started.Handle.valid() && (owner.earlyHandle == (Handle{}) || owner.earlyHandle == started.Handle)
	if valid {
		owner.binding.Handle = started.Handle
		owner.binding.HandleVerified = true
	}
	ok := valid && started.Format == r.Format && err == nil && started.Routed && !owner.failed && ctx.Err() == nil
	if ok {
		owner.binding.Phase = "active"
	} else {
		owner.failed = true
		owner.binding.Phase = "unknown"
		input.revoked.Store(true)
	}
	a.mu.Unlock()
	if !ok {
		return reply(source.EffectUnknown)
	}
	return reply(source.StartedVerified)
}
func (a *adapter) stopOwned(ctx context.Context, lease source.Ticket) (ok bool) {
	a.mu.Lock()
	owner := a.active
	if owner == nil || owner.binding.Lease != lease || !owner.outputOpened ||
		(owner.startDispatched && !owner.binding.HandleVerified) {
		a.mu.Unlock()
		return false
	}
	owner.stopping = true
	owner.binding.Phase = "stopping"
	owner.input.revoked.Store(true)
	handle := owner.binding.Handle
	startDispatched := owner.startDispatched
	a.mu.Unlock()
	defer func() {
		if !ok {
			a.mu.Lock()
			if a.active == owner {
				owner.stopping = false
				owner.failed = true
				owner.binding.Phase = "unknown"
			}
			a.mu.Unlock()
		}
	}()
	state := a.engine.Snapshot()
	if state.Token != owner.binding.PCM {
		return false
	}
	if state.Phase != "idle" || !state.OutputReleased || !state.ProducerEnded {
		if startDispatched {
			stopped, err := owner.producer.Stop(ctx, handle)
			if err != nil || !stopped.Stopped || stopped.Handle != handle || ctx.Err() != nil {
				return false
			}
		}
		state = a.engine.Snapshot()
		recoverUnknown := func() bool {
			verified, vErr := a.engine.VerifyIdle(ctx)
			return vErr == nil && verified.OutputReleased && ctx.Err() == nil
		}
		if state.Phase == "unknown" {
			if !recoverUnknown() {
				return false
			}
		} else {
			if !state.ProducerEnded {
				if _, err := a.engine.EndProducer(ctx, state.Token); err != nil {
					if !(errors.Is(err, pcm.ErrUnknown) || errors.Is(err, pcm.ErrClosed)) || !recoverUnknown() {
						return false
					}
					state = a.engine.Snapshot()
				}
			}
			if state.Phase != "idle" || !state.OutputReleased {
				released, err := a.engine.Release(ctx, state.Token)
				if err != nil || !released.OutputReleased || released.Token != state.Token || ctx.Err() != nil {
					if !(errors.Is(err, pcm.ErrUnknown) || errors.Is(err, pcm.ErrClosed)) || !recoverUnknown() {
						return false
					}
				}
			}
		}
	}
	if owner.restoreOutput != nil && owner.restoreOutput() != nil {
		return false
	}
	a.mu.Lock()
	if a.active == owner {
		a.active = nil
		ok = true
	}
	a.mu.Unlock()
	return ok
}

func (a *adapter) safeStopOwned(ctx context.Context, lease source.Ticket) (ok bool) {
	defer func() {
		if recover() != nil {
			ok = false
		}
	}()
	return a.stopOwned(ctx, lease)
}
