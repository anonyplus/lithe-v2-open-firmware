package playback

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"speakerplatform/internal/pcm"
	"speakerplatform/internal/receiver"
	"speakerplatform/internal/source"
)

type trace struct {
	mu     sync.Mutex
	events []string
}

func (t *trace) add(s string) { t.mu.Lock(); t.events = append(t.events, s); t.mu.Unlock() }

type output struct {
	mu     sync.Mutex
	active bool
	reject bool
	trace  *trace
}

func (o *output) Exchange(_ context.Context, r pcm.Request) (pcm.Reply, error) {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.trace.add(fmt.Sprintf("pcm_%d", r.Operation))
	p := pcm.Reply{Operation: r.Operation, Sequence: r.Sequence, Token: r.Token, Format: r.Format, FirstFrame: r.FirstFrame, Frames: r.Frames, Effect: pcm.Accepted}
	switch r.Operation {
	case pcm.VerifyIdle:
		if o.active {
			p.Effect = pcm.Unknown
		} else {
			p.Effect = pcm.Idle
		}
	case pcm.Open:
		if o.active {
			p.Effect = pcm.Unknown
		} else {
			o.active = true
		}
	case pcm.Release:
		if o.reject {
			p.Effect = pcm.Unknown
		} else {
			o.active = false
			p.Effect = pcm.Released
		}
	}
	return p, nil
}
func (o *output) Close() error { return nil }

type producer struct {
	mu         sync.Mutex
	id         string
	active     bool
	generation uint64
	handle     Handle
	input      *Input
	lease      source.Ticket
	trace      *trace
	startHook  func(StartRequest, Handle) (Started, error)
	stopHook   func(Handle) (Stopped, error)
}

func (p *producer) Idle(context.Context) (bool, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	return !p.active, nil
}
func (p *producer) Start(ctx context.Context, r StartRequest) (Started, error) {
	p.mu.Lock()
	p.generation++
	h := Handle{Process: receiver.Token{ID: p.id, Instance: strings.Repeat("a", 32), Generation: 1}, Session: fmt.Sprintf("native_%d", p.generation)}
	p.handle = h
	p.lease = r.Lease
	p.input = r.Input
	p.active = true
	hook := p.startHook
	p.mu.Unlock()
	p.trace.add("start_" + p.id)
	if hook != nil {
		return hook(r, h)
	}
	if err := r.Input.Write(ctx, []byte{1, 2, 3, 4}); err != nil {
		return Started{Lease: r.Lease, Handle: h}, err
	}
	return Started{Lease: r.Lease, Handle: h, Format: r.Format, Routed: true}, nil
}
func (p *producer) Stop(_ context.Context, h Handle) (Stopped, error) {
	p.mu.Lock()
	hook := p.stopHook
	current := p.handle
	p.mu.Unlock()
	p.trace.add("stop_" + p.id)
	if hook != nil {
		return hook(h)
	}
	if current != h {
		return Stopped{}, ErrEvidence
	}
	p.mu.Lock()
	p.active = false
	p.mu.Unlock()
	return Stopped{Handle: h, Stopped: true}, nil
}
func (p *producer) binding() (source.Ticket, Handle, *Input) {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.lease, p.handle, p.input
}
func session(id string, kind source.Source) source.Session {
	return source.Session{Source: kind, ID: id, Owner: "fixture", Priority: source.User, Trusted: true}
}
func setup(t *testing.T) (*Controller, *output, *producer, *producer) {
	t.Helper()
	tr := &trace{}
	out := &output{trace: tr}
	engine, err := pcm.New(out, pcm.Limits{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), time.Second)
		defer cancel()
		if err := engine.Close(ctx); err != nil {
			t.Error(err)
		}
	})
	one := &producer{id: "airplay", trace: tr}
	two := &producer{id: "announcement", trace: tr}
	c, err := New("fixture_boot", engine, []Registration{{Source: source.AirPlay, Format: pcm.Format{Rate: 44100, Channels: 2, Encoding: pcm.S16LE}, Producer: one, Scope: "lab_candidate"}, {Source: source.Announcement, Format: pcm.Format{Rate: 48000, Channels: 2, Encoding: pcm.S16LE}, Producer: two, Scope: "lab_candidate"}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err = c.Reconcile(context.Background(), time.Now().Add(time.Second)); err != nil {
		t.Fatal(err)
	}
	return c, out, one, two
}
func selectOne(t *testing.T, c *Controller) source.Snapshot {
	t.Helper()
	state, err := c.Select(context.Background(), session("one", source.AirPlay), false, time.Now().Add(time.Second))
	if err != nil || !state.OutputKnown || state.Active == nil {
		t.Fatalf("%+v %v", state, err)
	}
	return state
}

func TestAnnouncementProfileRestoresAfterVerifiedPCMRelease(t *testing.T) {
	c, out, _, page := setup(t)
	registration := c.adapter.registrations[source.Announcement]
	registration.PrepareOutput = func(_ context.Context, _ source.Session) (func() error, error) {
		out.trace.add("profile")
		return func() error {
			out.mu.Lock()
			defer out.mu.Unlock()
			if out.active {
				return errors.New("profile restored before PCM release")
			}
			out.trace.add("restore")
			return nil
		}, nil
	}
	c.adapter.registrations[source.Announcement] = registration
	ctx := context.Background()
	if _, err := c.Select(ctx, session("page", source.Announcement), false, time.Now().Add(time.Second)); err != nil {
		t.Fatal(err)
	}
	lease, handle, _ := page.binding()
	if _, err := c.ReleaseEnded(ctx, lease, handle, time.Now().Add(time.Second)); err != nil {
		t.Fatal(err)
	}
	out.trace.mu.Lock()
	defer out.trace.mu.Unlock()
	events := strings.Join(out.trace.events, " ")
	if !strings.Contains(events, "profile start_announcement") ||
		!strings.Contains(events, "stop_announcement pcm_4 restore") {
		t.Fatalf("unexpected announcement handoff: %s", events)
	}
}

func TestFailedAnnouncementPreparationReleasesUnstartedPCM(t *testing.T) {
	c, out, _, page := setup(t)
	registration := c.adapter.registrations[source.Announcement]
	restoreCalls := 0
	registration.PrepareOutput = func(context.Context, source.Session) (func() error, error) {
		return func() error {
			restoreCalls++
			out.mu.Lock()
			defer out.mu.Unlock()
			if out.active {
				return errors.New("temporary profile restored before PCM release")
			}
			return nil
		}, errors.New("temporary profile was only partly set")
	}
	c.adapter.registrations[source.Announcement] = registration
	ctx := context.Background()
	snap, err := c.Select(ctx, session("page", source.Announcement), false, time.Now().Add(time.Second))
	if err != nil || !snap.OutputKnown || snap.Active != nil || snap.Outcome != "not_applied" {
		t.Fatalf("failed start should return to known idle: %+v, %v", snap, err)
	}
	if lease, _, _ := page.binding(); lease.Sequence != 0 || restoreCalls != 1 || c.Snapshot().Binding != nil {
		t.Fatalf("cleanup left a lease or started the producer: lease=%+v restores=%d", lease, restoreCalls)
	}
	selectOne(t, c)
}

func TestFailedAnnouncementRestorationKeepsOwnedLeaseForRetry(t *testing.T) {
	c, out, _, _ := setup(t)
	registration := c.adapter.registrations[source.Announcement]
	restoreCalls := 0
	registration.PrepareOutput = func(context.Context, source.Session) (func() error, error) {
		return func() error {
			restoreCalls++
			if restoreCalls == 1 {
				return errors.New("first mixer restore failed")
			}
			return nil
		}, errors.New("partially applied hardware profile")
	}
	c.adapter.registrations[source.Announcement] = registration
	ctx := context.Background()
	snap, err := c.Select(ctx, session("page", source.Announcement), false, time.Now().Add(time.Second))
	binding := c.Snapshot().Binding
	if err != nil || snap.OutputKnown || binding == nil || binding.HandleVerified {
		t.Fatalf("uncertain restore must remain fenced: %+v, %+v, %v", snap, binding, err)
	}
	if _, err = c.RecoverOwned(ctx, binding.Lease, time.Now().Add(time.Second)); err != nil {
		t.Fatal(err)
	}
	if restoreCalls != 2 || c.Snapshot().Binding != nil || !c.Snapshot().Policy.OutputKnown {
		t.Fatalf("restore retry failed: attempts=%d, snapshot=%+v", restoreCalls, c.Snapshot())
	}
	out.trace.mu.Lock()
	events := strings.Join(out.trace.events, " ")
	out.trace.mu.Unlock()
	if strings.Count(events, "pcm_4") != 1 || strings.Contains(events, "stop_announcement") {
		t.Fatalf("recovery must release only the PCM it opened: %s", events)
	}
	selectOne(t, c)
}

func TestSourceHandoverRequiresProducerStopThenPCMRelease(t *testing.T) {
	c, out, one, _ := setup(t)
	first := selectOne(t, c)
	_, _, oldInput := one.binding()
	second, err := c.Select(context.Background(), session("two", source.Announcement), true, time.Now().Add(time.Second))
	if err != nil || second.Active == nil || second.Active.Session.Source != source.Announcement {
		t.Fatalf("%+v %v", second, err)
	}
	if err = oldInput.Write(context.Background(), []byte{5, 6, 7, 8}); !errors.Is(err, pcm.ErrClosed) {
		t.Fatal("old producer wrote after handover")
	}
	if err = c.ObserveLost(first.Active.Ticket, Handle{}); !errors.Is(err, source.ErrStale) {
		t.Fatal("unbound event admitted")
	}
	out.trace.mu.Lock()
	events := append([]string(nil), out.trace.events...)
	out.trace.mu.Unlock()
	joined := strings.Join(events, ",")
	if !strings.Contains(joined, "stop_airplay,pcm_4,pcm_2,start_announcement") {
		t.Fatalf("release-before-start absent: %s", joined)
	}
	state, err := c.Release(context.Background(), second.Active.Ticket, time.Now().Add(time.Second))
	if err != nil || state.Phase != "idle" || !state.OutputKnown || c.Snapshot().Binding != nil {
		t.Fatalf("%+v %v", state, err)
	}
}

func TestRefusedStopOrDrainCannotStartReplacement(t *testing.T) {
	for _, mode := range []string{"stop", "handle", "drain"} {
		t.Run(mode, func(t *testing.T) {
			c, out, one, two := setup(t)
			_ = selectOne(t, c)
			if mode == "drain" {
				out.mu.Lock()
				out.reject = true
				out.mu.Unlock()
			} else {
				one.stopHook = func(h Handle) (Stopped, error) {
					if mode == "handle" {
						h.Session = "foreign"
						return Stopped{Handle: h, Stopped: true}, nil
					}
					return Stopped{Handle: h, Stopped: false}, nil
				}
			}
			state, err := c.Select(context.Background(), session("two", source.Announcement), true, time.Now().Add(time.Second))
			if err != nil {
				t.Fatal(err)
			}
			if state.OutputKnown || state.Phase != "unknown" || c.Snapshot().Binding == nil {
				t.Fatalf("%+v", state)
			}
			two.mu.Lock()
			started := two.active
			two.mu.Unlock()
			if started {
				t.Fatal("new producer started without release")
			}
		})
	}
}

func TestUnsupportedSourceDoesNotStopCurrentOwner(t *testing.T) {
	c, _, one, _ := setup(t)
	first := selectOne(t, c)
	state, err := c.Select(context.Background(), session("unsupported", source.Cast), true, time.Now().Add(time.Second))
	if !errors.Is(err, ErrInput) || state.Active == nil || state.Active.Ticket != first.Active.Ticket || !state.OutputKnown {
		t.Fatalf("%+v %v", state, err)
	}
	one.mu.Lock()
	active := one.active
	one.mu.Unlock()
	if !active {
		t.Fatal("unsupported source displaced owner")
	}
}

func TestEarlyReceiverLossFencesLateStartAndAllowsOwnedRecovery(t *testing.T) {
	c, _, one, _ := setup(t)
	one.startHook = func(r StartRequest, h Handle) (Started, error) {
		if err := c.ObserveLost(r.Lease, h); err != nil {
			t.Error(err)
		}
		return Started{Lease: r.Lease, Handle: h, Format: r.Format, Routed: true}, nil
	}
	state, err := c.Select(context.Background(), session("one", source.AirPlay), false, time.Now().Add(time.Second))
	if err == nil || state.OutputKnown || state.Active != nil {
		t.Fatalf("late Start restored owner: %+v %v", state, err)
	}
	lease, _, _ := one.binding()
	state, err = c.RecoverOwned(context.Background(), lease, time.Now().Add(time.Second))
	if err != nil || !state.OutputKnown || state.Phase != "idle" || c.Snapshot().Binding != nil {
		t.Fatalf("%+v %v", state, err)
	}
}

func TestExpectedExitDuringStopIsNotAnUnsolicitedOwnerLoss(t *testing.T) {
	c, _, one, _ := setup(t)
	first := selectOne(t, c)
	one.stopHook = func(h Handle) (Stopped, error) {
		if err := c.ObserveLost(first.Active.Ticket, h); err != nil {
			t.Error(err)
		}
		one.mu.Lock()
		one.active = false
		one.mu.Unlock()
		return Stopped{Handle: h, Stopped: true}, nil
	}
	state, err := c.Select(context.Background(), session("two", source.Announcement), true, time.Now().Add(time.Second))
	if err != nil || !state.OutputKnown || state.Active == nil || state.Active.Session.Source != source.Announcement {
		t.Fatalf("%+v %v", state, err)
	}
}

func TestReceiverLossDoesNotReleasePCMAndStaleCallbackCannotClearReplacement(t *testing.T) {
	c, _, one, _ := setup(t)
	first := selectOne(t, c)
	lease, handle, _ := one.binding()
	if err := c.ObserveLost(lease, handle); err != nil {
		t.Fatal(err)
	}
	state := c.Snapshot()
	if state.Policy.OutputKnown || state.PCM.OutputReleased || state.Binding == nil {
		t.Fatal("process loss became output release")
	}
	if _, err := c.Select(context.Background(), session("two", source.Announcement), true, time.Now().Add(time.Second)); !errors.Is(err, source.ErrUnobserved) {
		t.Fatal("unknown owner displaced")
	}
	if _, err := c.RecoverOwned(context.Background(), first.Active.Ticket, time.Now().Add(time.Second)); err != nil {
		t.Fatal(err)
	}
	second, err := c.Select(context.Background(), session("again", source.AirPlay), false, time.Now().Add(time.Second))
	if err != nil {
		t.Fatal(err)
	}
	if err = c.ObserveLost(lease, handle); !errors.Is(err, source.ErrStale) || !c.Snapshot().Policy.OutputKnown || c.Snapshot().Policy.Active.Ticket != second.Active.Ticket {
		t.Fatal("old callback invalidated replacement")
	}
}

func TestMismatchedStartCannotAuthorizeStopOfForeignHandle(t *testing.T) {
	c, _, one, _ := setup(t)
	one.startHook = func(r StartRequest, h Handle) (Started, error) {
		r.Lease.Sequence++
		return Started{Lease: r.Lease, Handle: h, Format: r.Format, Routed: true}, nil
	}
	state, err := c.Select(context.Background(), session("one", source.AirPlay), false, time.Now().Add(time.Second))
	if err != nil {
		t.Fatal(err)
	}
	if state.OutputKnown || c.Snapshot().Binding.HandleVerified {
		t.Fatal("foreign start handle trusted")
	}
	lease, _, _ := one.binding()
	if _, err = c.RecoverOwned(context.Background(), lease, time.Now().Add(time.Second)); !errors.Is(err, ErrEvidence) {
		t.Fatal("unverified handle stopped")
	}
	one.mu.Lock()
	active := one.active
	one.mu.Unlock()
	if !active {
		t.Fatal("foreign producer was stopped")
	}
}

func TestCancelledStuckProducerKeepsExecutorAndRetainsOwnedHandle(t *testing.T) {
	c, _, one, _ := setup(t)
	entered, gate := make(chan struct{}), make(chan struct{})
	one.startHook = func(r StartRequest, h Handle) (Started, error) {
		close(entered)
		<-gate
		return Started{Lease: r.Lease, Handle: h, Format: r.Format, Routed: true}, nil
	}
	ctx, cancel := context.WithCancel(context.Background())
	finished := make(chan error, 1)
	go func() {
		_, err := c.Select(ctx, session("one", source.AirPlay), false, time.Now().Add(time.Second))
		finished <- err
	}()
	<-entered
	cancel()
	if err := <-finished; !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	lease, _, _ := one.binding()
	if _, err := c.RecoverOwned(context.Background(), lease, time.Now().Add(time.Second)); !errors.Is(err, source.ErrBusy) {
		t.Fatal("recovery bypassed stuck producer")
	}
	close(gate)
	deadline := time.Now().Add(time.Second)
	for {
		c.adapter.mu.Lock()
		verified := c.adapter.active.binding.HandleVerified
		c.adapter.mu.Unlock()
		if verified && !c.adapter.busy.Load() && !c.runner.ExecutionActive() {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("late producer did not exit")
		}
		time.Sleep(time.Millisecond)
	}
	state, err := c.RecoverOwned(context.Background(), lease, time.Now().Add(time.Second))
	if err != nil || !state.OutputKnown || state.Phase != "idle" {
		t.Fatalf("%+v %v", state, err)
	}
}

func TestProducerMustConfirmTheRegisteredPCMFormat(t *testing.T) {
	c, _, one, _ := setup(t)
	one.startHook = func(r StartRequest, h Handle) (Started, error) {
		f := r.Format
		f.Rate = 48000
		return Started{Lease: r.Lease, Handle: h, Format: f, Routed: true}, nil
	}
	state, err := c.Select(context.Background(), session("one", source.AirPlay), false, time.Now().Add(time.Second))
	if err != nil {
		t.Fatal(err)
	}
	if state.OutputKnown || !c.Snapshot().Binding.HandleVerified {
		t.Fatal("wrong format became a known route or lost owned cleanup identity")
	}
	lease, _, _ := one.binding()
	if _, err = c.RecoverOwned(context.Background(), lease, time.Now().Add(time.Second)); err != nil {
		t.Fatal(err)
	}
}

func TestRegistrationAndSnapshotsAreBounded(t *testing.T) {
	c, _, _, _ := setup(t)
	state := selectOne(t, c)
	snap := c.Snapshot()
	snap.Binding.Session.ID = "changed"
	snap.Policy.Active.Session.ID = "changed"
	if c.Snapshot().Binding.Session.ID != "one" || c.Snapshot().Policy.Active.Ticket != state.Active.Ticket {
		t.Fatal("snapshot alias")
	}
	if _, err := New("fixture", c.adapter.engine, []Registration{{Source: source.AirPlay, Producer: &producer{}, Format: pcm.Format{Rate: 44100, Channels: 2, Encoding: pcm.S16LE}, Scope: "physical"}}); !errors.Is(err, ErrInput) {
		t.Fatal("unverified physical scope admitted")
	}
}

func TestOwnedRecoveryDeadlineDoesNotCreateCompetingStopWorker(t *testing.T) {
	c, _, one, _ := setup(t)
	_ = selectOne(t, c)
	lease, handle, _ := one.binding()
	_ = c.ObserveLost(lease, handle)
	entered, gate := make(chan struct{}), make(chan struct{})
	one.stopHook = func(h Handle) (Stopped, error) { close(entered); <-gate; return Stopped{Handle: h, Stopped: true}, nil }
	ctx, cancel := context.WithCancel(context.Background())
	finished := make(chan error, 1)
	go func() { _, err := c.RecoverOwned(ctx, lease, time.Now().Add(time.Second)); finished <- err }()
	<-entered
	cancel()
	if err := <-finished; !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	if _, err := c.RecoverOwned(context.Background(), lease, time.Now().Add(time.Second)); !errors.Is(err, source.ErrBusy) {
		t.Fatal("recovery spawned a competing stop")
	}
	close(gate)
	deadline := time.Now().Add(time.Second)
	for c.adapter.busy.Load() {
		if time.Now().After(deadline) {
			t.Fatal("stop worker survived")
		}
		time.Sleep(time.Millisecond)
	}
	if c.Snapshot().Policy.OutputKnown || c.Snapshot().PCM.OutputReleased {
		t.Fatal("late recovery confirmed release")
	}
}

func TestRecoverOwnedAfterPCMUnknownRecoversAndAllowsReselect(t *testing.T) {
	tr := &trace{}
	out := &output{trace: tr}
	var failWrite sync.Mutex
	failNextWrite := true
	wrapper := &interceptDriver{
		inner: out,
		onWrite: func() error {
			failWrite.Lock()
			defer failWrite.Unlock()
			if failNextWrite {
				failNextWrite = false
				out.mu.Lock()
				out.active = false // underlying hardware/adapter exited idle
				out.mu.Unlock()
				return context.DeadlineExceeded
			}
			return nil
		},
	}
	engine, err := pcm.New(wrapper, pcm.Limits{OperationTimeout: time.Second})
	if err != nil {
		t.Fatal(err)
	}
	defer engine.Close(context.Background())

	one := &producer{id: "airplay", trace: tr}
	c, err := New("fixture_boot_unknown", engine, []Registration{{
		Source:   source.AirPlay,
		Format:   pcm.Format{Rate: 44100, Channels: 2, Encoding: pcm.S16LE},
		Producer: one,
		Scope:    "lab_candidate",
	}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := c.Reconcile(context.Background(), time.Now().Add(time.Second)); err != nil {
		t.Fatal(err)
	}

	// Start fails on Write, placing pcm.Engine in "unknown" and playback in unobserved.
	state, err := c.Select(context.Background(), session("one", source.AirPlay), false, time.Now().Add(time.Second))
	if err == nil || state.OutputKnown {
		t.Fatalf("expected failed start on write timeout, got %+v %v", state, err)
	}
	lease, _, _ := one.binding()

	recovered, err := c.RecoverOwned(context.Background(), lease, time.Now().Add(time.Second))
	if err != nil || !recovered.OutputKnown || recovered.Phase != "idle" || c.Snapshot().Binding != nil {
		t.Fatalf("RecoverOwned did not recover from PCM unknown: %+v err=%v", recovered, err)
	}

	// Subsequent Select must succeed cleanly.
	again, err := c.Select(context.Background(), session("two", source.AirPlay), false, time.Now().Add(time.Second))
	if err != nil || !again.OutputKnown || again.Phase != "active" {
		t.Fatalf("re-select after recovery failed: %+v %v", again, err)
	}
}

type interceptDriver struct {
	inner   pcm.Driver
	onWrite func() error
}

func (d *interceptDriver) Exchange(ctx context.Context, r pcm.Request) (pcm.Reply, error) {
	if r.Operation == pcm.Write && d.onWrite != nil {
		if err := d.onWrite(); err != nil {
			return pcm.Reply{}, err
		}
	}
	return d.inner.Exchange(ctx, r)
}

func (d *interceptDriver) Close() error { return d.inner.Close() }
