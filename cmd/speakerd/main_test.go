package main

import (
	"sync"
	"testing"
	"time"

	"speakerplatform/internal/airplay"
	"speakerplatform/internal/control"
)

type spyHardwareAudioBackend struct {
	control.Simulated
	mu     sync.Mutex
	source string
	volume int
	muted  bool
	calls  []control.HardwareAudioUpdate
}

var _ control.HardwareAudioUpdater = (*spyHardwareAudioBackend)(nil)

func (b *spyHardwareAudioBackend) HardwareAudioStatus() control.HardwareAudioState {
	b.mu.Lock()
	defer b.mu.Unlock()
	return control.HardwareAudioState{
		Source: b.source,
		Volume: b.volume,
		Muted:  b.muted,
	}
}

func (b *spyHardwareAudioBackend) SetHardwareAudio(volume *int, muted *bool, source *string) (control.HardwareAudioState, error) {
	return b.UpdateHardwareAudio(control.HardwareAudioUpdate{
		Volume: volume,
		Muted:  muted,
		Source: source,
	})
}

func (b *spyHardwareAudioBackend) UpdateHardwareAudio(req control.HardwareAudioUpdate) (control.HardwareAudioState, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.calls = append(b.calls, req)
	if req.Source != nil {
		b.source = *req.Source
	}
	if req.Volume != nil {
		b.volume = *req.Volume
	}
	if req.Muted != nil {
		b.muted = *req.Muted
	}
	return control.HardwareAudioState{
		Source: b.source,
		Volume: b.volume,
		Muted:  b.muted,
	}, nil
}

func (b *spyHardwareAudioBackend) snapshotCalls() []control.HardwareAudioUpdate {
	b.mu.Lock()
	defer b.mu.Unlock()
	out := make([]control.HardwareAudioUpdate, len(b.calls))
	copy(out, b.calls)
	return out
}

func (b *spyHardwareAudioBackend) waitCalls(t *testing.T, want int) []control.HardwareAudioUpdate {
	t.Helper()
	deadline := time.Now().Add(500 * time.Millisecond)
	for time.Now().Before(deadline) {
		if calls := b.snapshotCalls(); len(calls) >= want {
			return calls
		}
		time.Sleep(5 * time.Millisecond)
	}
	calls := b.snapshotCalls()
	t.Fatalf("timed out waiting for %d UpdateHardwareAudio calls, got %d (%+v)", want, len(calls), calls)
	return calls
}

func TestSetPlaybackPrioritySkipsRedundantWifiSourceSwitch(t *testing.T) {
	backend := &spyHardwareAudioBackend{source: "wifi"}
	engine, err := control.New(backend, 2)
	if err != nil {
		t.Fatal(err)
	}
	defer engine.Close()

	adapter := &daemonPolicyAdapter{engine: engine}
	engine.SetSoftwarePolicyHook(adapter)

	if err := adapter.SetPlaybackPriority("high", "Home Assistant", "Adhan", 60); err != nil {
		t.Fatalf("SetPlaybackPriority(wifi) failed: %v", err)
	}
	defer func() { _ = adapter.ClearPlaybackPriority(true) }()

	if len(backend.calls) != 0 {
		t.Fatalf("expected zero UpdateHardwareAudio calls when already on wifi, got %+v", backend.calls)
	}
	if err := adapter.ClearPlaybackPriority(true); err != nil {
		t.Fatalf("ClearPlaybackPriority failed: %v", err)
	}

	backend.calls = nil
	backend.source = "bluetooth"
	if err := adapter.SetPlaybackPriority("high", "Home Assistant", "Adhan", 60); err != nil {
		t.Fatalf("SetPlaybackPriority(bluetooth) failed: %v", err)
	}
	if len(backend.calls) != 1 || backend.calls[0].Source == nil || *backend.calls[0].Source != "wifi" || !backend.calls[0].BypassPriority {
		t.Fatalf("expected one wifi switch with BypassPriority=true, got %+v", backend.calls)
	}
	if backend.source != "wifi" {
		t.Fatalf("expected source to switch to wifi, got %q", backend.source)
	}
}

func TestUpdateAirPlayMetadataAppliesAppleVolumeOnly(t *testing.T) {
	backend := &spyHardwareAudioBackend{source: "wifi"}
	engine, err := control.New(backend, 2)
	if err != nil {
		t.Fatal(err)
	}
	defer engine.Close()

	adapter := &daemonPolicyAdapter{engine: engine}
	engine.SetSoftwarePolicyHook(adapter)

	// Empty RawAgent, Android app, and HA senders must not trigger hardware volume changes via pvol.
	adapter.UpdateAirPlayMetadata(airplay.Metadata{
		Active: true, RawAgent: "", ClientIP: "192.0.2.56", HasVolume: true, VolumeDB: 0, VolumePercent: 100,
	})
	adapter.UpdateAirPlayMetadata(airplay.Metadata{
		Active: true, RawAgent: "AirPlay/550.10", HasVolume: true, VolumePercent: 60,
	})
	adapter.UpdateAirPlayMetadata(airplay.Metadata{
		Active: true, RawAgent: "AirPlay2Caster/1.3", HasVolume: true, VolumePercent: 80,
	})
	adapter.UpdateAirPlayMetadata(airplay.Metadata{
		Active: true, ClientIP: "192.0.2.13", RawAgent: "cliairplay/1", HasVolume: true, VolumePercent: 60,
	})
	if calls := backend.snapshotCalls(); len(calls) != 0 {
		t.Fatalf("expected empty-agent/Android/HA AirPlay pvol to be ignored, got %+v", calls)
	}

	// Standard Apple sender applies volume asynchronously and deduplicates identical repeats.
	appleMeta := airplay.Metadata{
		Active: true, RawAgent: "AirPlay/745.10", ClientName: "iPhone", HasVolume: true, VolumeDB: -15, VolumePercent: 50,
	}
	adapter.UpdateAirPlayMetadata(appleMeta)
	adapter.UpdateAirPlayMetadata(appleMeta)
	calls := backend.waitCalls(t, 1)
	if len(calls) != 1 || calls[0].Volume == nil || *calls[0].Volume != 50 || calls[0].Muted == nil || *calls[0].Muted {
		t.Fatalf("expected one unmuted volume=50 update, got %+v", calls)
	}

	// Mute pvol (-144 dB) mutes hardware output without overwriting stored volume level.
	adapter.UpdateAirPlayMetadata(airplay.Metadata{
		Active: true, RawAgent: "AirPlay/745.10", ClientName: "iPhone", HasVolume: true, VolumeDB: -144, VolumePercent: 0, Muted: true,
	})
	calls = backend.waitCalls(t, 2)
	if len(calls) != 2 || calls[1].Muted == nil || !*calls[1].Muted || calls[1].Volume != nil {
		t.Fatalf("expected second call to mute hardware output only, got %+v", calls)
	}
}
