package playback_test

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"strings"
	"testing"
	"time"

	"speakerplatform/internal/aes67"
	"speakerplatform/internal/airplay"
	"speakerplatform/internal/announcement"
	"speakerplatform/internal/cast"
	"speakerplatform/internal/control"
	"speakerplatform/internal/pcm"
	"speakerplatform/internal/playback"
	"speakerplatform/internal/source"
	"speakerplatform/internal/spotify"
)

// faultyProducer wraps a producer to simulate stop failure for negative testing
type faultyProducer struct {
	playback.Producer
	failStop bool
}

func (fp *faultyProducer) Stop(ctx context.Context, h playback.Handle) (playback.Stopped, error) {
	if fp.failStop {
		return playback.Stopped{Handle: h, Stopped: false}, errors.New("simulated hardware driver freeze during drain")
	}
	return fp.Producer.Stop(ctx, h)
}

func waitCmd(t *testing.T, e *control.Engine, id string) control.Command {
	t.Helper()
	limit := time.Now().Add(3 * time.Second)
	for time.Now().Before(limit) {
		c, ok := e.Command(id)
		if ok && c.Status != "accepted" && c.Status != "running" {
			return c
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatalf("command %s did not reach terminal state", id)
	return control.Command{}
}

func TestEndToEndPipelineReceiverPolicyPCMOutputAndVerifiedStop(t *testing.T) {
	// 1. Output Driver: Bounded capturing null driver to verify actual decoded PCM frames
	outDriver := pcm.NewNullDriver()
	pcmEng, err := pcm.New(outDriver, pcm.Limits{})
	if err != nil {
		t.Fatalf("pcm.New failed: %v", err)
	}
	defer func() {
		ctx, cancel := context.WithTimeout(context.Background(), time.Second)
		defer cancel()
		_ = pcmEng.Close(ctx)
	}()

	format44 := pcm.Format{Rate: 44100, Channels: 2, Encoding: pcm.S16LE}

	// 2. Setup Receivers & Producers
	apLn, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("net.Listen failed: %v", err)
	}
	defer apLn.Close()

	apNonceHex := strings.Repeat("a", 32)
	apSvc, err := airplay.NewService(apLn, airplay.ServiceConfig{
		DeviceName:  "E2E Pipeline Speaker",
		DeviceMAC:   "11:22:33:44:55:66",
		Format:      format44,
		NonceHex:    apNonceHex,
		AirPlayPort: 7000,
	}, nil)
	if err != nil {
		t.Fatalf("airplay.NewService failed: %v", err)
	}
	defer apSvc.Close()

	castProd, err := cast.NewProducer()
	if err != nil {
		t.Fatalf("cast.NewProducer failed: %v", err)
	}

	spotifyBase, err := spotify.NewProducer()
	if err != nil {
		t.Fatalf("spotify.NewProducer failed: %v", err)
	}
	spotFaulty := &faultyProducer{Producer: spotifyBase, failStop: false}

	announceProd, err := announcement.NewProducer()
	if err != nil {
		t.Fatalf("announcement.NewProducer failed: %v", err)
	}

	// 3. Register All Producers in playback.Controller
	ctrl, err := playback.New("boot_e2e_verified", pcmEng, []playback.Registration{
		{Source: source.AirPlay, Format: format44, Producer: apSvc, Scope: "lab_candidate"},
		{Source: source.Cast, Format: format44, Producer: castProd, Scope: "lab_candidate"},
		{Source: source.Spotify, Format: format44, Producer: spotFaulty, Scope: "lab_candidate"},
		{Source: source.Announcement, Format: format44, Producer: announceProd, Scope: "lab_candidate"},
	})
	if err != nil {
		t.Fatalf("playback.New failed: %v", err)
	}
	if err := apSvc.Attach(ctrl); err != nil {
		t.Fatalf("apSvc.Attach failed: %v", err)
	}

	// 4. Create control.Engine and Wire Admission Policy Gate
	simBackend := &control.Simulated{Delay: 2 * time.Millisecond}
	engine, err := control.NewWithOptions(simBackend, control.Options{
		QueueDepth:   8,
		SourceRunner: ctrl.Runner(),
	})
	if err != nil {
		t.Fatalf("control.NewWithOptions failed: %v", err)
	}
	defer engine.Close()

	// Authoritative admission policy gate: ctrl.Select validates against engine.CheckAdmission
	ctrl.SetAdmissionChecker(engine)

	// Reconcile output ownership to idle
	ctx := context.Background()
	deadline := time.Now().Add(2 * time.Second)
	if _, err := ctrl.Reconcile(ctx, deadline); err != nil {
		t.Fatalf("initial ctrl.Reconcile failed: %v", err)
	}

	// -------------------------------------------------------------------------
	// STAGE 1: Policy Enforcement - Negative Rejection When Source is Disabled
	// -------------------------------------------------------------------------
	t.Run("PolicyRejectsDisabledSource", func(t *testing.T) {
		// Disable AirPlay in control engine
		_, _, err := engine.Submit("cmd-disable-ap", "airplay_available", 0, time.Second)
		if err != nil {
			t.Fatalf("engine.Submit failed: %v", err)
		}
		cmd := waitCmd(t, engine, "cmd-disable-ap")
		if cmd.Status != "confirmed" {
			t.Fatalf("expected cmd-disable-ap confirmed, got %+v", cmd)
		}

		// Attempt AirPlay selection directly on playback controller
		apSess := source.Session{
			Source:   source.AirPlay,
			ID:       "sess-ap-rejected",
			Owner:    "native_airplay",
			Priority: source.User,
			Trusted:  true,
		}
		_, selErr := ctrl.Select(ctx, apSess, false, time.Now().Add(time.Second))
		if selErr == nil {
			t.Fatal("expected ctrl.Select to be rejected when airplay_available=false, but it succeeded")
		}
		if !strings.Contains(selErr.Error(), "source_disabled: airplay") {
			t.Fatalf("unexpected error message: %v", selErr)
		}

		// Re-enable AirPlay for subsequent stages
		_, _, _ = engine.Submit("cmd-enable-ap", "airplay_available", 1, time.Second)
		_ = waitCmd(t, engine, "cmd-enable-ap")
	})

	// -------------------------------------------------------------------------
	// STAGE 2: Policy Enforcement - Negative Rejection When AUX Exclusivity is Active
	// -------------------------------------------------------------------------
	t.Run("PolicyRejectsWirelessWhenAuxExclusiveActive", func(t *testing.T) {
		// Lock to Dumb Speaker Mode (aux_exclusive = true)
		_, _, err := engine.Submit("cmd-lock-aux", "aux_exclusive", 1, time.Second)
		if err != nil {
			t.Fatalf("engine.Submit failed: %v", err)
		}
		cmd := waitCmd(t, engine, "cmd-lock-aux")
		if cmd.Status != "confirmed" {
			t.Fatalf("expected cmd-lock-aux confirmed, got %+v", cmd)
		}

		// Attempt Cast connection while AUX exclusive is locked
		castSess := source.Session{
			Source:   source.Cast,
			ID:       "sess-cast-blocked",
			Owner:    "google_cast",
			Priority: source.User,
			Trusted:  true,
		}
		_, selErr := ctrl.Select(ctx, castSess, false, time.Now().Add(time.Second))
		if selErr == nil {
			t.Fatal("expected Cast to be blocked while aux_exclusive=true, but it succeeded")
		}
		if !strings.Contains(selErr.Error(), "exclusive_aux_active") {
			t.Fatalf("unexpected error message: %v", selErr)
		}

		// Unlock AUX exclusivity
		_, _, _ = engine.Submit("cmd-unlock-aux", "aux_exclusive", 0, time.Second)
		_ = waitCmd(t, engine, "cmd-unlock-aux")
	})

	// -------------------------------------------------------------------------
	// STAGE 3: Admitted Session -> Decoded PCM -> Output Sink Verification
	// -------------------------------------------------------------------------
	var activeTicket source.Ticket
	t.Run("AdmittedSessionDeliversDecodedPCMToOutput", func(t *testing.T) {
		outDriver.Reset()

		spotSess := source.Session{
			Source:   source.Spotify,
			ID:       "sess-spotify-active",
			Owner:    "spotify_connect",
			Priority: source.User,
			Trusted:  true,
		}
		snap, err := ctrl.Select(ctx, spotSess, false, time.Now().Add(time.Second))
		if err != nil {
			t.Fatalf("ctrl.Select failed for Spotify: %v", err)
		}
		if snap.Active == nil || snap.Active.Session.Source != source.Spotify {
			t.Fatalf("expected Spotify active, got %+v", snap.Active)
		}
		activeTicket = snap.Active.Ticket

		// Feed decoded PCM audio frames into active Spotify producer
		testPCM := make([]byte, 4096)
		for i := range testPCM {
			testPCM[i] = byte(i % 256)
		}
		if err := spotifyBase.IngestPCM(ctx, testPCM); err != nil {
			t.Fatalf("IngestPCM failed: %v", err)
		}

		// Verify PCM arrived at output sink driver
		if outDriver.TotalBytes() == 0 {
			t.Fatalf("expected non-zero PCM bytes written to output driver, got %d", outDriver.TotalBytes())
		}
		if len(outDriver.Bytes()) == 0 {
			t.Fatal("expected captured PCM frames in bounded output driver buffer")
		}
	})

	// -------------------------------------------------------------------------
	// STAGE 4: Priority Intercom / Announcement WAV Delivery into Active PCM
	// -------------------------------------------------------------------------
	t.Run("PriorityAnnouncementDeliversDecodedWAVIntoPCM", func(t *testing.T) {
		initialBytes := outDriver.TotalBytes()

		// Notification audio is registered under an opaque token; the session id
		// names that token, so the exact registered bytes are what play.
		const annToken = "feedfacefeedface"
		if err := announceProd.PutAsset(annToken, synthesizeWAV()); err != nil {
			t.Fatalf("PutAsset failed: %v", err)
		}
		annSess := source.Session{
			Source:   source.Announcement,
			ID:       "notify-" + annToken + "-1",
			Owner:    "doorbell_chime",
			Priority: source.AnnouncementPriority,
			Trusted:  true,
		}
		annSnap, err := ctrl.Select(ctx, annSess, true, time.Now().Add(time.Second))
		if err != nil {
			t.Fatalf("priority announcement Select failed: %v", err)
		}
		if annSnap.Active == nil || annSnap.Active.Session.Source != source.Announcement {
			t.Fatalf("expected announcement active, got %+v", annSnap.Active)
		}

		// Await announcement goroutine to push decoded chime frames
		time.Sleep(60 * time.Millisecond)

		if announceProd.FramesDelivered() == 0 {
			t.Fatalf("expected announcement frames delivered, got %d", announceProd.FramesDelivered())
		}
		if outDriver.TotalBytes() <= initialBytes {
			t.Fatalf("expected output driver bytes to advance with announcement PCM, was %d now %d", initialBytes, outDriver.TotalBytes())
		}

		// Release announcement to return output
		_, err = ctrl.Release(ctx, annSnap.Active.Ticket, time.Now().Add(time.Second))
		if err != nil {
			t.Fatalf("announcement release failed: %v", err)
		}
	})

	// -------------------------------------------------------------------------
	// STAGE 5: Verified Stop & Preemption Before Engine Command Confirmation
	// -------------------------------------------------------------------------
	t.Run("VerifiedStopPreemptsActiveSourceBeforeCommandConfirmation", func(t *testing.T) {
		// Re-engage Spotify stream
		spotSess := source.Session{
			Source:   source.Spotify,
			ID:       "sess-spotify-to-stop",
			Owner:    "spotify_connect",
			Priority: source.User,
			Trusted:  true,
		}
		snap, err := ctrl.Select(ctx, spotSess, true, time.Now().Add(time.Second))
		if err != nil {
			t.Fatalf("re-select spotify failed: %v", err)
		}
		activeTicket = snap.Active.Ticket

		// Now disable Spotify via control engine command
		// Gap 3 requirement: engine MUST verifiably release the active source BEFORE confirming the command
		_, _, err = engine.Submit("cmd-disable-spotify", "spotify_available", 0, 2*time.Second)
		if err != nil {
			t.Fatalf("engine.Submit failed: %v", err)
		}
		cmd := waitCmd(t, engine, "cmd-disable-spotify")
		if cmd.Status != "confirmed" {
			t.Fatalf("expected cmd-disable-spotify confirmed, got status=%s error=%s", cmd.Status, cmd.Error)
		}

		// Verify playback controller and output driver are verifiably idle and released
		ctrlSnap := ctrl.Snapshot()
		if ctrlSnap.Policy.Active != nil || ctrlSnap.Policy.Phase != "idle" {
			t.Fatalf("expected output idle after verified stop, got phase=%s active=%+v", ctrlSnap.Policy.Phase, ctrlSnap.Policy.Active)
		}
		if !ctrlSnap.PCM.OutputReleased {
			t.Fatal("expected PCM output driver verifiably released after stop confirmation")
		}

		// Re-enable Spotify for next test
		_, _, _ = engine.Submit("cmd-re-enable-spotify", "spotify_available", 1, time.Second)
		_ = waitCmd(t, engine, "cmd-re-enable-spotify")
	})

	// -------------------------------------------------------------------------
	// STAGE 6: Negative Stop Failure Propagation (Failed Stop Fails the Command)
	// -------------------------------------------------------------------------
	t.Run("StopFailurePropagatesToCommandOutcomeAndPreventsConfirmation", func(t *testing.T) {
		// Engage Spotify stream again
		spotSess := source.Session{
			Source:   source.Spotify,
			ID:       "sess-spotify-fail-stop",
			Owner:    "spotify_connect",
			Priority: source.User,
			Trusted:  true,
		}
		_, err := ctrl.Select(ctx, spotSess, true, time.Now().Add(time.Second))
		if err != nil {
			t.Fatalf("Select spotify failed: %v", err)
		}

		// Arm fault injection: Stop will simulate a driver failure/timeout
		spotFaulty.failStop = true
		defer func() { spotFaulty.failStop = false }()

		// Now attempt to disable Spotify via control command
		_, _, err = engine.Submit("cmd-fail-disable-spotify", "spotify_available", 0, 2*time.Second)
		if err != nil {
			t.Fatalf("engine.Submit failed: %v", err)
		}
		cmd := waitCmd(t, engine, "cmd-fail-disable-spotify")

		// CRUCIAL GAP 3 VERIFICATION: Command must NOT confirm when release failed!
		if cmd.Status == "confirmed" {
			t.Fatalf("SECURITY VIOLATION: command confirmed despite active source release failure! cmd=%+v", cmd)
		}
		if cmd.Status != "failed" && cmd.Status != "outcome_unknown" {
			t.Fatalf("expected failed or outcome_unknown status, got %s", cmd.Status)
		}
		if !strings.Contains(cmd.Error, "preemption release failed") && !strings.Contains(cmd.Error, "uncertain") {
			t.Fatalf("expected preemption failure error in command, got %s", cmd.Error)
		}

		// Verify software setting was NOT marked applied in engine settings!
		engSnap := engine.Snapshot()
		if engSnap.Settings["spotify_available"].Reported == false {
			t.Fatal("software setting spotify_available was falsely marked false despite release failure")
		}
	})

	_ = activeTicket
}

// TestHelperPlaybackALSAAdapter acts as the external C ALSA adapter process
// when invoked by TestEndToEndALSADriverPlaybackPipeline.
func TestHelperPlaybackALSAAdapter(t *testing.T) {
	if os.Getenv("SPS_E2E_ALSA_ADAPTER") != "1" {
		return
	}
	var args []string
	for i, a := range os.Args {
		if a == "--" {
			args = os.Args[i+1:]
			break
		}
	}
	if len(args) < 2 {
		os.Exit(64)
	}
	sockPath, device := args[0], args[1]
	conn, err := net.Dial("unix", sockPath)
	if err != nil {
		os.Exit(71)
	}
	defer conn.Close()

	var active bool
	var generation uint64
	var frames uint64
	hdr := make([]byte, pcm.HeaderBytes)
	body := make([]byte, pcm.MaxWirePayload)

	for {
		if _, err := io.ReadFull(conn, hdr); err != nil {
			if errors.Is(err, io.EOF) {
				os.Exit(0)
			}
			os.Exit(2)
		}
		if string(hdr[0:4]) != "PCM1" || binary.LittleEndian.Uint16(hdr[4:6]) != 1 {
			os.Exit(3)
		}
		op := pcm.Operation(binary.LittleEndian.Uint16(hdr[6:8]))
		nextGen := binary.LittleEndian.Uint64(hdr[16:24])
		first := binary.LittleEndian.Uint64(hdr[48:56])
		count := binary.LittleEndian.Uint32(hdr[56:60])
		dataBytes := binary.LittleEndian.Uint32(hdr[60:64])
		if dataBytes > 0 {
			if _, err := io.ReadFull(conn, body[:dataBytes]); err != nil {
				os.Exit(2)
			}
		}

		effect := pcm.Rejected
		switch op {
		case pcm.VerifyIdle:
			if active {
				effect = pcm.Unknown
			} else {
				effect = pcm.Idle
			}
		case pcm.Open:
			if !active && nextGen > generation && first == 0 {
				active = true
				generation = nextGen
				frames = 0
				effect = pcm.Accepted
			}
		case pcm.Write:
			if active && nextGen == generation && first == frames {
				frames += uint64(count)
				effect = pcm.Accepted
			}
		case pcm.Release:
			if active && nextGen == generation && first == frames {
				active = false
				effect = pcm.Released
				fmt.Fprintf(os.Stderr, "PCM_DEVICE device=%s gen=%d frames=%d released=1\n", device, generation, frames)
			}
		}

		copy(hdr[0:4], "PCMR")
		binary.LittleEndian.PutUint16(hdr[60:62], uint16(effect))
		binary.LittleEndian.PutUint16(hdr[62:64], 0)
		if _, err := conn.Write(hdr); err != nil {
			os.Exit(2)
		}
	}
}

func TestEndToEndALSADriverPlaybackPipeline(t *testing.T) {
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	alsaDrv, err := pcm.NewALSADriver(ctx, pcm.ALSAConfig{
		Device:         "hw:0,0",
		AdapterBinary:  exe,
		AdapterArgs:    []string{"-test.run=^TestHelperPlaybackALSAAdapter$", "--"},
		AdapterEnv:     []string{"SPS_E2E_ALSA_ADAPTER=1"},
		StartupTimeout: 3 * time.Second,
	})
	if err != nil {
		t.Fatalf("pcm.NewALSADriver failed: %v", err)
	}
	defer alsaDrv.Close()

	pcmEng, err := pcm.New(alsaDrv, pcm.Limits{OperationTimeout: 2 * time.Second})
	if err != nil {
		t.Fatalf("pcm.New failed: %v", err)
	}
	defer pcmEng.Close(ctx)

	format44 := pcm.Format{Rate: 44100, Channels: 2, Encoding: pcm.S16LE}
	announceProd, err := announcement.NewProducer()
	if err != nil {
		t.Fatal(err)
	}
	castProd, err := cast.NewProducer()
	if err != nil {
		t.Fatal(err)
	}

	ctrl, err := playback.New("boot_alsa_e2e", pcmEng, []playback.Registration{
		{Source: source.Announcement, Format: format44, Producer: announceProd, Scope: "lab_candidate"},
		{Source: source.Cast, Format: format44, Producer: castProd, Scope: "lab_candidate"},
	})
	if err != nil {
		t.Fatal(err)
	}

	announceProd.SetSessionEndHandler(func(lease source.Ticket, handle playback.Handle) {
		c, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_, _ = ctrl.ReleaseEnded(c, lease, handle, time.Now().Add(3*time.Second))
	})

	if _, err := ctrl.Reconcile(ctx, time.Now().Add(2*time.Second)); err != nil {
		t.Fatalf("Reconcile failed: %v", err)
	}

	// 1. Play short custom announcement through ALSADriver and verify natural release
	const token = "a1b2c3d4e5f60001"
	if err := announceProd.PutAsset(token, synthesizeWAV()); err != nil {
		t.Fatalf("PutAsset failed: %v", err)
	}
	annSess := source.Session{
		Source:   source.Announcement,
		ID:       "notify-" + token + "-1",
		Owner:    "alsa_chime",
		Priority: source.AnnouncementPriority,
		Trusted:  true,
	}
	if _, err := ctrl.Select(ctx, annSess, true, time.Now().Add(2*time.Second)); err != nil {
		t.Fatalf("Select announcement failed: %v", err)
	}

	// Wait for natural completion and verified ALSA drain/release
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		snap := ctrl.Snapshot()
		if snap.Policy.Phase == "idle" && snap.PCM.OutputReleased && snap.PCM.AcceptedFrames > 0 {
			break
		}
		time.Sleep(15 * time.Millisecond)
	}
	snap := ctrl.Snapshot()
	if snap.Policy.Phase != "idle" || !snap.PCM.OutputReleased {
		t.Fatalf("expected announcement to naturally release ALSA output, got %+v", snap)
	}

	// 2. Admit Cast session on the same ALSA driver after announcement finished
	castSess := source.Session{
		Source:   source.Cast,
		ID:       "cast-after-alsa-chime",
		Owner:    "google_cast",
		Priority: source.User,
		Trusted:  true,
	}
	castSnap, err := ctrl.Select(ctx, castSess, false, time.Now().Add(2*time.Second))
	if err != nil {
		t.Fatalf("Select cast after announcement failed: %v", err)
	}
	if err := castProd.IngestPCM(ctx, make([]byte, 1024*4)); err != nil {
		t.Fatalf("castProd.IngestPCM failed: %v", err)
	}
	if _, err := ctrl.Release(ctx, castSnap.Active.Ticket, time.Now().Add(2*time.Second)); err != nil {
		t.Fatalf("Release cast failed: %v", err)
	}

	_ = alsaDrv.Close()
	logOut := alsaDrv.Log()
	if !strings.Contains(logOut, "PCM_DEVICE device=hw:0,0 gen=1") || !strings.Contains(logOut, "PCM_DEVICE device=hw:0,0 gen=2 frames=1024 released=1") {
		t.Fatalf("expected both ALSA generations released in log, got %q", logOut)
	}
}

func TestEndToEndEmergencyPriorityAndLiveReceiverBridges(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	outDriver := pcm.NewNullDriver()
	pcmEng, err := pcm.New(outDriver, pcm.Limits{OperationTimeout: 2 * time.Second})
	if err != nil {
		t.Fatal(err)
	}
	defer pcmEng.Close(ctx)

	format44 := pcm.Format{Rate: 44100, Channels: 2, Encoding: pcm.S16LE}
	announceProd, err := announcement.NewProducer()
	if err != nil {
		t.Fatal(err)
	}
	aes67Prod, err := aes67.NewProducer()
	if err != nil {
		t.Fatal(err)
	}
	defer aes67Prod.Close()
	castProd, err := cast.NewProducer()
	if err != nil {
		t.Fatal(err)
	}
	defer castProd.Close()
	spotifyProd, err := spotify.NewProducer()
	if err != nil {
		t.Fatal(err)
	}
	defer spotifyProd.Close()

	compAnnounce := aes67.NewCompositeAnnouncementProducer(announceProd, aes67Prod)

	ctrl, err := playback.New("boot_bridges_e2e", pcmEng, []playback.Registration{
		{Source: source.Announcement, Format: format44, Producer: compAnnounce, Scope: "lab_candidate"},
		{Source: source.Cast, Format: format44, Producer: castProd, Scope: "lab_candidate"},
		{Source: source.Spotify, Format: format44, Producer: spotifyProd, Scope: "lab_candidate"},
	})
	if err != nil {
		t.Fatal(err)
	}
	castProd.Attach(ctrl)
	spotifyProd.Attach(ctrl)
	aes67Prod.Attach(ctrl)

	simBackend := &control.Simulated{Delay: 2 * time.Millisecond}
	engine, err := control.NewWithOptions(simBackend, control.Options{
		QueueDepth:   8,
		SourceRunner: ctrl.Runner(),
	})
	if err != nil {
		t.Fatal(err)
	}
	defer engine.Close()
	ctrl.SetAdmissionChecker(engine)
	engine.SetAnnouncementAssets(announceProd)

	if _, err := ctrl.Reconcile(ctx, time.Now().Add(2*time.Second)); err != nil {
		t.Fatalf("Reconcile failed: %v", err)
	}

	// 1. Priority Tiers: Siren (EmergencyPriority=4) preempts Chime (AnnouncementPriority=3),
	//    and Chime is rejected while Siren is active.
	const chimeToken = "chimetoken0001"
	const sirenToken = "sirentoken0001"
	if err := engine.PutAnnouncementAsset(chimeToken, synthesizeWAV()); err != nil {
		t.Fatal(err)
	}
	if err := engine.PutAnnouncementAsset(sirenToken, synthesizeWAV()); err != nil {
		t.Fatal(err)
	}

	// Start normal chime (priority 3 -> AnnouncementPriority)
	if _, _, err := engine.SubmitSource(control.SourceRequest{
		ID:        "src-chime-1",
		Operation: control.SelectSource,
		Source:    source.Announcement,
		SessionID: "notify-" + chimeToken + "-3",
		Takeover:  true,
		Timeout:   2 * time.Second,
	}); err != nil {
		t.Fatal(err)
	}
	waitSourceConfirmed(t, engine, "src-chime-1")

	// Preempt chime with emergency siren (priority 1 -> EmergencyPriority)
	if _, _, err := engine.SubmitSource(control.SourceRequest{
		ID:        "src-siren-1",
		Operation: control.SelectSource,
		Source:    source.Announcement,
		SessionID: "notify-" + sirenToken + "-1",
		Takeover:  true,
		Timeout:   2 * time.Second,
	}); err != nil {
		t.Fatal(err)
	}
	sirenCmd := waitSourceConfirmed(t, engine, "src-siren-1")
	if sirenCmd.Policy == nil || sirenCmd.Policy.Active == nil || sirenCmd.Policy.Active.Session.Priority != source.EmergencyPriority {
		t.Fatalf("expected EmergencyPriority active session, got %+v", sirenCmd.Policy)
	}

	// Attempt to displace active emergency siren with a normal chime -> must fail with higher-priority error
	if _, _, err := engine.SubmitSource(control.SourceRequest{
		ID:        "src-chime-2-blocked",
		Operation: control.SelectSource,
		Source:    source.Announcement,
		SessionID: "notify-" + chimeToken + "-2",
		Takeover:  true,
		Timeout:   2 * time.Second,
	}); err != nil {
		t.Fatal(err)
	}
	blockedCmd := waitSourceTerminal(t, engine, "src-chime-2-blocked")
	if blockedCmd.Status != "failed" || !strings.Contains(blockedCmd.Error, "higher-priority") {
		t.Fatalf("expected normal chime to be rejected by active emergency siren, got %+v", blockedCmd)
	}

	// Release siren so output returns to idle
	if _, err := ctrl.Release(ctx, sirenCmd.Policy.Active.Ticket, time.Now().Add(2*time.Second)); err != nil {
		t.Fatalf("release siren failed: %v", err)
	}

	// 2. Live Cast & Spotify IPC Socket Bridges
	castLn, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer castLn.Close()
	go func() { _ = castProd.Serve(ctx, castLn) }()

	castConn, err := net.Dial("tcp", castLn.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := castConn.Write(make([]byte, 512*4)); err != nil {
		t.Fatal(err)
	}
	_ = castConn.Close()

	// Wait for Cast IPC stream to deliver frames and release cleanly on EOF
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if castProd.FramesDelivered() >= 512 && ctrl.Snapshot().Policy.Phase == "idle" {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if castProd.FramesDelivered() < 512 || ctrl.Snapshot().Policy.Phase != "idle" {
		t.Fatalf("expected cast IPC stream to deliver >=512 frames and return to idle, frames=%d snap=%+v", castProd.FramesDelivered(), ctrl.Snapshot())
	}

	// 3. Live AES67 UDP RTP Bridge
	udpConn, err := net.ListenPacket("udp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer udpConn.Close()
	go func() { _ = aes67Prod.ServeUDP(ctx, udpConn) }()

	sender, err := net.Dial("udp", udpConn.LocalAddr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer sender.Close()
	rtpPkt := &aes67.Packet{
		Header: aes67.Header{
			Version:        2,
			PayloadType:    aes67.PayloadTypeL16,
			SequenceNumber: 1,
			Timestamp:      48000,
			SSRC:           0x99887766,
		},
		Payload: aes67.EncodeL16(make([]int16, 96)),
	}
	rawRTP, err := rtpPkt.Marshal()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := sender.Write(rawRTP); err != nil {
		t.Fatal(err)
	}
	deadline = time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if aes67Prod.PacketsDelivered() >= 1 && ctrl.Snapshot().Policy.Phase == "idle" {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if aes67Prod.PacketsDelivered() < 1 {
		t.Fatalf("expected AES67 UDP bridge to deliver at least 1 RTP packet, got %d", aes67Prod.PacketsDelivered())
	}
}

func waitSourceTerminal(t *testing.T, e *control.Engine, id string) control.SourceCommand {
	t.Helper()
	limit := time.Now().Add(3 * time.Second)
	for time.Now().Before(limit) {
		c, ok := e.SourceCommand(id)
		if ok && c.Status != "accepted" && c.Status != "running" {
			return c
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatalf("source command %s did not finish", id)
	return control.SourceCommand{}
}

func waitSourceConfirmed(t *testing.T, e *control.Engine, id string) control.SourceCommand {
	t.Helper()
	c := waitSourceTerminal(t, e, id)
	if c.Status != "confirmed" {
		t.Fatalf("expected source command %s confirmed, got %+v", id, c)
	}
	return c
}
