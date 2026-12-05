package control

import (
	"testing"
	"time"
)

type testBluetoothHardware struct {
	Simulated
	source string
}

func (b *testBluetoothHardware) HardwareAudioStatus() HardwareAudioState {
	return HardwareAudioState{Source: b.source}
}

func (b *testBluetoothHardware) SetHardwareAudio(_ *int, _ *bool, source *string) (HardwareAudioState, error) {
	b.source = *source
	return b.HardwareAudioStatus(), nil
}

type testBluetoothPolicy struct {
	state     string
	connected bool
}

func (*testBluetoothPolicy) OnSoftwareVolume(string, int)    {}
func (*testBluetoothPolicy) OnAirPlayAuth(bool, string)      {}
func (*testBluetoothPolicy) OnBluetoothGuestPairing(bool)    {}
func (b *testBluetoothPolicy) BluetoothServiceState() string { return b.state }
func (b *testBluetoothPolicy) BluetoothPeerState() (bool, string, string, string) {
	return b.connected, "", "", ""
}

func TestBluetoothRoutingWaitsForLiveAudioService(t *testing.T) {
	backend := &testBluetoothHardware{source: "wifi"}
	engine, err := New(backend, 2)
	if err != nil {
		t.Fatal(err)
	}
	defer engine.Close()
	policy := &testBluetoothPolicy{state: "starting"}
	engine.SetSoftwarePolicyHook(policy)
	target := "bluetooth"
	for _, state := range []string{"starting", "failed", "unavailable"} {
		policy.state = state
		if got := engine.HardwareAudioStatus().BluetoothService; got != state {
			t.Fatalf("reported service %q, want %q", got, state)
		}
		if _, err := engine.SetHardwareAudio(nil, nil, &target); err == nil || backend.source != "wifi" {
			t.Fatalf("source changed before Bluetooth became ready: %q, %v", backend.source, err)
		}
	}
	policy.state = "ready"
	got, err := engine.SetHardwareAudio(nil, nil, &target)
	if err != nil || got.Source != target || got.BluetoothService != "ready" {
		t.Fatalf("ready Bluetooth did not route: %+v, %v", got, err)
	}
}

func TestBluetoothLinksStereoAndLeavesSingleChannelControlUsable(t *testing.T) {
	engine := create(t, &Simulated{}, 3)
	policy := &testBluetoothPolicy{state: "ready"}
	engine.SetSoftwarePolicyHook(policy)
	left, right := 20, 70
	apply := func(req HardwareAudioUpdate) HardwareAudioState {
		t.Helper()
		state, err := engine.UpdateHardwareAudio(req)
		if err != nil {
			t.Fatal(err)
		}
		return state
	}
	apply(HardwareAudioUpdate{LeftVolume: &left, RightVolume: &right})
	policy.connected = true
	engine.NotifyHardwareAudioChanged()
	state := engine.HardwareAudioStatus()
	if !state.ChannelsLinked || state.Volume != 45 || state.LeftVolume != 45 || state.RightVolume != 45 {
		t.Fatalf("Bluetooth did not relink at the average: %+v", state)
	}
	if _, err := engine.UpdateHardwareAudio(HardwareAudioUpdate{LeftVolume: &left}); err == nil {
		t.Fatal("Bluetooth stereo accepted an independent trim")
	}
	if _, _, err := engine.Submit("left_only", "output", 2, time.Second); err != nil {
		t.Fatal(err)
	}
	if command := waitFor(t, engine, "left_only"); command.Status != "confirmed" {
		t.Fatalf("%+v", command)
	}
	state = apply(HardwareAudioUpdate{LeftVolume: &left})
	if state.LeftVolume != 20 || state.RightVolume != 0 {
		t.Fatalf("left-only volume changed the inactive speaker: %+v", state)
	}
}
