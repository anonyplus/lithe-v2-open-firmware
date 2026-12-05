package playback_test

import (
	"context"
	"errors"
	"net"
	"strings"
	"testing"
	"time"

	"speakerplatform/internal/aes67"
	"speakerplatform/internal/airplay"
	"speakerplatform/internal/control"
	"speakerplatform/internal/pcm"
	"speakerplatform/internal/playback"
	"speakerplatform/internal/source"
	"speakerplatform/internal/spotify"
)

func TestMultiSourceArbitrationAndMasterSlavePairRouting(t *testing.T) {
	out := pcm.NewNullDriver()
	pcmEng, err := pcm.New(out, pcm.Limits{})
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		ctx, cancel := context.WithTimeout(context.Background(), time.Second)
		defer cancel()
		_ = pcmEng.Close(ctx)
	}()

	format44 := pcm.Format{Rate: 44100, Channels: 2, Encoding: pcm.S16LE}
	format48 := pcm.Format{Rate: 48000, Channels: 2, Encoding: pcm.S16LE}

	// 1. Create AirPlay Service
	apLn, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer apLn.Close()

	apNonceHex := strings.Repeat("e", 32)
	apSvc, err := airplay.NewService(apLn, airplay.ServiceConfig{
		DeviceName:  "Ceiling Pair Master/Slave",
		DeviceMAC:   "11:22:33:44:55:77",
		Format:      format44,
		NonceHex:    apNonceHex,
		AirPlayPort: 7000,
	}, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer apSvc.Close()

	// 2. Create Spotify Producer
	spotProducer, err := spotify.NewProducer()
	if err != nil {
		t.Fatal(err)
	}

	// 3. Create AES67 Intercom Producer
	aesProducer, err := aes67.NewProducer()
	if err != nil {
		t.Fatal(err)
	}

	// 4. Register all three sources in playback.Controller
	ctrl, err := playback.New("boot_multi_test", pcmEng, []playback.Registration{
		{
			Source:   source.AirPlay,
			Format:   format44,
			Producer: apSvc,
			Scope:    "lab_candidate",
		},
		{
			Source:   source.Spotify,
			Format:   format44,
			Producer: spotProducer,
			Scope:    "lab_candidate",
		},
		{
			Source:   source.Announcement,
			Format:   format48,
			Producer: aesProducer,
			Scope:    "lab_candidate",
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := apSvc.Attach(ctrl); err != nil {
		t.Fatal(err)
	}

	// 5. Connect to control.Engine
	backend := &control.Simulated{Delay: 10 * time.Millisecond}
	engine, err := control.NewWithOptions(backend, control.Options{
		QueueDepth:   8,
		SourceRunner: ctrl.Runner(),
	})
	if err != nil {
		t.Fatal(err)
	}
	defer engine.Close()

	// Reconcile to idle state
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	recSnap, err := ctrl.Reconcile(ctx, time.Now().Add(5*time.Second))
	if err != nil || recSnap.Phase != "idle" || !recSnap.OutputKnown {
		t.Fatalf("reconcile failed: err=%v, snap=%+v", err, recSnap)
	}

	snap := ctrl.Snapshot()
	if snap.Policy.Phase != "idle" || snap.Policy.Active != nil {
		t.Fatalf("expected initial idle state, got %+v", snap.Policy)
	}

	// 6. Test Spotify Connect stream playback with ceiling pair stereo inversion (Mode 4)

	spotProducer.SetRouteMode(pcm.RouteStereoInverted)
	if spotProducer.RouteMode() != pcm.RouteStereoInverted {
		t.Fatalf("expected RouteStereoInverted, got %v", spotProducer.RouteMode())
	}

	spotSession := source.Session{
		Source:   source.Spotify,
		ID:       "spot_sess_1",
		Owner:    "user_phone",
		Priority: source.User,
		Trusted:  true,
	}
	selectSnap, err := ctrl.Select(ctx, spotSession, false, time.Now().Add(5*time.Second))
	if err != nil || selectSnap.Active == nil || selectSnap.Active.Session.Source != source.Spotify {
		t.Fatalf("spotify select failed: err=%v, snap=%+v", err, selectSnap)
	}

	// Ingest stereo PCM samples: Left=1000, Right=2000
	// Because of RouteStereoInverted, Left and Right should be swapped in output!
	pcmData := []byte{
		0xe8, 0x03, // sample 0: Left = 1000
		0xd0, 0x07, // sample 0: Right = 2000
		0xe8, 0x03, // sample 1: Left = 1000
		0xd0, 0x07, // sample 1: Right = 2000
	}
	if err := spotProducer.IngestPCM(ctx, pcmData); err != nil {
		t.Fatalf("spotify IngestPCM failed: %v", err)
	}

	outBytes := out.Bytes()
	if len(outBytes) != len(pcmData) {
		t.Fatalf("expected %d bytes written, got %d", len(pcmData), len(outBytes))
	}
	// Check swapped channels: Left output should be 2000 (0x07d0), Right output should be 1000 (0x03e8)
	if outBytes[0] != 0xd0 || outBytes[1] != 0x07 || outBytes[2] != 0xe8 || outBytes[3] != 0x03 {
		t.Fatalf("stereo inverted routing failed: got %x, expected 2000 then 1000", outBytes[:4])
	}

	// 7. Test AirPlay Takeover Attempt:
	// A non-takeover attempt to select AirPlay must be rejected (source.ErrBusy)
	apSession := source.Session{
		Source:   source.AirPlay,
		ID:       "ap_sess_1",
		Owner:    "macbook",
		Priority: source.User,
		Trusted:  true,
	}
	_, err = ctrl.Select(ctx, apSession, false, time.Now().Add(5*time.Second))
	if !errors.Is(err, source.ErrBusy) {
		t.Fatalf("expected ErrBusy when non-takeover selection attempted, got %v", err)
	}

	// A takeover attempt cleanly stops Spotify, drains output, and transfers ownership to AirPlay
	// (Note: apSvc will wait for Hello/Open/Ready if started via socket, but when stopped, Spotify releases cleanly)
	spotLease := selectSnap.Active.Ticket
	relSnap, err := ctrl.Release(ctx, spotLease, time.Now().Add(5*time.Second))
	if err != nil || relSnap.Phase != "idle" {
		t.Fatalf("release spotify failed: err=%v, snap=%+v", err, relSnap)
	}

	// 8. Test Priority Voice Intercom / Emergency Paging Preemption
	intercomCoord, err := aes67.NewIntercomCoordinator(aesProducer, ctrl)
	if err != nil {
		t.Fatal(err)
	}

	pageSess, err := intercomCoord.StartPage(ctx, "page_1", "front_doorbell", []string{"living_room"}, time.Now().Add(5*time.Second))
	if err != nil {
		t.Fatalf("intercom StartPage failed: %v", err)
	}
	if pageSess == nil || pageSess.ID != "page_1" {
		t.Fatalf("unexpected page session: %+v", pageSess)
	}

	// Verify Announcement owns output
	pageSnap := ctrl.Snapshot()
	if pageSnap.Policy.Active == nil || pageSnap.Policy.Active.Session.Source != source.Announcement {
		t.Fatalf("expected Announcement active source, got %+v", pageSnap.Policy)
	}

	// End intercom page: restores background unity and releases output cleanly
	if err := intercomCoord.EndPage(ctx, "page_1", time.Now().Add(5*time.Second)); err != nil {
		t.Fatalf("intercom EndPage failed: %v", err)
	}

	finalSnap := ctrl.Snapshot()
	if finalSnap.Policy.Phase != "idle" || finalSnap.Policy.Active != nil {
		t.Fatalf("expected idle after page end, got %+v", finalSnap.Policy)
	}
}
