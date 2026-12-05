package control

import (
	"errors"
	"fmt"
	"sync"
	"testing"
	"time"
)

func waitFor(t *testing.T, e *Engine, id string) Command {
	t.Helper()
	limit := time.Now().Add(3 * time.Second)
	for time.Now().Before(limit) {
		c, ok := e.Command(id)
		if ok && terminal(c.Status) {
			return c
		}
		time.Sleep(time.Millisecond)
	}
	t.Fatal("command did not finish")
	return Command{}
}
func create(t *testing.T, s *Simulated, depth int) *Engine {
	t.Helper()
	e, err := New(s, depth)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(e.Close)
	return e
}

func TestConcurrentRetriesDispatchExactlyOnceWithinProcess(t *testing.T) {
	s := &Simulated{Delay: 20 * time.Millisecond}
	e := create(t, s, 8)
	var wg sync.WaitGroup
	for i := 0; i < 24; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, _, err := e.Submit("same_request", "treble", 2, time.Second)
			if err != nil {
				t.Error(err)
			}
		}()
	}
	wg.Wait()
	c := waitFor(t, e, "same_request")
	if c.Status != "confirmed" || c.Evidence != "simulated_only" || s.CallCount() != 1 {
		t.Fatalf("%+v calls=%d", c, s.CallCount())
	}
	if _, _, err := e.Submit("same_request", "treble", 3, time.Second); !errors.Is(err, ErrConflict) {
		t.Fatalf("conflict %v", err)
	}
	snap := e.Snapshot()
	if snap.HardwareConnected || snap.Backend != "simulated" {
		t.Fatal("simulation mislabeled")
	}
	if snap.Settings["treble"].Reported != 2 {
		t.Fatal("missing readback")
	}
}
func TestUnknownOutcomeDoesNotConfirmOrBlindRetry(t *testing.T) {
	s := &Simulated{Delay: 100 * time.Millisecond}
	e := create(t, s, 2)
	_, _, _ = e.Submit("timeout", "bass", 3, 50*time.Millisecond)
	c := waitFor(t, e, "timeout")
	state := e.Snapshot().Settings["bass"]
	if c.Status != "outcome_unknown" || state.Fresh || state.Reported != 0 || state.Desired != 3 {
		t.Fatalf("%+v %+v", c, state)
	}
	_, replay, err := e.Submit("timeout", "bass", 3, time.Second)
	if err != nil || !replay || s.CallCount() != 1 {
		t.Fatal("uncertain command retried")
	}
}
func TestReadbackMismatchReportsActualValue(t *testing.T) {
	e := create(t, &Simulated{Mismatch: true}, 2)
	_, _, _ = e.Submit("mismatch", "treble", 2, time.Second)
	c := waitFor(t, e, "mismatch")
	if c.Status != "failed" {
		t.Fatalf("%+v", c)
	}
	s := e.Snapshot().Settings["treble"]
	if !s.Fresh || s.Reported != 0 || s.Desired != 2 {
		t.Fatalf("%+v", s)
	}
}
func TestExpiredQueuedCommandNeverReachesBackend(t *testing.T) {
	s := &Simulated{Delay: 120 * time.Millisecond}
	e := create(t, s, 1)
	_, _, _ = e.Submit("blocking", "treble", 1, time.Second)
	limit := time.Now().Add(time.Second)
	for s.CallCount() == 0 && time.Now().Before(limit) {
		time.Sleep(time.Millisecond)
	}
	_, _, err := e.Submit("queued", "bass", 2, 50*time.Millisecond)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err = e.Submit("overflow", "mid", 2, time.Second); !errors.Is(err, ErrBusy) {
		t.Fatalf("queue not bounded: %v", err)
	}
	c := waitFor(t, e, "queued")
	if c.Status != "expired_before_dispatch" || s.CallCount() != 1 {
		t.Fatalf("%+v calls %d", c, s.CallCount())
	}
}
func TestSlowSubscriberEvictedAndReconnectGetsSnapshot(t *testing.T) {
	e := create(t, &Simulated{}, 8)
	slow, cancel, err := e.Subscribe()
	if err != nil {
		t.Fatal(err)
	}
	defer cancel()
	for i := 0; i < 20; i++ {
		id := fmt.Sprintf("slow_%d", i)
		_, _, err = e.Submit(id, "treble", i%6, time.Second)
		if err != nil {
			t.Fatal(err)
		}
		waitFor(t, e, id)
	}
	count := 0
	for range slow {
		count++
	}
	if count > 32 {
		t.Fatal("unbounded event buffer")
	}
	fresh, stop, err := e.Subscribe()
	if err != nil {
		t.Fatal(err)
	}
	defer stop()
	ev := <-fresh
	if ev.Type != "snapshot" || ev.Snapshot.Revision != e.Snapshot().Revision {
		t.Fatal("no fresh reconnect snapshot")
	}
}
func TestSnapshotIsolationAndShutdown(t *testing.T) {
	e := create(t, &Simulated{Delay: 100 * time.Millisecond}, 2)
	snap := e.Snapshot()
	origLen := len(snap.Settings)
	delete(snap.Settings, "bass")
	if len(e.Snapshot().Settings) != origLen {
		t.Fatal("mutable engine snapshot")
	}
	_, _, _ = e.Submit("running", "bass", 3, time.Second)
	_, _, _ = e.Submit("pending", "treble", 2, time.Second)
	e.Close()
	for _, id := range []string{"running", "pending"} {
		c, _ := e.Command(id)
		if !terminal(c.Status) || c.Status == "confirmed" {
			t.Fatalf("shutdown %+v", c)
		}
	}
	if _, _, err := e.Submit("closed", "bass", 0, time.Second); !errors.Is(err, ErrClosed) {
		t.Fatal(err)
	}
}
func TestCommandHistoryIsBounded(t *testing.T) {
	e := create(t, &Simulated{}, 2)
	for i := 0; i < 270; i++ {
		id := fmt.Sprintf("history_%d", i)
		_, _, err := e.Submit(id, "bass", i%6, time.Second)
		if err != nil {
			t.Fatal(err)
		}
		waitFor(t, e, id)
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	if len(e.commands) != 256 || len(e.order) != 256 {
		t.Fatal("unbounded history")
	}
}

func TestAirPlayAuthConfigAndSecretRedaction(t *testing.T) {
	e := create(t, &Simulated{}, 4)
	if enabled, snippet := e.RenderAirPlayAuthConfig(); enabled || snippet != "" {
		t.Fatalf("expected auth disabled by default, got enabled=%v snippet=%q", enabled, snippet)
	}
	if err := e.SetAirPlayPassword("bad"); err == nil {
		t.Fatal("expected short password to be rejected")
	}
	if err := e.SetAirPlayPassword("bad\"quote"); err == nil {
		t.Fatal("expected quote in password to be rejected")
	}
	if err := e.SetAirPlayPassword("HomeAirPlay2026"); err != nil {
		t.Fatalf("SetAirPlayPassword failed: %v", err)
	}
	// Auth switch is still off until explicitly enabled
	if enabled, _ := e.RenderAirPlayAuthConfig(); enabled {
		t.Fatal("expected auth disabled while airplay_auth_enabled=false")
	}
	_, _, err := e.Submit("ap_auth_on", "airplay_auth_enabled", 1, time.Second)
	if err != nil {
		t.Fatalf("Submit airplay_auth_enabled failed: %v", err)
	}
	waitFor(t, e, "ap_auth_on")
	enabled, snippet := e.RenderAirPlayAuthConfig()
	if !enabled || snippet != `password = "HomeAirPlay2026";` {
		t.Fatalf("unexpected rendered auth config: enabled=%v snippet=%q", enabled, snippet)
	}
	snap := e.Snapshot()
	if snap.Settings["airplay_auth_enabled"].Reported != true || snap.Settings["airplay_password_set"].Reported != true {
		t.Fatalf("expected boolean flags in snapshot, got %+v", snap.Settings)
	}
}

type capturePolicyHook struct {
	mu           sync.Mutex
	pinEnabled   bool
	pin          string
	hwVols       []int
	btConnected  bool
	btPeerName   string
	btPeerAddr   string
	btLocalAddr  string
}

func (h *capturePolicyHook) OnSoftwareVolume(string, int) {}
func (h *capturePolicyHook) OnAirPlayAuth(bool, string)   {}
func (h *capturePolicyHook) OnBluetoothGuestPairing(bool) {}
func (h *capturePolicyHook) OnBluetoothPin(enabled bool, pin string) {
	h.mu.Lock()
	h.pinEnabled = enabled
	h.pin = pin
	h.mu.Unlock()
}
func (h *capturePolicyHook) OnHardwareVolume(pct int) {
	h.mu.Lock()
	h.hwVols = append(h.hwVols, pct)
	h.mu.Unlock()
}
func (h *capturePolicyHook) BluetoothPeerState() (bool, string, string, string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.btConnected, h.btPeerName, h.btPeerAddr, h.btLocalAddr
}

func TestBluetoothPINAndHardwareAudioLeftRightSSE(t *testing.T) {
	e := create(t, &Simulated{}, 4)
	hook := &capturePolicyHook{}
	e.SetSoftwarePolicyHook(hook)

	if err := e.SetBluetoothPIN("123"); err == nil {
		t.Fatal("expected short BT PIN to fail")
	}
	if err := e.SetBluetoothPIN("4829"); err != nil {
		t.Fatalf("SetBluetoothPIN failed: %v", err)
	}
	snap := e.Snapshot()
	if snap.Settings["bluetooth_pin_set"].Reported != true || snap.Settings["bluetooth_pin_enabled"].Reported != false {
		t.Fatalf("unexpected PIN settings state: %+v", snap.Settings)
	}
	if _, _, err := e.Submit("bt_pin_on", "bluetooth_pin_enabled", 1, time.Second); err != nil {
		t.Fatal(err)
	}
	waitFor(t, e, "bt_pin_on")
	hook.mu.Lock()
	if !hook.pinEnabled || hook.pin != "4829" {
		hook.mu.Unlock()
		t.Fatalf("hook did not receive BT PIN enable: enabled=%t pin=%q", hook.pinEnabled, hook.pin)
	}
	hook.mu.Unlock()

	events, cancel, err := e.Subscribe()
	if err != nil {
		t.Fatal(err)
	}
	defer cancel()
	initEv := <-events
	if initEv.HardwareAudio == nil || initEv.HardwareAudio.LeftVolume != 85 || initEv.HardwareAudio.RightVolume != 85 || !initEv.HardwareAudio.ChannelsLinked {
		t.Fatalf("expected initial snapshot HardwareAudio linked at 85/85, got %+v", initEv.HardwareAudio)
	}

	// Linked Stereo master update sets L=R=60 and notifies AVRCP.
	vol := 60
	updated, err := e.UpdateHardwareAudio(HardwareAudioUpdate{Volume: &vol})
	if err != nil {
		t.Fatal(err)
	}
	if updated.Volume != 60 || updated.LeftVolume != 60 || updated.RightVolume != 60 || !updated.ChannelsLinked {
		t.Fatalf("expected linked 60/60, got %+v", updated)
	}
	select {
	case ev := <-events:
		if ev.Type != "hardware_audio" || ev.HardwareAudio == nil || ev.HardwareAudio.Volume != 60 {
			t.Fatalf("unexpected linked hardware_audio SSE event: %+v", ev)
		}
	case <-time.After(time.Second):
		t.Fatal("timed out waiting for linked hardware_audio SSE event")
	}

	// Independent Stereo update unlinks channels and preserves requested L/R levels.
	left := 45
	right := 90
	updated, err = e.UpdateHardwareAudio(HardwareAudioUpdate{
		Volume:      &vol,
		LeftVolume:  &left,
		RightVolume: &right,
	})
	if err != nil {
		t.Fatal(err)
	}
	if updated.Volume != 60 || updated.LeftVolume != 45 || updated.RightVolume != 90 || updated.ChannelsLinked {
		t.Fatalf("unexpected updated HardwareAudioState: %+v", updated)
	}
	select {
	case ev := <-events:
		if ev.Type != "hardware_audio" || ev.HardwareAudio == nil || ev.HardwareAudio.Volume != 60 || ev.HardwareAudio.LeftVolume != 45 || ev.HardwareAudio.RightVolume != 90 {
			t.Fatalf("unexpected hardware_audio SSE event: %+v", ev)
		}
	case <-time.After(time.Second):
		t.Fatal("timed out waiting for hardware_audio SSE event")
	}

	hook.mu.Lock()
	hwVolsCopy := append([]int(nil), hook.hwVols...)
	hook.btConnected = true
	hook.btPeerName = "Test Phone"
	hook.btPeerAddr = "D4:3B:04:9C:2A:65"
	hook.btLocalAddr = "AA:BB:CC:DD:EE:FF"
	hook.mu.Unlock()
	if len(hwVolsCopy) != 1 || hwVolsCopy[0] != 60 {
		t.Fatalf("expected OnHardwareVolume(60), got %v", hwVolsCopy)
	}

	e.NotifyHardwareAudioChanged()
	status := e.HardwareAudioStatus()
	if !status.BluetoothConnected || status.BluetoothPeerName != "Test Phone" || status.BluetoothLocalAddr != "AA:BB:CC:DD:EE:FF" {
		t.Fatalf("unexpected BT peer status on HardwareAudioStatus: %+v", status)
	}
	select {
	case ev := <-events:
		if ev.Type != "hardware_audio" || ev.HardwareAudio == nil || !ev.HardwareAudio.BluetoothConnected || ev.HardwareAudio.BluetoothPeerName != "Test Phone" {
			t.Fatalf("unexpected BT peer SSE event: %+v", ev)
		}
	case <-time.After(time.Second):
		t.Fatal("timed out waiting for BT peer SSE event")
	}
}

type wakeStubBackend struct {
	*Simulated
	mu        sync.Mutex
	wakeCalls int
	wakeErr   error
}

func (w *wakeStubBackend) WakeAudioOutput() error {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.wakeCalls++
	return w.wakeErr
}

func TestEngineWakeHardwareAudio(t *testing.T) {
	// Non-waker backends return nil safely.
	plain := create(t, &Simulated{}, 4)
	if err := plain.WakeHardwareAudio(); err != nil {
		t.Fatalf("expected nil on non-waker backend, got %v", err)
	}

	// HardwareAudioWaker backends receive WakeAudioOutput calls.
	stub := &wakeStubBackend{Simulated: &Simulated{}}
	wakerEngine, err := New(stub, 4)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(wakerEngine.Close)

	if err := wakerEngine.WakeHardwareAudio(); err != nil {
		t.Fatalf("WakeHardwareAudio failed: %v", err)
	}
	stub.mu.Lock()
	calls := stub.wakeCalls
	stub.mu.Unlock()
	if calls != 1 {
		t.Fatalf("expected 1 WakeAudioOutput call, got %d", calls)
	}
}

type priorityHookStub struct {
	sync.Mutex
	meta PlaybackMetadata
}

func (p *priorityHookStub) OnSoftwareVolume(string, int) {}
func (p *priorityHookStub) OnAirPlayAuth(bool, string)   {}
func (p *priorityHookStub) OnBluetoothGuestPairing(bool) {}
func (p *priorityHookStub) PlaybackState() PlaybackMetadata {
	p.Lock()
	defer p.Unlock()
	return p.meta
}
func (p *priorityHookStub) SetPlaybackPriority(priority, owner, label string, ttlSec int) error {
	p.Lock()
	defer p.Unlock()
	if priority == "normal" {
		p.meta.PriorityLevel, p.meta.PriorityOwner, p.meta.PriorityLabel, p.meta.PriorityExpiresAt = "", "", "", 0
		return nil
	}
	p.meta.PriorityLevel = priority
	p.meta.PriorityOwner = owner
	p.meta.PriorityLabel = label
	p.meta.PriorityExpiresAt = time.Now().Add(time.Duration(ttlSec) * time.Second).Unix()
	return nil
}
func (p *priorityHookStub) ClearPlaybackPriority(bool) error {
	p.Lock()
	defer p.Unlock()
	p.meta.PriorityLevel, p.meta.PriorityOwner, p.meta.PriorityLabel, p.meta.PriorityExpiresAt = "", "", "", 0
	return nil
}

func TestHighPriorityPlaybackGuardAndClear(t *testing.T) {
	e := create(t, &Simulated{}, 8)
	hook := &priorityHookStub{meta: PlaybackMetadata{
		AirPlayActive:     true,
		AirPlayClientName: "Home Assistant / Music Assistant",
		AirPlayTitle:      "Adhan",
	}}
	e.SetSoftwarePolicyHook(hook)

	st, err := e.SetPlaybackPriority("high", "Home Assistant", "Adhan", 420)
	if err != nil {
		t.Fatalf("SetPlaybackPriority failed: %v", err)
	}
	if st.PriorityLevel != "high" || st.PriorityOwner != "Home Assistant" || st.PriorityLabel != "Adhan" || !st.AirPlayActive {
		t.Fatalf("unexpected priority state: %+v", st)
	}

	bt := "bluetooth"
	if _, err := e.UpdateHardwareAudio(HardwareAudioUpdate{Source: &bt}); !errors.Is(err, ErrHighPriorityActive) {
		t.Fatalf("expected ErrHighPriorityActive on BT source switch, got %v", err)
	}

	// Volume & mute remain allowed during high-priority playback.
	muted := true
	if st, err = e.UpdateHardwareAudio(HardwareAudioUpdate{Muted: &muted}); err != nil || !st.Muted {
		t.Fatalf("expected mute allowed during high-priority playback, got st=%+v err=%v", st, err)
	}

	// Clearing restores normal source switching.
	if st, err = e.ClearPlaybackPriority(true); err != nil || st.PriorityLevel != "" {
		t.Fatalf("ClearPlaybackPriority failed: st=%+v err=%v", st, err)
	}
	if st, err = e.UpdateHardwareAudio(HardwareAudioUpdate{Source: &bt}); err != nil || st.Source != "bluetooth" {
		t.Fatalf("expected source switch allowed after clear, got st=%+v err=%v", st, err)
	}
}
