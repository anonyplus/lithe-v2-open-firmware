package announcement

import (
	"context"
	"errors"
	"testing"
	"time"

	"speakerplatform/internal/playback"
	"speakerplatform/internal/receiver"
)

// TestResolveRequiresRegisteredAssetForNotifySessions pins the exact defect:
// a notification session plays the bytes registered under its token, and a
// built-in chime is never substituted because the name looks similar.
func TestResolveRequiresRegisteredAssetForNotifySessions(t *testing.T) {
	p, err := NewProducer()
	if err != nil {
		t.Fatal(err)
	}
	short := synthesizeToneWAV(44100, []toneSegment{{freqStart: 440, durationSec: 0.01, amplitude: 1000, decay: 1}})
	if err := p.PutAsset("abc123", short); err != nil {
		t.Fatal(err)
	}
	if got, err := p.resolve("notify-abc123-3"); err != nil || len(got) != len(short) {
		t.Fatalf("registered token did not resolve: bytes=%d err=%v", len(got), err)
	}
	for _, session := range []string{"notify-doorbell-3", "notify-abcdef0123456789-3"} {
		if _, err := p.resolve(session); !errors.Is(err, ErrNoAudio) {
			t.Fatalf("session %q: expected ErrNoAudio, got %v", session, err)
		}
	}
	// Hand-written, non-notification session ids may still name a built-in.
	if _, err := p.resolve("manual-doorbell-2"); err != nil {
		t.Fatalf("built-in name outside a notification session should resolve: %v", err)
	}
}

// TestStopTimeoutDoesNotClaimRelease covers the false-success defect directly:
// when the delivery worker has not exited, Stop must return an error and
// Stopped=false. The unexported ceiling is shortened so the wait is bounded by
// the test, not by two real seconds.
func TestStopTimeoutDoesNotClaimRelease(t *testing.T) {
	original := stopCeiling
	stopCeiling = 2 * time.Millisecond
	t.Cleanup(func() { stopCeiling = original })

	handle := playback.Handle{
		Process: receiver.Token{ID: "announcement_player", Instance: "0123456789abcdef0123456789abcdef", Generation: 1},
		Session: "announce_1",
	}
	// A worker that never closes doneCh stands in for a stalled delivery loop.
	p := &Producer{
		active: true,
		handle: handle,
		stopCh: make(chan struct{}),
		doneCh: make(chan struct{}),
	}

	stopped, err := p.Stop(context.Background(), handle)
	if err == nil {
		t.Fatal("expected a timeout error when the worker never exits")
	}
	if stopped.Stopped {
		t.Fatal("Stop must not report Stopped=true without observing the worker exit")
	}
	if !p.active {
		t.Fatal("a failed Stop must keep the session active so release can be retried")
	}

	// Retrying must stay safe (the stop channel is closed only once).
	if stopped, err = p.Stop(context.Background(), handle); err == nil || stopped.Stopped {
		t.Fatalf("expected the retry to fail honestly too, got %+v err=%v", stopped, err)
	}
}
