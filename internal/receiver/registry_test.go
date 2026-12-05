package receiver

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"speakerplatform/internal/source"
)

func TestCapabilitiesAreBoundedCopiedAndInstanceFenced(t *testing.T) {
	spec := fixtureSpec(t, "ready")
	registry := NewRegistry()
	s, err := New(spec, func(snapshot Snapshot) { _ = registry.Observe(snapshot) })
	if err != nil {
		t.Fatal(err)
	}
	c := Capabilities{ID: spec.ID, Source: source.AirPlay, Role: "receiver", Version: "fixture-1", ExecutableSHA256: spec.SHA256, CompiledFeatures: []string{"airplay2"}, Outputs: []string{"dummy"}, Scope: "lab_candidate"}
	if err := registry.Register(c, s); err != nil {
		t.Fatal(err)
	}
	c.CompiledFeatures[0] = "mutated"
	if registry.Snapshot()[0].Capabilities.CompiledFeatures[0] != "airplay2" {
		t.Fatal("capability input alias")
	}
	state, err := s.Start(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	defer s.Stop(ctx, state.Token)
	entry := registry.Snapshot()[0]
	if entry.Process.Ready || entry.Capabilities.PlaybackVerified || entry.Capabilities.PhysicalOutputVerified {
		t.Fatal("process existence became playback evidence")
	}
	foreign := entry.Process
	foreign.Token.Instance = "old-instance"
	foreign.Revision++
	if err := registry.Observe(foreign); !errors.Is(err, ErrStale) {
		t.Fatal("foreign instance admitted")
	}
	if err := registry.Observe(entry.Process); !errors.Is(err, ErrStale) {
		t.Fatal("duplicate lifecycle event admitted")
	}
	entry.Capabilities.Outputs[0] = "mutated"
	if registry.Snapshot()[0].Capabilities.Outputs[0] != "dummy" {
		t.Fatal("registry snapshot alias")
	}
}

func TestUnverifiedResumeCannotBeAdvertisedAsMeasured(t *testing.T) {
	spec := fixtureSpec(t, "ready")
	s, err := New(spec, nil)
	if err != nil {
		t.Fatal(err)
	}
	c := Capabilities{ID: spec.ID, Source: source.AirPlay, Role: "receiver", Version: "fixture", ExecutableSHA256: spec.SHA256, ResumeVerified: true, Scope: "lab_candidate"}
	if err := NewRegistry().Register(c, s); !errors.Is(err, ErrRegistration) {
		t.Fatal("resume advertised without playback evidence")
	}
	c.ResumeVerified = false
	c.ExecutableSHA256 = strings.Repeat("0", 64)
	if err := NewRegistry().Register(c, s); !errors.Is(err, ErrRegistration) {
		t.Fatal("unpinned receiver capability registered")
	}
}
