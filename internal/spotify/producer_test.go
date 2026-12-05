package spotify

import (
	"context"
	"encoding/binary"
	"sync"
	"testing"
	"time"

	"speakerplatform/internal/pcm"
	"speakerplatform/internal/playback"
	"speakerplatform/internal/source"
)

type mockDriver struct {
	mu      sync.Mutex
	active  bool
	written [][]byte
}

func testDeadline() time.Time {
	return time.Now().Add(2 * time.Second)
}

func (m *mockDriver) Exchange(_ context.Context, r pcm.Request) (pcm.Reply, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	reply := pcm.Reply{
		Operation:  r.Operation,
		Sequence:   r.Sequence,
		Token:      r.Token,
		Format:     r.Format,
		FirstFrame: r.FirstFrame,
		Frames:     r.Frames,
		Effect:     pcm.Accepted,
	}

	switch r.Operation {
	case pcm.VerifyIdle:
		if m.active {
			reply.Effect = pcm.Unknown
		} else {
			reply.Effect = pcm.Idle
		}
	case pcm.Open:
		if m.active {
			reply.Effect = pcm.Unknown
		} else {
			m.active = true
		}
	case pcm.Release:
		m.active = false
		reply.Effect = pcm.Released
	case pcm.Write:
		dup := make([]byte, len(r.Data))
		copy(dup, r.Data)
		m.written = append(m.written, dup)
	}

	return reply, nil
}

func (m *mockDriver) Close() error { return nil }

func TestSpotifyProducerLifecycle(t *testing.T) {
	prod, err := NewProducer()
	if err != nil {
		t.Fatalf("NewProducer failed: %v", err)
	}

	ctx := context.Background()
	idle, err := prod.Idle(ctx)
	if err != nil || !idle {
		t.Fatalf("expected idle=true initially, got %v, %v", idle, err)
	}

	driver := &mockDriver{}
	engine, err := pcm.New(driver, pcm.Limits{MaxPacketBytes: 4096, QueueDepth: 16, OperationTimeout: time.Second})
	if err != nil {
		t.Fatalf("pcm.New failed: %v", err)
	}
	defer func() { _ = engine.Close(ctx) }()

	validFormat := pcm.Format{Rate: 44100, Channels: 2, Encoding: pcm.S16LE}
	reg := []playback.Registration{
		{
			Source:   source.Spotify,
			Format:   validFormat,
			Producer: prod,
			Scope:    "lab_candidate",
		},
	}

	ctrl, err := playback.New("boot_spotify", engine, reg)
	if err != nil {
		t.Fatalf("playback.New failed: %v", err)
	}

	if _, err := ctrl.Reconcile(ctx, testDeadline()); err != nil {
		t.Fatalf("Reconcile failed: %v", err)
	}

	// Test invalid format rejection (e.g. 48kHz is rejected by Spotify producer)
	badFormat := pcm.Format{Rate: 48000, Channels: 2, Encoding: pcm.S16LE}
	_, err = prod.Start(ctx, playback.StartRequest{
		Format: badFormat,
		Input:  nil,
	})
	if err == nil {
		t.Fatalf("expected error for 48kHz on Spotify producer, got nil")
	}

	// Verify routing mode configuration
	prod.SetRouteMode(pcm.RouteStereoInverted)
	if prod.RouteMode() != pcm.RouteStereoInverted {
		t.Fatalf("expected RouteStereoInverted, got %v", prod.RouteMode())
	}
}

func TestSpotifyProducerIngestAndMatrix(t *testing.T) {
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

	validFormat := pcm.Format{Rate: 44100, Channels: 2, Encoding: pcm.S16LE}
	reg := []playback.Registration{
		{
			Source:   source.Spotify,
			Format:   validFormat,
			Producer: prod,
			Scope:    "lab_candidate",
		},
	}

	ctrl, err := playback.New("boot_spotify", engine, reg)
	if err != nil {
		t.Fatalf("playback.New failed: %v", err)
	}

	if _, err := ctrl.Reconcile(ctx, testDeadline()); err != nil {
		t.Fatalf("Reconcile failed: %v", err)
	}

	// Select Spotify session
	spotifySession := source.Session{
		Source:   source.Spotify,
		ID:       "track_queen_bohemian",
		Owner:    "user_example",
		Priority: source.User,
		Trusted:  true,
	}

	snap, err := ctrl.Select(ctx, spotifySession, true, testDeadline())
	if err != nil || snap.Active == nil {
		t.Fatalf("failed to select spotify session: %v", err)
	}

	// Set routing mode to inverted (L/R swap)
	prod.SetRouteMode(pcm.RouteStereoInverted)

	// Ingest PCM data: L=3000, R=4000 (1 stereo frame = 4 bytes)
	pcmBytes := make([]byte, 4)
	binary.LittleEndian.PutUint16(pcmBytes[0:2], uint16(int16(3000)))
	binary.LittleEndian.PutUint16(pcmBytes[2:4], uint16(int16(4000)))

	if err := prod.IngestPCM(ctx, pcmBytes); err != nil {
		t.Fatalf("IngestPCM failed: %v", err)
	}

	if prod.FramesDelivered() != 1 {
		t.Fatalf("expected 1 frame delivered, got %d", prod.FramesDelivered())
	}

	// Inspect mock driver output
	driver.mu.Lock()
	if len(driver.written) != 1 {
		t.Fatalf("expected 1 write, got %d", len(driver.written))
	}
	written := driver.written[0]
	driver.mu.Unlock()

	ch0 := int16(binary.LittleEndian.Uint16(written[0:2]))
	ch1 := int16(binary.LittleEndian.Uint16(written[2:4]))
	if ch0 != 4000 || ch1 != 3000 {
		t.Fatalf("expected inverted audio (4000, 3000), got (%d, %d)", ch0, ch1)
	}

	// Misaligned PCM payload length should fail
	if err := prod.IngestPCM(ctx, []byte{1, 2, 3}); err != ErrMisalignedPCMData {
		t.Fatalf("expected ErrMisalignedPCMData, got %v", err)
	}

	// Release session
	if snap.Active != nil {
		_, _ = ctrl.Release(ctx, snap.Active.Ticket, testDeadline())
	}
}
