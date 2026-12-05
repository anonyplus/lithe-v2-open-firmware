package aes67

import (
	"context"
	"testing"
	"time"

	"speakerplatform/internal/pcm"
	"speakerplatform/internal/playback"
	"speakerplatform/internal/source"
)

type recordingDucker struct {
	ducked     bool
	restored   bool
	targetGain uint16
}

func (d *recordingDucker) StartDuck(targetGain uint16, rampFrames uint32) {
	d.ducked = true
	d.targetGain = targetGain
}

func (d *recordingDucker) RestoreDuck(rampFrames uint32) {
	d.restored = true
}

func TestIntercomKeepAliveMuteFlow(t *testing.T) {
	prod, err := NewProducer()
	if err != nil {
		t.Fatalf("NewProducer failed: %v", err)
	}
	driver := &mockDriver{}
	engine, err := pcm.New(driver, pcm.Limits{MaxPacketBytes: 4096, QueueDepth: 16, OperationTimeout: time.Second})
	if err != nil {
		t.Fatalf("pcm.New failed: %v", err)
	}
	ctx := context.Background()
	defer func() { _ = engine.Close(ctx) }()

	ctrl, err := playback.New("boot_keepalive", engine, []playback.Registration{
		{Source: source.Announcement, Format: pcm.Format{Rate: 48000, Channels: 2, Encoding: pcm.S16LE}, Producer: prod, Scope: "lab_candidate"},
	})
	if err != nil {
		t.Fatalf("playback.New failed: %v", err)
	}
	if _, err := ctrl.Reconcile(ctx, testDeadline()); err != nil {
		t.Fatalf("Reconcile failed: %v", err)
	}

	ic, err := NewIntercomCoordinator(prod, ctrl)
	if err != nil {
		t.Fatalf("NewIntercomCoordinator failed: %v", err)
	}
	ducker := &recordingDucker{}
	ic.SetBackgroundDucker(ducker)

	sess, err := ic.StartPageWithOptions(ctx, "page_mute_1", "phone_ptt", []string{"kitchen"}, testDeadline(), PageOptions{
		DuckMode:       DuckMute,
		KeepAliveUsers: true,
	})
	if err != nil {
		t.Fatalf("StartPageWithOptions failed: %v", err)
	}
	if !sess.KeepAliveUsers || sess.DuckMode != DuckMute {
		t.Fatalf("unexpected session options: %+v", sess)
	}
	if !ducker.ducked || ducker.targetGain != pcm.GainMuted {
		t.Fatalf("expected GainMuted ducking, got ducked=%v gain=%d", ducker.ducked, ducker.targetGain)
	}
	if err := ic.EndPage(ctx, "page_mute_1", testDeadline()); err != nil {
		t.Fatalf("EndPage failed: %v", err)
	}
	if !ducker.restored {
		t.Fatalf("expected RestoreDuck after EndPage")
	}
}

func TestIntercomCoordinatorFlow(t *testing.T) {
	prod, err := NewProducer()
	if err != nil {
		t.Fatalf("NewProducer failed: %v", err)
	}

	driver := &mockDriver{}
	engine, err := pcm.New(driver, pcm.Limits{MaxPacketBytes: 4096, QueueDepth: 16, OperationTimeout: time.Second})
	if err != nil {
		t.Fatalf("pcm.New failed: %v", err)
	}
	ctx := context.Background()
	defer func() { _ = engine.Close(ctx) }()

	validFormat := pcm.Format{Rate: 48000, Channels: 2, Encoding: pcm.S16LE}
	reg := []playback.Registration{
		{
			Source:   source.Announcement,
			Format:   validFormat,
			Producer: prod,
			Scope:    "lab_candidate",
		},
	}

	ctrl, err := playback.New("boot_intercom", engine, reg)
	if err != nil {
		t.Fatalf("playback.New failed: %v", err)
	}

	if _, err := ctrl.Reconcile(ctx, testDeadline()); err != nil {
		t.Fatalf("Reconcile failed: %v", err)
	}

	ic, err := NewIntercomCoordinator(prod, ctrl)
	if err != nil {
		t.Fatalf("NewIntercomCoordinator failed: %v", err)
	}

	ducker := &recordingDucker{}
	ic.SetBackgroundDucker(ducker)

	if sess, ok := ic.ActiveSession(); ok || sess != nil {
		t.Fatalf("expected no active session initially")
	}

	// Ingesting RTP without an active session should fail
	pkt := &Packet{
		Header: Header{
			Version:        2,
			PayloadType:    PayloadTypeL16,
			SequenceNumber: 1,
			Timestamp:      48000,
			SSRC:           0x9999,
		},
		Payload: EncodeL16([]int16{500, 600}),
	}
	if err := ic.IngestRTP(ctx, pkt); err != ErrNoActivePage {
		t.Fatalf("expected ErrNoActivePage, got %v", err)
	}

	// Start intercom page
	sess, err := ic.StartPage(ctx, "page_123", "front_door_mic", []string{"kitchen", "living_room"}, testDeadline())
	if err != nil {
		t.Fatalf("StartPage failed: %v", err)
	}
	if sess.ID != "page_123" || sess.Caller != "front_door_mic" {
		t.Fatalf("session metadata mismatch: %+v", sess)
	}

	active, ok := ic.ActiveSession()
	if !ok || active.ID != "page_123" {
		t.Fatalf("ActiveSession mismatch: %+v", active)
	}

	// Verify background ducker was triggered, but the announcement producer itself is NOT ducked
	if !ducker.ducked {
		t.Fatalf("expected background ducker to be triggered")
	}
	prod.mu.Lock()
	announcementDuckState := prod.pipeline.State
	prod.mu.Unlock()
	if announcementDuckState != pcm.DuckIdle {
		t.Fatalf("announcement producer must not duck itself, got state %v", announcementDuckState)
	}

	// Concurrent page should fail
	if _, err := ic.StartPage(ctx, "page_456", "other_mic", []string{"all"}, testDeadline()); err != ErrPageAlreadyActive {
		t.Fatalf("expected ErrPageAlreadyActive, got %v", err)
	}

	// Ingesting RTP during page should succeed
	if err := ic.IngestRTP(ctx, pkt); err != nil {
		t.Fatalf("IngestRTP failed: %v", err)
	}

	if prod.PacketsDelivered() != 1 {
		t.Fatalf("expected 1 packet delivered, got %d", prod.PacketsDelivered())
	}

	// End page
	if err := ic.EndPage(ctx, "page_123", testDeadline()); err != nil {
		t.Fatalf("EndPage failed: %v", err)
	}

	// Verify session cleared
	if _, ok := ic.ActiveSession(); ok {
		t.Fatalf("expected session to be cleared after EndPage")
	}

	// Ending already ended page should fail
	if err := ic.EndPage(ctx, "page_123", testDeadline()); err != ErrNoActivePage {
		t.Fatalf("expected ErrNoActivePage on duplicate end, got %v", err)
	}

	// Verify background restoration was triggered
	if !ducker.restored {
		t.Fatalf("expected background ducker restoration to be triggered")
	}
}
