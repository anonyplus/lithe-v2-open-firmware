package airplay

import (
	"context"
	"encoding/hex"
	"io"
	"net"
	"strings"
	"testing"
	"time"

	"speakerplatform/internal/control"
	"speakerplatform/internal/pcm"
	"speakerplatform/internal/playback"
	"speakerplatform/internal/receiver"
	"speakerplatform/internal/source"
)

func TestServiceDNSAdvertisement(t *testing.T) {
	cfg := ServiceConfig{
		DeviceName:  "Kitchen Ceiling",
		DeviceMAC:   "AA:BB:CC:DD:EE:FF",
		AirPlayPort: 7000,
		NonceHex:    strings.Repeat("a", 32),
	}

	svc := &Service{cfg: cfg}
	ad := svc.DNSAdvertisement()

	if ad.ServiceName != "Kitchen Ceiling._airplay._tcp.local." {
		t.Errorf("unexpected ServiceName: %s", ad.ServiceName)
	}

	if ad.RAOPName != "AABBCCDDEEFF@Kitchen Ceiling._raop._tcp.local." {
		t.Errorf("unexpected RAOPName: %s", ad.RAOPName)
	}

	if ad.Port != 7000 {
		t.Errorf("expected port 7000, got %d", ad.Port)
	}

	if ad.AirPlayTXT["deviceid"] != "aa:bb:cc:dd:ee:ff" {
		t.Errorf("expected lowercase colon-delimited deviceid, got %s", ad.AirPlayTXT["deviceid"])
	}

	if ad.AirPlayTXT["model"] != "LitheAudioV2" {
		t.Errorf("expected model LitheAudioV2, got %s", ad.AirPlayTXT["model"])
	}

	if ad.RAOPTXT["sr"] != "44100,48000" || ad.RAOPTXT["ss"] != "16" || ad.RAOPTXT["ch"] != "2" {
		t.Errorf("invalid audio formats in RAOP TXT: %+v", ad.RAOPTXT)
	}
}

func TestServiceLifecycleAndHelloHandshake(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("Listen failed: %v", err)
	}
	defer ln.Close()

	out := &nullDriver{}
	engine, err := pcm.New(out, pcm.Limits{})
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		ctx, cancel := context.WithTimeout(context.Background(), time.Second)
		defer cancel()
		_ = engine.Close(ctx)
	}()

	format := pcm.Format{Rate: 44100, Channels: 2, Encoding: pcm.S16LE}

	// Create playback controller with an airplay registration
	ctrl, err := playback.New("boot_svc_test", engine, []playback.Registration{
		{
			Source:   source.AirPlay,
			Format:   format,
			Producer: &mockProducer{},
			Scope:    "lab_candidate",
		},
	})
	if err != nil {
		t.Fatal(err)
	}

	nonceHex := strings.Repeat("b", 32)
	cfg := ServiceConfig{
		DeviceName:  "Test Speaker",
		DeviceMAC:   "11:22:33:44:55:66",
		Format:      format,
		NonceHex:    nonceHex,
		AirPlayPort: 7000,
		Process: receiver.Token{
			ID:         "shairport",
			Instance:   nonceHex,
			Generation: 1,
		},
	}

	svc, err := NewService(ln, cfg, ctrl)
	if err != nil {
		t.Fatalf("NewService failed: %v", err)
	}
	defer svc.Close()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	serveErr := make(chan error, 1)
	go func() {
		serveErr <- svc.Serve(ctx)
	}()

	// Connect client to service
	conn, err := net.Dial("tcp", ln.Addr().String())
	if err != nil {
		t.Fatalf("Dial failed: %v", err)
	}
	defer conn.Close()

	// Send Hello packet
	var nonce [16]byte
	nBytes, _ := hex.DecodeString(nonceHex)
	copy(nonce[:], nBytes)

	helloHdr := Header{
		Operation: Hello,
		Sequence:  1,
		Nonce:     nonce,
		Clock:     1,
	}

	pkt := encode(helloHdr, "SPSN", 0)
	if _, err := conn.Write(pkt); err != nil {
		t.Fatalf("write hello failed: %v", err)
	}

	// Read acknowledgement
	var ack [HeaderBytes]byte
	if _, err := io.ReadFull(conn, ack[:]); err != nil {
		t.Fatalf("read ack failed: %v", err)
	}

	if string(ack[:4]) != "SPSA" {
		t.Fatalf("expected SPSA magic, got %s", string(ack[:4]))
	}

	// Close service and verify clean shutdown
	cancel()
	_ = svc.Close()

	select {
	case err := <-serveErr:
		if err != nil && err != context.Canceled && !strings.Contains(err.Error(), "closed") {
			t.Fatalf("unexpected serve error: %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatalf("timeout waiting for serve shutdown")
	}
}

func TestServiceEndToEndPlaybackStreamingAndStop(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("Listen failed: %v", err)
	}
	defer ln.Close()

	out := &nullDriver{}
	engine, err := pcm.New(out, pcm.Limits{})
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		ctx, cancel := context.WithTimeout(context.Background(), time.Second)
		defer cancel()
		_ = engine.Close(ctx)
	}()

	format := pcm.Format{Rate: 44100, Channels: 2, Encoding: pcm.S16LE}
	nonceHex := strings.Repeat("c", 32)
	cfg := ServiceConfig{
		DeviceName:  "Living Room Speaker",
		DeviceMAC:   "AA:BB:CC:11:22:33",
		Format:      format,
		NonceHex:    nonceHex,
		AirPlayPort: 7000,
	}

	// 1. Create Service first without a controller
	svc, err := NewService(ln, cfg, nil)
	if err != nil {
		t.Fatalf("NewService failed: %v", err)
	}
	defer svc.Close()

	// 2. Instantiate Controller with Service as the registered playback.Producer
	ctrl, err := playback.New("boot_e2e_airplay", engine, []playback.Registration{
		{
			Source:   source.AirPlay,
			Format:   format,
			Producer: svc,
			Scope:    "lab_candidate",
		},
	})
	if err != nil {
		t.Fatalf("playback.New failed: %v", err)
	}

	// 3. Attach Controller to Service
	if err := svc.Attach(ctrl); err != nil {
		t.Fatalf("svc.Attach failed: %v", err)
	}

	// 4. Start Service serving in background
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	serveErr := make(chan error, 1)
	go func() {
		serveErr <- svc.Serve(ctx)
	}()

	// 5. Connect simulated Shairport Sync native audio backend
	clientConn, err := net.Dial("tcp", ln.Addr().String())
	if err != nil {
		t.Fatalf("Dial failed: %v", err)
	}
	defer clientConn.Close()

	c := &wireClient{
		conn:       clientConn,
		session:    1,
		connection: 42,
		format:     format,
	}
	for i := range c.nonce {
		c.nonce[i] = 0xcc
	}

	// 6. Complete full handshake: Hello -> Open -> Ready
	start(t, c)

	// Verify Controller policy transitioned to active AirPlay stream
	snap := ctrl.Snapshot()
	if snap.Policy.Phase != "active" {
		t.Fatalf("expected active policy phase, got %s", snap.Policy.Phase)
	}
	if snap.Binding == nil || snap.Binding.Session.Source != source.AirPlay {
		t.Fatalf("expected AirPlay binding, got %+v", snap.Binding)
	}

	// 7. Stream timed PCM audio frames
	payload := []byte{10, 11, 12, 13, 14, 15, 16, 17}
	if c.request(t, Audio, payload) != Accepted {
		t.Fatal("audio packet rejected")
	}

	peer := svc.ActivePeer()
	if peer == nil {
		t.Fatal("expected non-nil ActivePeer")
	}
	peerSnap := peer.Snapshot()
	if peerSnap.TimedFrames != 2 || peerSnap.LastRTP != 12345 {
		t.Fatalf("unexpected peer timed frames evidence: %+v", peerSnap)
	}

	// 8. Send Stop request and verify drain to idle
	if c.request(t, Stop, nil) != Accepted {
		t.Fatal("stop packet rejected")
	}

	finalSnap := ctrl.Snapshot()
	if finalSnap.Policy.Phase != "idle" || !finalSnap.PCM.OutputReleased {
		t.Fatalf("expected idle and released output, got phase=%s released=%v",
			finalSnap.Policy.Phase, finalSnap.PCM.OutputReleased)
	}

	out.mu.Lock()
	if !strings.EqualFold(hex.EncodeToString(out.bytes), hex.EncodeToString(payload)) {
		t.Fatalf("PCM output mismatch: got %x, expected %x", out.bytes, payload)
	}
	out.mu.Unlock()

	// 9. Shutdown service cleanly
	cancel()
	_ = svc.Close()
	select {
	case err := <-serveErr:
		if err != nil && err != context.Canceled && !strings.Contains(err.Error(), "closed") {
			t.Fatalf("unexpected serve error: %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timeout waiting for serve shutdown")
	}
}

func TestServiceEndToEndControlEngineSSEObservation(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("Listen failed: %v", err)
	}
	defer ln.Close()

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

	format := pcm.Format{Rate: 44100, Channels: 2, Encoding: pcm.S16LE}
	nonceHex := strings.Repeat("d", 32)
	cfg := ServiceConfig{
		DeviceName:  "Kitchen Speaker",
		DeviceMAC:   "11:22:33:44:55:66",
		Format:      format,
		NonceHex:    nonceHex,
		AirPlayPort: 7000,
	}

	svc, err := NewService(ln, cfg, nil)
	if err != nil {
		t.Fatalf("NewService failed: %v", err)
	}
	defer svc.Close()

	ctrl, err := playback.New("boot_sse_airplay", pcmEng, []playback.Registration{
		{
			Source:   source.AirPlay,
			Format:   format,
			Producer: svc,
			Scope:    "lab_candidate",
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := svc.Attach(ctrl); err != nil {
		t.Fatal(err)
	}

	backend := &control.Simulated{Delay: 10 * time.Millisecond}
	engine, err := control.NewWithOptions(backend, control.Options{
		QueueDepth:   8,
		SourceRunner: ctrl.Runner(),
	})
	if err != nil {
		t.Fatal(err)
	}
	defer engine.Close()

	eventCh, unsubscribe, err := engine.Subscribe()
	if err != nil {
		t.Fatal(err)
	}
	defer unsubscribe()

	// Drain initial snapshot
	select {
	case ev := <-eventCh:
		if ev.Type != "snapshot" {
			t.Fatalf("expected initial snapshot event, got %s", ev.Type)
		}
	case <-time.After(time.Second):
		t.Fatal("timed out waiting for initial snapshot")
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go svc.Serve(ctx)

	clientConn, err := net.Dial("tcp", ln.Addr().String())
	if err != nil {
		t.Fatalf("Dial failed: %v", err)
	}
	defer clientConn.Close()

	c := &wireClient{
		conn:       clientConn,
		session:    1,
		connection: 55,
		format:     format,
	}
	for i := range c.nonce {
		c.nonce[i] = 0xdd
	}

	// Handshake: Hello -> Open -> Ready
	start(t, c)

	for {
		select {
		case ev := <-eventCh:
			t.Logf("Received event: type=%s reported=%s policy=%+v", ev.Type, ev.Snapshot.Source.Reported, ev.Snapshot.Source.Policy)
			if ev.Snapshot.Source.Reported == "airplay" {
				goto airplayStarted
			}
		case <-time.After(2 * time.Second):
			t.Fatal("timed out waiting for airplay start SSE event")
		}
	}
airplayStarted:

	// Stop session
	if c.request(t, Stop, nil) != Accepted {
		t.Fatal("stop packet rejected")
	}

	// Verify SSE event triggered for idle release
	for {
		select {
		case ev := <-eventCh:
			t.Logf("Stop event: type=%s reported=%s phase=%s", ev.Type, ev.Snapshot.Source.Reported, ev.Snapshot.Source.Policy.Phase)
			if ev.Snapshot.Source.Reported == "none" {
				goto stoppedCleanly
			}
		case <-time.After(2 * time.Second):
			t.Fatal("timed out waiting for idle SSE event")
		}
	}
stoppedCleanly:
}

type mockProducer struct{}

func (m *mockProducer) Idle(context.Context) (bool, error) { return true, nil }
func (m *mockProducer) Start(_ context.Context, r playback.StartRequest) (playback.Started, error) {
	return playback.Started{Lease: r.Lease, Handle: playback.Handle{Process: receiver.Token{ID: "mock", Instance: strings.Repeat("a", 32), Generation: 1}, Session: "s1"}}, nil
}
func (m *mockProducer) Stop(context.Context, playback.Handle) (playback.Stopped, error) {
	return playback.Stopped{Stopped: true}, nil
}

type testPolicyBridge struct {
	svc    *Service
	btPair bool
	volMap map[string]int
}

func (b *testPolicyBridge) OnSoftwareVolume(field string, pct int) {
	b.volMap[field] = pct
}

func (b *testPolicyBridge) OnAirPlayAuth(enabled bool, snippet string) {
	b.svc.ApplyAuthPolicy(enabled, snippet)
}

func (b *testPolicyBridge) OnBluetoothGuestPairing(allow bool) {
	b.btPair = allow
}

func TestEngineSoftwarePolicyHookDrivesAirPlayAuthAndVolumes(t *testing.T) {
	svc := &Service{
		cfg: ServiceConfig{
			DeviceName:  "Kitchen Ceiling",
			DeviceMAC:   "AA:BB:CC:DD:EE:FF",
			AirPlayPort: 7000,
			NonceHex:    strings.Repeat("c", 32),
		},
	}
	eng, err := control.New(&control.Simulated{}, 8)
	if err != nil {
		t.Fatal(err)
	}
	defer eng.Close()

	bridge := &testPolicyBridge{svc: svc, volMap: map[string]int{}}
	eng.SetSoftwarePolicyHook(bridge)

	if ad := svc.DNSAdvertisement(); ad.AirPlayTXT["pw"] != "false" || ad.AirPlayTXT["flags"] != "0x4" {
		t.Fatalf("expected initial pw=false flags=0x4, got %+v", ad.AirPlayTXT)
	}

	if err := eng.SetAirPlayPassword("KitchenSecret"); err != nil {
		t.Fatal(err)
	}
	if _, _, err := eng.Submit("enable-auth", "airplay_auth_enabled", 1, time.Second); err != nil {
		t.Fatal(err)
	}
	if _, _, err := eng.Submit("set-ptt-vol", "volume_phone_ptt", 65, time.Second); err != nil {
		t.Fatal(err)
	}
	if _, _, err := eng.Submit("enable-bt-pair", "bluetooth_pairable", 1, time.Second); err != nil {
		t.Fatal(err)
	}

	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		c1, _ := eng.Command("enable-auth")
		c2, _ := eng.Command("set-ptt-vol")
		c3, _ := eng.Command("enable-bt-pair")
		if c1.Status == "confirmed" && c2.Status == "confirmed" && c3.Status == "confirmed" {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}

	ad := svc.DNSAdvertisement()
	if ad.AirPlayTXT["pw"] != "true" || ad.AirPlayTXT["flags"] != "0x84" || ad.RAOPTXT["pw"] != "true" {
		t.Fatalf("expected pw=true flags=0x84 after enabling auth, got AirPlayTXT=%+v RAOPTXT=%+v", ad.AirPlayTXT, ad.RAOPTXT)
	}
	cfgText := svc.RenderConfig()
	if !strings.Contains(cfgText, `password = "KitchenSecret";`) {
		t.Fatalf("expected rendered Shairport config to include password, got:\n%s", cfgText)
	}
	if bridge.volMap["volume_phone_ptt"] != 65 {
		t.Fatalf("expected volume_phone_ptt=65 on hook, got %d", bridge.volMap["volume_phone_ptt"])
	}
	if !bridge.btPair {
		t.Fatal("expected bluetooth_pairable=true on hook")
	}
}
