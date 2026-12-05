package pairingclient

import (
	"context"
	"errors"
	"net"
	"net/http"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"speakerplatform/internal/control"
	"speakerplatform/internal/legacy"
	"speakerplatform/internal/pairing"
	"speakerplatform/internal/pairingapi"
	"speakerplatform/internal/source"
)

type testClock struct {
	mu sync.Mutex
	at time.Time
}

func newTestClock() *testClock {
	return &testClock{at: time.Date(2026, 11, 4, 18, 0, 0, 0, time.UTC)}
}

func (c *testClock) now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.at
}

func (c *testClock) add(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.at = c.at.Add(d)
}

type pipeAddr string

func (a pipeAddr) Network() string { return "tcp" }
func (a pipeAddr) String() string  { return string(a) }

type pipeListener struct {
	addr   pipeAddr
	conns  chan net.Conn
	closed chan struct{}
	once   sync.Once
}

func newPipeListener(addr string) *pipeListener {
	return &pipeListener{
		addr:   pipeAddr(addr),
		conns:  make(chan net.Conn),
		closed: make(chan struct{}),
	}
}

func (l *pipeListener) Accept() (net.Conn, error) {
	select {
	case <-l.closed:
		return nil, net.ErrClosed
	case c := <-l.conns:
		return c, nil
	}
}

func (l *pipeListener) Close() error {
	l.once.Do(func() { close(l.closed) })
	return nil
}

func (l *pipeListener) Addr() net.Addr { return l.addr }

func (l *pipeListener) DialContext(ctx context.Context, _, _ string) (net.Conn, error) {
	c1, c2 := net.Pipe()
	select {
	case <-l.closed:
		_ = c1.Close()
		_ = c2.Close()
		return nil, net.ErrClosed
	case <-ctx.Done():
		_ = c1.Close()
		_ = c2.Close()
		return nil, ctx.Err()
	case l.conns <- c1:
		return c2, nil
	}
}

func canDialLoopback() bool {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return false
	}
	defer ln.Close()
	c, err := net.DialTimeout("tcp", ln.Addr().String(), 200*time.Millisecond)
	if err != nil {
		return false
	}
	_ = c.Close()
	return true
}

type serverFixture struct {
	deviceID string
	identity *pairing.Identity
	manager  *pairing.Manager
	server   *pairingapi.Server
	pin      string
	baseURL  string
	dial     DialFunc
}

func startServerFixture(t *testing.T, deviceID string, simulateSources bool, edit func(*pairing.Config), withPIN bool, opts ...pairingapi.Option) *serverFixture {
	t.Helper()
	engine, err := control.NewWithOptions(&control.Simulated{Delay: time.Millisecond}, control.Options{
		QueueDepth:            8,
		SimulateSources:       simulateSources,
		SourceSimulationDelay: time.Millisecond,
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(engine.Close)

	identity, err := pairing.NewIdentity(deviceID, nil)
	if err != nil {
		t.Fatal(err)
	}
	cfg := pairing.Config{DeviceID: deviceID}
	if edit != nil {
		edit(&cfg)
	}
	manager, err := pairing.New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	pin := ""
	if withPIN {
		if pin, err = manager.RotatePIN(); err != nil {
			t.Fatal(err)
		}
	}
	srv, err := pairingapi.New(engine, identity, manager, opts...)
	if err != nil {
		t.Fatal(err)
	}
	var ln net.Listener
	var dial DialFunc
	if canDialLoopback() {
		ln, err = srv.Listen("127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
	} else {
		pl := newPipeListener("127.0.0.1:49443")
		ln = pl
		dial = pl.DialContext
	}
	done := make(chan error, 1)
	go func() { done <- srv.Serve(ln) }()
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = srv.Shutdown(ctx)
		_ = ln.Close()
		select {
		case err := <-done:
			if err != nil && !errors.Is(err, http.ErrServerClosed) && !errors.Is(err, net.ErrClosed) {
				t.Errorf("serve: %v", err)
			}
		case <-time.After(5 * time.Second):
			t.Error("server did not stop")
		}
	})
	return &serverFixture{
		deviceID: deviceID,
		identity: identity,
		manager:  manager,
		server:   srv,
		pin:      pin,
		baseURL:  "https://" + ln.Addr().String(),
		dial:     dial,
	}
}

func TestProbeDescriptorAndConfigurationBounds(t *testing.T) {
	f := startServerFixture(t, "kitchen-a1", false, nil, true)
	ctx := context.Background()

	desc, err := ProbeDescriptor(ctx, f.baseURL, "kitchen-a1", WithProbeDialer(f.dial))
	if err != nil {
		t.Fatalf("ProbeDescriptor: %v", err)
	}
	if desc.Device != "kitchen-a1" || desc.Fingerprint != f.identity.Fingerprint() || !desc.PINSet || desc.TLSMinimum != "1.3" || desc.ProofFormat != pairing.ProofFormat {
		t.Fatalf("unexpected descriptor: %+v", desc)
	}

	// Wrong expected device ID fails during TLS SAN verification.
	if _, err := ProbeDescriptor(ctx, f.baseURL, "living-room", WithProbeDialer(f.dial)); err == nil {
		t.Fatal("ProbeDescriptor accepted wrong expected device id")
	}

	// Plaintext and non-loopback targets are rejected before dialing.
	for _, badURL := range []string{
		"http://127.0.0.1:8443",
		"https://localhost:8443",
		"https://192.168.50.55:8443",
		"https://0.0.0.0:8443",
		"https://127.0.0.1:8443/extra",
		"https://127.0.0.1:8443?query=1",
	} {
		if _, err := ProbeDescriptor(ctx, badURL, "kitchen-a1"); !errors.Is(err, ErrConfig) {
			t.Fatalf("bad URL %q not rejected with ErrConfig: %v", badURL, err)
		}
	}

	// Invalid New configurations fail closed.
	for _, cfg := range []Config{
		{BaseURL: "http://127.0.0.1:9000", DeviceID: "kitchen-a1", Fingerprint: desc.Fingerprint},
		{BaseURL: f.baseURL, DeviceID: "BAD_ID", Fingerprint: desc.Fingerprint},
		{BaseURL: f.baseURL, DeviceID: "kitchen-a1", Fingerprint: "not-hex"},
		{BaseURL: f.baseURL, DeviceID: "kitchen-a1", Fingerprint: desc.Fingerprint, Token: "short"},
		{BaseURL: f.baseURL, DeviceID: "kitchen-a1", Fingerprint: desc.Fingerprint, Timeout: 10 * time.Millisecond},
	} {
		if _, err := New(cfg); !errors.Is(err, ErrConfig) {
			t.Fatalf("invalid config %+v accepted: %v", cfg, err)
		}
	}
}

func TestPinnedClientRejectsCertificateSubstitution(t *testing.T) {
	f1 := startServerFixture(t, "kitchen-a1", false, nil, true)
	f2 := startServerFixture(t, "kitchen-a1", false, nil, true)
	if f1.identity.Fingerprint() == f2.identity.Fingerprint() {
		t.Fatal("distinct identities produced identical fingerprints")
	}

	// Pin f1's fingerprint but point at f2 (same device ID, different key).
	client, err := New(Config{
		BaseURL:     f2.baseURL,
		DeviceID:    "kitchen-a1",
		Fingerprint: f1.identity.Fingerprint(),
		Token:       strings.Repeat("a", 64),
		DialContext: f2.dial,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer client.CloseIdleConnections()

	if _, err := client.Describe(context.Background()); !errors.Is(err, ErrIdentityMismatch) {
		t.Fatalf("expected ErrIdentityMismatch on substituted certificate, got %v", err)
	}
	if _, err := client.State(context.Background()); !errors.Is(err, ErrIdentityMismatch) {
		t.Fatalf("expected ErrIdentityMismatch on authenticated route, got %v", err)
	}
}

func TestPairAndFullSettingsSourceAndSSEFlow(t *testing.T) {
	storePath := filepath.Join(t.TempDir(), "server-pairing.json")
	serverStore, err := pairing.NewStore(storePath)
	if err != nil {
		t.Fatal(err)
	}
	f := startServerFixture(t, "kitchen-a1", true, nil, true, pairingapi.WithStore(serverStore))
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	desc, err := ProbeDescriptor(ctx, f.baseURL, "kitchen-a1", WithProbeDialer(f.dial))
	if err != nil {
		t.Fatal(err)
	}
	client, err := New(Config{
		BaseURL:     f.baseURL,
		DeviceID:    desc.Device,
		Fingerprint: desc.Fingerprint,
		DialContext: f.dial,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer client.CloseIdleConnections()

	// Unauthenticated calls fail with ErrUnauthorized before pairing.
	if _, err := client.State(ctx); !errors.Is(err, ErrUnauthorized) {
		t.Fatalf("expected ErrUnauthorized before pairing, got %v", err)
	}

	cred, err := client.Pair(ctx, f.pin, "Home Assistant")
	if err != nil {
		t.Fatalf("Pair: %v", err)
	}
	if cred.DeviceID != "kitchen-a1" || cred.Fingerprint != desc.Fingerprint || len(cred.Token) != 64 || len(cred.TokenID) != 16 {
		t.Fatalf("unexpected credential: %+v", cred)
	}

	// Persist and reload the client credential into a second Client instance.
	credStore, err := NewCredentialStore(filepath.Join(t.TempDir(), "client-cred.json"))
	if err != nil {
		t.Fatal(err)
	}
	if err := credStore.Save(cred); err != nil {
		t.Fatalf("Save credential: %v", err)
	}
	loadedCred, err := credStore.Load("kitchen-a1")
	if err != nil {
		t.Fatalf("Load credential: %v", err)
	}
	client2, err := New(Config{
		BaseURL:     f.baseURL,
		DeviceID:    loadedCred.DeviceID,
		Fingerprint: loadedCred.Fingerprint,
		Token:       loadedCred.Token,
		DialContext: f.dial,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer client2.CloseIdleConnections()

	caps, err := client2.Capabilities(ctx)
	if err != nil {
		t.Fatalf("Capabilities: %v", err)
	}
	if caps.APIVersion != control.APIVersion || caps.SchemaVersion != control.SchemaVersion || !caps.SourceControl.Available || len(caps.Fields) != len(legacy.Fields()) {
		t.Fatalf("unexpected capabilities: %+v", caps)
	}

	// Subscribe to SSE before submitting setting and source commands.
	streamCtx, streamCancel := context.WithCancel(ctx)
	defer streamCancel()
	events, errs, err := client2.SubscribeEvents(streamCtx)
	if err != nil {
		t.Fatalf("SubscribeEvents: %v", err)
	}
	firstEv := <-events
	if firstEv.Type != "snapshot" || firstEv.Event.Snapshot.HardwareConnected {
		t.Fatalf("unexpected initial SSE event: %+v", firstEv)
	}

	// Submit a setting command, replay it idempotently, and detect a conflict.
	res, err := client2.SubmitCommand(ctx, "cmd-bass-1", "bass", 3, 1000)
	if err != nil || res.Replayed {
		t.Fatalf("SubmitCommand: %+v %v", res, err)
	}
	replay, err := client2.SubmitCommand(ctx, "cmd-bass-1", "bass", 3, 1000)
	if err != nil || !replay.Replayed {
		t.Fatalf("SubmitCommand replay: %+v %v", replay, err)
	}
	if _, err := client2.SubmitCommand(ctx, "cmd-bass-1", "bass", -2, 1000); !errors.Is(err, ErrConflict) {
		t.Fatalf("expected ErrConflict on mismatched replay value, got %v", err)
	}

	// Wait for confirmed setting event on SSE.
	confirmedSetting := false
	for !confirmedSetting {
		select {
		case ev := <-events:
			if ev.Event.Command != nil && ev.Event.Command.ID == "cmd-bass-1" && ev.Event.Command.Status == "confirmed" {
				confirmedSetting = true
			}
		case err := <-errs:
			t.Fatalf("SSE error: %v", err)
		case <-ctx.Done():
			t.Fatal("timed out waiting for confirmed setting SSE event")
		}
	}

	cmdStatus, err := client2.Command(ctx, "cmd-bass-1")
	if err != nil || cmdStatus.Status != "confirmed" {
		t.Fatalf("Command: %+v %v", cmdStatus, err)
	}

	// Reconcile, select AirPlay, and release via source commands.
	if _, err := client2.SubmitSource(ctx, SourceCommandRequest{
		ID:        "src-reconcile",
		Operation: control.ReconcileSource,
	}); err != nil {
		t.Fatalf("SubmitSource reconcile: %v", err)
	}
	waitSourceConfirmed(t, ctx, client2, "src-reconcile")

	if _, err := client2.SubmitSource(ctx, SourceCommandRequest{
		ID:        "src-airplay",
		Operation: control.SelectSource,
		Source:    source.AirPlay,
		SessionID: "living-ipad",
	}); err != nil {
		t.Fatalf("SubmitSource select: %v", err)
	}
	selected := waitSourceConfirmed(t, ctx, client2, "src-airplay")
	if selected.Policy == nil || selected.Policy.Active == nil || selected.Policy.Active.Session.Source != source.AirPlay {
		t.Fatalf("unexpected active source policy: %+v", selected.Policy)
	}

	lease := selected.Policy.Active.Ticket
	if _, err := client2.SubmitSource(ctx, SourceCommandRequest{
		ID:        "src-release",
		Operation: control.ReleaseSource,
		Lease:     &lease,
	}); err != nil {
		t.Fatalf("SubmitSource release: %v", err)
	}
	released := waitSourceConfirmed(t, ctx, client2, "src-release")
	if released.Policy == nil || released.Policy.Active != nil || !released.Policy.OutputKnown {
		t.Fatalf("unexpected released source policy: %+v", released.Policy)
	}

	// Check pairing status and revoke the token.
	pStatus, err := client2.PairingStatus(ctx)
	if err != nil || pStatus.Tokens != 1 || pStatus.Paired != 1 {
		t.Fatalf("PairingStatus: %+v %v", pStatus, err)
	}
	streamCancel()
	if err := client2.RevokeToken(ctx, cred.TokenID); err != nil {
		t.Fatalf("RevokeToken: %v", err)
	}
	if _, err := client2.State(ctx); !errors.Is(err, ErrUnauthorized) {
		t.Fatalf("revoked token still accepted: %v", err)
	}
}

func waitSourceConfirmed(t *testing.T, ctx context.Context, c *Client, id string) control.SourceCommand {
	t.Helper()
	for {
		cmd, err := c.SourceCommand(ctx, id)
		if err != nil {
			t.Fatalf("SourceCommand(%s): %v", id, err)
		}
		if cmd.Status == "confirmed" {
			return cmd
		}
		if cmd.Status == "failed" || cmd.Status == "outcome_unknown" {
			t.Fatalf("SourceCommand(%s) terminal failure: %+v", id, cmd)
		}
		select {
		case <-ctx.Done():
			t.Fatalf("timeout waiting for source command %s", id)
		case <-time.After(2 * time.Millisecond):
		}
	}
}

func TestWrongPINCooldownAndNoPINHandling(t *testing.T) {
	clock := newTestClock()
	f := startServerFixture(t, "kitchen-a1", false, func(c *pairing.Config) {
		c.Now = clock.now
		c.MaxAttempts = 1
		c.Cooldown = 45 * time.Second
	}, true)
	ctx := context.Background()

	client, err := New(Config{
		BaseURL:     f.baseURL,
		DeviceID:    "kitchen-a1",
		Fingerprint: f.identity.Fingerprint(),
		DialContext: f.dial,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer client.CloseIdleConnections()

	wrongPIN := "00000000"
	if f.pin == wrongPIN {
		wrongPIN = "99999999"
	}
	if _, err := client.Pair(ctx, wrongPIN, "Pixel"); !errors.Is(err, ErrProofRejected) {
		t.Fatalf("expected ErrProofRejected, got %v", err)
	}

	// Next attempt hits cooldown with Retry-After parsed into CooldownError.
	_, err = client.Pair(ctx, f.pin, "Pixel")
	var cdErr *CooldownError
	if !errors.As(err, &cdErr) || !errors.Is(err, pairing.ErrCooldown) || cdErr.RetryAfter < time.Second {
		t.Fatalf("expected CooldownError with RetryAfter, got %T %v", err, err)
	}

	// Device with no PIN set returns ErrNoPIN.
	noPINFixture := startServerFixture(t, "bedroom-b2", false, nil, false)
	noPINClient, err := New(Config{
		BaseURL:     noPINFixture.baseURL,
		DeviceID:    "bedroom-b2",
		Fingerprint: noPINFixture.identity.Fingerprint(),
		DialContext: noPINFixture.dial,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer noPINClient.CloseIdleConnections()
	if _, err := noPINClient.Pair(ctx, "12345678", "Pixel"); !errors.Is(err, ErrNoPIN) {
		t.Fatalf("expected ErrNoPIN, got %v", err)
	}
}

func TestCredentialStoreValidationAndTamperRejection(t *testing.T) {
	clock := newTestClock()
	store, err := NewCredentialStore(filepath.Join(t.TempDir(), "cred.json"))
	if err != nil {
		t.Fatal(err)
	}
	store.now = clock.now

	valid := ClientCredential{
		Version:     1,
		DeviceID:    "kitchen-a1",
		Fingerprint: strings.Repeat("a1", 32),
		TokenID:     strings.Repeat("b2", 8),
		Token:       strings.Repeat("c3", 32),
		Name:        "HA Native Client",
		ExpiresAt:   clock.now().Add(24 * time.Hour),
	}
	if err := store.Save(valid); err != nil {
		t.Fatalf("Save: %v", err)
	}
	loaded, err := store.Load("kitchen-a1")
	if err != nil || loaded != valid {
		t.Fatalf("Load mismatch: %+v != %+v (%v)", loaded, valid, err)
	}

	// Loading for a different device ID fails closed.
	if _, err := store.Load("study-c1"); !errors.Is(err, ErrCredentialStore) {
		t.Fatalf("expected ErrCredentialStore for foreign device, got %v", err)
	}

	// Advancing clock past expiry rejects the stored credential.
	clock.add(25 * time.Hour)
	if _, err := store.Load("kitchen-a1"); !errors.Is(err, ErrCredentialStore) {
		t.Fatalf("expected ErrCredentialStore for expired credential, got %v", err)
	}
}

func TestExpiredTokenAndSourceUnavailableMapping(t *testing.T) {
	clock := newTestClock()
	f := startServerFixture(t, "kitchen-a1", false, func(c *pairing.Config) {
		c.Now = clock.now
		c.TokenTTL = 2 * time.Minute
	}, true)
	ctx := context.Background()

	client, err := New(Config{
		BaseURL:     f.baseURL,
		DeviceID:    "kitchen-a1",
		Fingerprint: f.identity.Fingerprint(),
		DialContext: f.dial,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer client.CloseIdleConnections()

	if _, err := client.Pair(ctx, f.pin, "Android App"); err != nil {
		t.Fatalf("Pair: %v", err)
	}
	// Source control is disabled on this fixture; SubmitSource returns ErrSourceUnavailable.
	if _, err := client.SubmitSource(ctx, SourceCommandRequest{
		ID:        "reconcile-disabled",
		Operation: control.ReconcileSource,
	}); !errors.Is(err, ErrSourceUnavailable) {
		t.Fatalf("expected ErrSourceUnavailable, got %v", err)
	}
	if _, err := client.Command(ctx, "missing-id"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("expected ErrNotFound for unknown command id, got %v", err)
	}

	// Advance server clock past TokenTTL; all authenticated calls now return ErrUnauthorized.
	clock.add(3 * time.Minute)
	if _, err := client.State(ctx); !errors.Is(err, ErrUnauthorized) {
		t.Fatalf("expected ErrUnauthorized after token expiry, got %v", err)
	}
	if _, _, err := client.SubscribeEvents(ctx); !errors.Is(err, ErrUnauthorized) {
		t.Fatalf("expected ErrUnauthorized from SubscribeEvents after token expiry, got %v", err)
	}
}

func TestConcurrentPinnedClientRequests(t *testing.T) {
	f := startServerFixture(t, "kitchen-a1", true, func(c *pairing.Config) {
		c.MaxSessions = 8
		c.MaxTokens = 16
	}, true)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	client, err := New(Config{
		BaseURL:     f.baseURL,
		DeviceID:    "kitchen-a1",
		Fingerprint: f.identity.Fingerprint(),
		DialContext: f.dial,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer client.CloseIdleConnections()
	if _, err := client.Pair(ctx, f.pin, "Shared Client"); err != nil {
		t.Fatalf("Pair: %v", err)
	}

	var wg sync.WaitGroup
	errs := make(chan error, 12)
	for i := range 6 {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			if _, err := client.State(ctx); err != nil {
				errs <- err
				return
			}
			id := "concurrent-" + string(rune('a'+idx))
			if _, err := client.SubmitCommand(ctx, id, "treble", (idx%5)-2, 1000); err != nil {
				errs <- err
			}
		}(i)
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Errorf("concurrent client error: %v", err)
	}
}

func TestStrictJSONAndSSEBounds(t *testing.T) {
	var out Descriptor
	if err := decodeStrictJSON(strings.NewReader(`{"device":"kitchen-a1","fingerprint":"`+strings.Repeat("a", 64)+`","tls_minimum":"1.3","proof_format":"lithe-pair-v1","pin_set":true,"extra":1}`), &out); !errors.Is(err, ErrProtocol) {
		t.Fatalf("expected ErrProtocol on unknown field, got %v", err)
	}
	if err := decodeStrictJSON(strings.NewReader(strings.Repeat("a", maxResponse+10)), &out); !errors.Is(err, ErrProtocol) {
		t.Fatalf("expected ErrProtocol on oversized response, got %v", err)
	}
	ch := make(chan StreamEvent, 4)
	if err := readSSEStream(context.Background(), strings.NewReader("id: b:1\nevent: command\n\n"), ch); !errors.Is(err, ErrProtocol) {
		t.Fatalf("expected ErrProtocol on data-less SSE frame, got %v", err)
	}
	mismatched := "id: b:1\nevent: command\ndata: {\"type\":\"snapshot\",\"snapshot\":{\"api_version\":1,\"schema_version\":\"1.3\",\"boot_id\":\"boot\",\"revision\":1,\"backend\":\"simulated\",\"hardware_connected\":false,\"settings\":{},\"source\":{\"reported\":\"unknown\",\"fresh\":false,\"provenance\":\"not_observed\",\"arbitration\":\"awaiting_adapter\"},\"health\":{\"overall\":\"degraded\"}}}\n\n"
	if err := readSSEStream(context.Background(), strings.NewReader(mismatched), ch); !errors.Is(err, ErrProtocol) {
		t.Fatalf("expected ErrProtocol on mismatched SSE event type, got %v", err)
	}
}

func FuzzCredentialStoreLoad(f *testing.F) {
	now := time.Date(2026, 11, 4, 18, 0, 0, 0, time.UTC)
	f.Add([]byte(`{"version":1,"device_id":"kitchen-a1","fingerprint":"` + strings.Repeat("a", 64) + `","token_id":"` + strings.Repeat("b", 16) + `","token":"` + strings.Repeat("c", 64) + `","name":"HA","expires_at":"2026-11-11T18:00:00Z"}`))
	f.Add([]byte(`{"version":1,"device_id":"kitchen-a1","extra":true}`))
	f.Add([]byte(`{}`))
	f.Fuzz(func(t *testing.T, data []byte) {
		cred, err := parseCredentialBytes(data, "kitchen-a1", now)
		if err == nil {
			if err := cred.Validate("kitchen-a1", now); err != nil {
				t.Fatalf("parsed credential failed Validate: %v", err)
			}
		}
	})
}

func FuzzSSEDecoder(f *testing.F) {
	f.Add(": keepalive\n\nid: boot:1\nevent: snapshot\ndata: {\"type\":\"snapshot\",\"snapshot\":{\"api_version\":1,\"schema_version\":\"1.3\",\"boot_id\":\"boot\",\"revision\":1,\"backend\":\"simulated\",\"hardware_connected\":false,\"settings\":{},\"source\":{\"reported\":\"unknown\",\"fresh\":false,\"provenance\":\"not_observed\",\"arbitration\":\"awaiting_adapter\"},\"health\":{\"overall\":\"degraded\"}}}\n\n")
	f.Add("event: bad\ndata: {}\n\n")
	f.Add("malformed-line\n\n")
	f.Fuzz(func(t *testing.T, raw string) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		out := make(chan StreamEvent, 8)
		_ = readSSEStream(ctx, strings.NewReader(raw), out)
	})
}
