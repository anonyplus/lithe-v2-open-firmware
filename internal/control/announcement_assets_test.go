package control

import (
	"encoding/binary"
	"errors"
	"testing"
	"time"

	"speakerplatform/internal/source"
)

func announcementTestWAV() []byte {
	const sampleRate = 44100
	const frames = 441
	data := make([]byte, frames*2)
	buf := make([]byte, 44+len(data))
	copy(buf[0:4], "RIFF")
	binary.LittleEndian.PutUint32(buf[4:8], uint32(36+len(data)))
	copy(buf[8:12], "WAVE")
	copy(buf[12:16], "fmt ")
	binary.LittleEndian.PutUint32(buf[16:20], 16)
	binary.LittleEndian.PutUint16(buf[20:22], 1)
	binary.LittleEndian.PutUint16(buf[22:24], 1)
	binary.LittleEndian.PutUint32(buf[24:28], sampleRate)
	binary.LittleEndian.PutUint32(buf[28:32], sampleRate*2)
	binary.LittleEndian.PutUint16(buf[32:34], 2)
	binary.LittleEndian.PutUint16(buf[34:36], 16)
	copy(buf[36:40], "data")
	binary.LittleEndian.PutUint32(buf[40:44], uint32(len(data)))
	return buf
}

func newSimulatedEngine(t *testing.T) *Engine {
	t.Helper()
	engine, err := NewWithOptions(&Simulated{Delay: time.Millisecond}, Options{QueueDepth: 8, SimulateSources: true})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(engine.Close)
	return engine
}

// TestPutAnnouncementAssetValidatesAndStores checks the sink contract: a token
// is required, the payload is bounded, and a registered token is visible.
func TestPutAnnouncementAssetValidatesAndStores(t *testing.T) {
	engine := newSimulatedEngine(t)
	wav := announcementTestWAV()

	if err := engine.PutAnnouncementAsset("bad token!", wav); !errors.Is(err, ErrAnnouncementAsset) {
		t.Fatalf("expected token rejection, got %v", err)
	}
	if err := engine.PutAnnouncementAsset("abcdef", nil); !errors.Is(err, ErrAnnouncementAsset) {
		t.Fatalf("expected empty payload rejection, got %v", err)
	}
	if err := engine.PutAnnouncementAsset("abcdef", make([]byte, MaxAnnouncementAssetBytes+1)); !errors.Is(err, ErrAnnouncementAsset) {
		t.Fatalf("expected oversized payload rejection, got %v", err)
	}
	if err := engine.PutAnnouncementAsset("abcdef", wav); err != nil {
		t.Fatalf("expected accepted asset, got %v", err)
	}
	if ok, checked := engine.HasAnnouncementAsset("notify-abcdef-3"); !checked || !ok {
		t.Fatalf("registered token should be visible to the session check, checked=%v ok=%v", checked, ok)
	}
	if ok, checked := engine.HasAnnouncementAsset("manual-doorbell-2"); checked || !ok {
		t.Fatalf("a non-notification session is not asset-checked: checked=%v ok=%v", checked, ok)
	}
}

// TestAnnouncementSelectWithoutRegisteredAudioIsRejected covers the daemon-side
// half of the custom-audio defect: a notification whose audio was never uploaded
// must be rejected before any receiver or PCM work happens.
func TestAnnouncementSelectWithoutRegisteredAudioIsRejected(t *testing.T) {
	engine := newSimulatedEngine(t)

	reconcile, _, err := engine.SubmitSource(SourceRequest{
		ID: "rec-1", Operation: ReconcileSource, Timeout: time.Second,
	})
	if err != nil {
		t.Fatal(err)
	}
	selectCmd, _, err := engine.SubmitSource(SourceRequest{
		ID:        "sel-missing",
		Operation: SelectSource,
		Source:    source.Announcement,
		SessionID: "notify-0123456789abcdef-3",
		Takeover:  true,
		Timeout:   time.Second,
	})
	if err != nil {
		t.Fatal(err)
	}

	waitSourceCommand(t, engine, reconcile.ID)
	failed := waitSourceCommand(t, engine, selectCmd.ID)
	if failed.Status != "failed" {
		t.Fatalf("expected a failed select for unregistered audio, got %+v", failed)
	}
	if got := engine.Snapshot().Source.Policy; got != nil && got.Active != nil {
		t.Fatalf("rejected announcement must not become active, got %+v", got.Active)
	}

	// After uploading the audio, the same session is admitted.
	if err := engine.PutAnnouncementAsset("0123456789abcdef", announcementTestWAV()); err != nil {
		t.Fatal(err)
	}
	okSel, _, err := engine.SubmitSource(SourceRequest{
		ID:        "sel-registered",
		Operation: SelectSource,
		Source:    source.Announcement,
		SessionID: "notify-0123456789abcdef-3",
		Takeover:  true,
		Timeout:   time.Second,
	})
	if err != nil {
		t.Fatal(err)
	}
	admitted := waitSourceCommand(t, engine, okSel.ID)
	if admitted.Status != "confirmed" {
		t.Fatalf("expected the registered announcement to be admitted, got %+v", admitted)
	}
}

func waitSourceCommand(t *testing.T, engine *Engine, id string) SourceCommand {
	t.Helper()
	limit := time.Now().Add(3 * time.Second)
	for time.Now().Before(limit) {
		c, ok := engine.SourceCommand(id)
		if ok && c.Status != "accepted" && c.Status != "running" {
			return c
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatalf("source command %s did not reach a terminal state", id)
	return SourceCommand{}
}
