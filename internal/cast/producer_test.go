package cast

import (
	"context"
	"errors"
	"testing"
	"time"

	"speakerplatform/internal/pcm"
	"speakerplatform/internal/playback"
	"speakerplatform/internal/source"
)

func TestCastProducerLifecycleAndRouting(t *testing.T) {
	prod, err := NewProducer()
	if err != nil {
		t.Fatalf("NewProducer failed: %v", err)
	}

	ctx := context.Background()

	// Initial state must be idle
	idle, err := prod.Idle(ctx)
	if err != nil || !idle {
		t.Fatalf("expected idle producer, got idle=%v, err=%v", idle, err)
	}

	// Route mode defaults to normal stereo
	if prod.RouteMode() != pcm.RouteStereoNormal {
		t.Fatalf("expected RouteStereoNormal, got %v", prod.RouteMode())
	}
	prod.SetRouteMode(pcm.RouteStereoInverted)
	if prod.RouteMode() != pcm.RouteStereoInverted {
		t.Fatalf("expected RouteStereoInverted, got %v", prod.RouteMode())
	}

	// Open dummy PCM engine for input
	out := pcm.NewNullDriver()
	engine, err := pcm.New(out, pcm.Limits{})
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		c, cancel := context.WithTimeout(context.Background(), time.Second)
		defer cancel()
		_ = engine.Close(c)
	}()

	ctrl, err := playback.New("boot_cast_test", engine, []playback.Registration{
		{
			Source:   source.Cast,
			Format:   pcm.Format{Rate: 48000, Channels: 2, Encoding: pcm.S16LE},
			Producer: prod,
			Scope:    "lab_candidate",
		},
	})
	if err != nil {
		t.Fatal(err)
	}

	// Reconcile controller
	if _, err := ctrl.Reconcile(ctx, time.Now().Add(5*time.Second)); err != nil {
		t.Fatal(err)
	}

	// Select Cast source
	sess := source.Session{
		Source:   source.Cast,
		ID:       "cast_client_1",
		Owner:    "google_home",
		Priority: source.User,
		Trusted:  true,
	}
	snap, err := ctrl.Select(ctx, sess, false, time.Now().Add(5*time.Second))
	if err != nil || snap.Active == nil || snap.Active.Session.Source != source.Cast {
		t.Fatalf("select cast failed: err=%v, snap=%+v", err, snap)
	}

	// Producer should now report active (not idle)
	idle, err = prod.Idle(ctx)
	if err != nil || idle {
		t.Fatalf("expected active producer, got idle=%v", idle)
	}

	// Test IngestPCM with stereo inversion (Left=100, Right=500)
	pcmFrames := []byte{
		0x64, 0x00, // Left = 100
		0xf4, 0x01, // Right = 500
	}
	if err := prod.IngestPCM(ctx, pcmFrames); err != nil {
		t.Fatalf("IngestPCM failed: %v", err)
	}

	// Output must have swapped Left/Right channels (500 then 100)
	written := out.Bytes()
	if len(written) != 4 || written[0] != 0xf4 || written[1] != 0x01 || written[2] != 0x64 || written[3] != 0x00 {
		t.Fatalf("unexpected inverted output bytes: %x", written)
	}
	if prod.FramesDelivered() != 1 {
		t.Fatalf("expected 1 frame delivered, got %d", prod.FramesDelivered())
	}

	// Misaligned bytes must fail closed
	if err := prod.IngestPCM(ctx, []byte{1, 2, 3}); !errors.Is(err, ErrMisalignedPCMData) {
		t.Fatalf("expected ErrMisalignedPCMData, got %v", err)
	}

	// Release session
	lease := snap.Active.Ticket
	relSnap, err := ctrl.Release(ctx, lease, time.Now().Add(5*time.Second))
	if err != nil || relSnap.Phase != "idle" {
		t.Fatalf("release failed: err=%v, snap=%+v", err, relSnap)
	}

	idle, err = prod.Idle(ctx)
	if err != nil || !idle {
		t.Fatalf("expected idle after release, got idle=%v", idle)
	}
}

func TestCastChrootProcessSimulated(t *testing.T) {
	cfg := ChrootConfig{
		RootPath:  "/tmp/dummy",
		Simulated: true,
	}
	p, err := NewChrootProcess(cfg)
	if err != nil {
		t.Fatalf("NewChrootProcess failed: %v", err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	if err := p.Start(ctx); err != nil {
		t.Fatalf("Start failed: %v", err)
	}

	if !p.Running() {
		t.Fatal("expected process to be running")
	}

	stopCtx, stopCancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer stopCancel()

	if err := p.Stop(stopCtx); err != nil {
		t.Fatalf("Stop failed: %v", err)
	}

	if p.Running() {
		t.Fatal("expected process to be stopped")
	}
}
