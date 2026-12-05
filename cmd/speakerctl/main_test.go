package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"speakerplatform/internal/control"
	"speakerplatform/internal/discovery"
	"speakerplatform/internal/pairing"
	"speakerplatform/internal/pairingapi"
	"speakerplatform/internal/pairingclient"
	"speakerplatform/internal/webcontrol"
)

type pipeListener struct {
	ch     chan net.Conn
	closed chan struct{}
	once   sync.Once
}

func newPipeListener() *pipeListener {
	return &pipeListener{
		ch:     make(chan net.Conn, 16),
		closed: make(chan struct{}),
	}
}

func (l *pipeListener) Accept() (net.Conn, error) {
	select {
	case conn := <-l.ch:
		return conn, nil
	case <-l.closed:
		return nil, net.ErrClosed
	}
}

func (l *pipeListener) Close() error {
	l.once.Do(func() { close(l.closed) })
	return nil
}

func (l *pipeListener) Addr() net.Addr {
	return &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 9443}
}

func (l *pipeListener) DialContext(ctx context.Context, _, _ string) (net.Conn, error) {
	serverConn, clientConn := net.Pipe()
	select {
	case l.ch <- serverConn:
		return clientConn, nil
	case <-l.closed:
		_ = serverConn.Close()
		_ = clientConn.Close()
		return nil, net.ErrClosed
	case <-ctx.Done():
		_ = serverConn.Close()
		_ = clientConn.Close()
		return nil, ctx.Err()
	}
}

type cliRig struct {
	deviceID string
	baseURL  string
	port     int
	identity *pairing.Identity
	manager  *pairing.Manager
	store    *pairing.Store
	dial     pairingclient.DialFunc
}

func startCLIRig(t *testing.T, deviceID string) *cliRig {
	t.Helper()
	return startCLIRigWithBackend(t, deviceID, &control.Simulated{Delay: 2 * time.Millisecond})
}

func startCLIRigWithBackend(t *testing.T, deviceID string, backend control.Backend) *cliRig {
	t.Helper()
	engine, err := control.NewWithOptions(
		backend,
		control.Options{QueueDepth: 8, SimulateSources: true},
	)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(engine.Close)

	identity, err := pairing.NewIdentity(deviceID, nil)
	if err != nil {
		t.Fatal(err)
	}
	manager, err := pairing.New(pairing.Config{
		DeviceID:    deviceID,
		MaxAttempts: 3,
		Cooldown:    30 * time.Second,
	})
	if err != nil {
		t.Fatal(err)
	}
	store, err := pairing.NewStore(filepath.Join(t.TempDir(), "server-pairing.json"))
	if err != nil {
		t.Fatal(err)
	}
	if err := store.Save(identity, manager.Export()); err != nil {
		t.Fatal(err)
	}
	server, err := pairingapi.New(engine, identity, manager, pairingapi.WithStore(store))
	if err != nil {
		t.Fatal(err)
	}
	rawListener := newPipeListener()
	go func() {
		_ = server.Serve(rawListener)
	}()
	t.Cleanup(func() {
		_ = rawListener.Close()
		_ = server.Shutdown(context.Background())
	})
	return &cliRig{
		deviceID: deviceID,
		baseURL:  "https://127.0.0.1:9443",
		port:     9443,
		identity: identity,
		manager:  manager,
		store:    store,
		dial:     rawListener.DialContext,
	}
}

func TestSpeakerctlProbePairStatusSetSourceAndRevoke(t *testing.T) {
	rig := startCLIRig(t, "kitchen-a1")
	pin, err := rig.manager.RotatePIN()
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()

	// 1. Probe via URL
	var out, errBuf bytes.Buffer
	if err := run(ctx, []string{"probe", "-url", rig.baseURL, "-device", rig.deviceID}, nil, &out, &errBuf, rig.dial); err != nil {
		t.Fatalf("probe failed: %v (stderr=%s)", err, errBuf.String())
	}
	var desc pairingclient.Descriptor
	if err := json.Unmarshal(out.Bytes(), &desc); err != nil {
		t.Fatal(err)
	}
	if desc.Device != rig.deviceID || desc.Fingerprint != rig.identity.Fingerprint() || !desc.PINSet {
		t.Fatalf("unexpected probe descriptor: %+v", desc)
	}

	// 2. Probe with DNS-SD TXT cross-verification
	rec, err := discovery.FromIdentity(rig.identity)
	if err != nil {
		t.Fatal(err)
	}
	txt, err := rec.FormatTXT()
	if err != nil {
		t.Fatal(err)
	}
	probeTXTArgs := []string{"probe", "-device", rig.deviceID, "-host", "127.0.0.1", "-port", "9443"}
	for _, entry := range txt {
		probeTXTArgs = append(probeTXTArgs, "-txt", entry)
	}
	out.Reset()
	errBuf.Reset()
	if err := run(ctx, probeTXTArgs, nil, &out, &errBuf, rig.dial); err != nil {
		t.Fatalf("probe with TXT failed: %v", err)
	}

	// 3. Pair using SPEAKER_PAIRING_PIN env var and save credentials
	credsPath := filepath.Join(t.TempDir(), "client-creds.json")
	getenv := func(key string) string {
		if key == pairingPINEnv {
			return pin
		}
		return ""
	}
	out.Reset()
	errBuf.Reset()
	if err := run(ctx, []string{
		"pair",
		"-url", rig.baseURL,
		"-device", rig.deviceID,
		"-fingerprint", rig.identity.Fingerprint(),
		"-name", "Operator CLI",
		"-credentials", credsPath,
	}, getenv, &out, &errBuf, rig.dial); err != nil {
		t.Fatalf("pair failed: %v", err)
	}
	credStore, err := pairingclient.NewCredentialStore(credsPath)
	if err != nil {
		t.Fatal(err)
	}
	storedCred, err := credStore.Load(rig.deviceID)
	if err != nil {
		t.Fatal(err)
	}
	// Ensure neither PIN nor bearer token was printed to stdout or stderr
	if strings.Contains(out.String(), pin) || strings.Contains(out.String(), storedCred.Token) {
		t.Fatal("pair output leaked PIN or bearer token")
	}
	var paired pairSummary
	if err := json.Unmarshal(out.Bytes(), &paired); err != nil {
		t.Fatal(err)
	}
	if paired.TokenID != storedCred.TokenID || paired.Fingerprint != rig.identity.Fingerprint() {
		t.Fatalf("unexpected pair summary: %+v", paired)
	}

	// 4. Status
	out.Reset()
	errBuf.Reset()
	if err := run(ctx, []string{"status", "-url", rig.baseURL, "-credentials", credsPath, "-device", rig.deviceID}, nil, &out, &errBuf, rig.dial); err != nil {
		t.Fatalf("status failed: %v", err)
	}
	var status statusSummary
	if err := json.Unmarshal(out.Bytes(), &status); err != nil {
		t.Fatal(err)
	}
	if status.Pairing.Tokens != 1 || status.State.Backend != "simulated" || status.State.HardwareConnected {
		t.Fatalf("unexpected status summary: %+v", status)
	}

	// Watch uses saved pinned credentials and emits complete NDJSON replacements.
	out.Reset()
	watchCtx, watchCancel := context.WithTimeout(ctx, 3*time.Second)
	defer watchCancel()
	if err := run(watchCtx, []string{"watch", "-url", rig.baseURL, "-credentials", credsPath, "-device", rig.deviceID, "-count", "1"}, nil, &out, &errBuf, rig.dial); err != nil {
		t.Fatalf("watch failed: %v", err)
	}
	decoder := json.NewDecoder(bytes.NewReader(out.Bytes()))
	var update pairingclient.StateUpdate
	var watched bool
	for decoder.More() {
		if err := decoder.Decode(&update); err != nil {
			t.Fatal(err)
		}
		if update.Available {
			watched = update.State != nil && update.State.BootID == status.State.BootID && update.Generation > 0
		}
	}
	if !watched || strings.Contains(out.String(), storedCred.Token) || strings.Contains(out.String(), pin) {
		t.Fatal("watch missing baseline or leaked credentials")
	}

	// 5. Set setting command
	out.Reset()
	errBuf.Reset()
	if err := run(ctx, []string{"set", "-url", rig.baseURL, "-credentials", credsPath, "-device", rig.deviceID, "-id", "cmd-bass-1", "-field", "bass", "-value", "3"}, nil, &out, &errBuf, rig.dial); err != nil {
		t.Fatalf("set failed: %v", err)
	}
	if !strings.Contains(out.String(), `"field":"bass"`) {
		t.Fatalf("unexpected set output: %s", out.String())
	}

	// 6. Source command
	out.Reset()
	errBuf.Reset()
	if err := run(ctx, []string{"source", "-url", rig.baseURL, "-credentials", credsPath, "-device", rig.deviceID, "-id", "src-ap-1", "-operation", "select", "-source", "airplay", "-session", "ap-cli-1"}, nil, &out, &errBuf, rig.dial); err != nil {
		t.Fatalf("source failed: %v", err)
	}
	if !strings.Contains(out.String(), `"source":"airplay"`) {
		t.Fatalf("unexpected source output: %s", out.String())
	}

	// 7. Revoke own token and verify subsequent status fails with ErrUnauthorized
	out.Reset()
	errBuf.Reset()
	if err := run(ctx, []string{"revoke", "-url", rig.baseURL, "-credentials", credsPath, "-device", rig.deviceID}, nil, &out, &errBuf, rig.dial); err != nil {
		t.Fatalf("revoke failed: %v", err)
	}
	if !strings.Contains(out.String(), `"revoked":"`+storedCred.TokenID+`"`) {
		t.Fatalf("unexpected revoke output: %s", out.String())
	}
	out.Reset()
	errBuf.Reset()
	if err := run(ctx, []string{"status", "-url", rig.baseURL, "-credentials", credsPath, "-device", rig.deviceID}, nil, &out, &errBuf, rig.dial); !errors.Is(err, pairingclient.ErrUnauthorized) {
		t.Fatalf("expected ErrUnauthorized after self-revocation, got %v", err)
	}
}

func TestSpeakerctlRefusesRelativePathAndTamperedFingerprint(t *testing.T) {
	rig := startCLIRig(t, "kitchen-a1")
	_, _ = rig.manager.RotatePIN()
	ctx := context.Background()
	var out, errBuf bytes.Buffer

	if err := run(ctx, []string{
		"pair",
		"-url", rig.baseURL,
		"-device", rig.deviceID,
		"-fingerprint", rig.identity.Fingerprint(),
		"-pin", "12345678",
		"-credentials", "relative-creds.json",
	}, nil, &out, &errBuf, rig.dial); err == nil {
		t.Fatal("accepted relative credentials path")
	}

	credsPath := filepath.Join(t.TempDir(), "creds.json")
	wrongFP := strings.Repeat("a", 64)
	if wrongFP == rig.identity.Fingerprint() {
		wrongFP = strings.Repeat("b", 64)
	}
	if err := run(ctx, []string{
		"pair",
		"-url", rig.baseURL,
		"-device", rig.deviceID,
		"-fingerprint", wrongFP,
		"-pin", "12345678",
		"-credentials", credsPath,
	}, nil, &out, &errBuf, rig.dial); !errors.Is(err, pairingclient.ErrIdentityMismatch) {
		t.Fatalf("expected ErrIdentityMismatch for wrong fingerprint, got %v", err)
	}
}

func TestSpeakerctlSetAndSourceWaitWithOuterBridgeRehearsal(t *testing.T) {
	bridgeBackend := &control.SimulatedBridge{Outer: true, Delay: 5 * time.Millisecond}
	rig := startCLIRigWithBackend(t, "study-b2", bridgeBackend)
	pin, err := rig.manager.RotatePIN()
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	credsPath := filepath.Join(t.TempDir(), "study-creds.json")
	var out, errBuf bytes.Buffer

	if err := run(ctx, []string{
		"pair",
		"-url", rig.baseURL,
		"-device", rig.deviceID,
		"-fingerprint", rig.identity.Fingerprint(),
		"-pin", pin,
		"-name", "Study CLI",
		"-credentials", credsPath,
	}, nil, &out, &errBuf, rig.dial); err != nil {
		t.Fatalf("pair failed: %v", err)
	}

	out.Reset()
	errBuf.Reset()
	if err := run(ctx, []string{
		"set",
		"-url", rig.baseURL,
		"-credentials", credsPath,
		"-device", rig.deviceID,
		"-id", "cmd-treble-outer",
		"-field", "treble",
		"-value", "4",
		"-wait",
	}, nil, &out, &errBuf, rig.dial); err != nil {
		t.Fatalf("set -wait failed: %v", err)
	}
	var cmdRes pairingclient.CommandResult
	if err := json.Unmarshal(out.Bytes(), &cmdRes); err != nil {
		t.Fatal(err)
	}
	if cmdRes.Command.Status != "outcome_unknown" || cmdRes.Command.Field != "treble" {
		t.Fatalf("expected terminal outcome_unknown from outer bridge rehearsal, got %+v", cmdRes)
	}

	out.Reset()
	errBuf.Reset()
	if err := run(ctx, []string{
		"source",
		"-url", rig.baseURL,
		"-credentials", credsPath,
		"-device", rig.deviceID,
		"-id", "src-reconcile-wait",
		"-operation", "reconcile",
		"-wait",
	}, nil, &out, &errBuf, rig.dial); err != nil {
		t.Fatalf("source reconcile -wait failed: %v", err)
	}
	var recRes pairingclient.SourceCommandResult
	if err := json.Unmarshal(out.Bytes(), &recRes); err != nil {
		t.Fatal(err)
	}
	if recRes.SourceCommand.Status != "confirmed" {
		t.Fatalf("expected confirmed reconcile command, got %+v", recRes)
	}

	out.Reset()
	errBuf.Reset()
	if err := run(ctx, []string{
		"source",
		"-url", rig.baseURL,
		"-credentials", credsPath,
		"-device", rig.deviceID,
		"-id", "src-ap-wait",
		"-operation", "select",
		"-source", "airplay",
		"-session", "ap-wait-1",
		"-wait",
	}, nil, &out, &errBuf, rig.dial); err != nil {
		t.Fatalf("source -wait failed: %v", err)
	}
	var srcRes pairingclient.SourceCommandResult
	if err := json.Unmarshal(out.Bytes(), &srcRes); err != nil {
		t.Fatal(err)
	}
	if srcRes.SourceCommand.Status != "confirmed" {
		t.Fatalf("expected confirmed simulated source command, got %+v", srcRes)
	}

	// Explicit handover to spotify with -takeover
	out.Reset()
	errBuf.Reset()
	if err := run(ctx, []string{
		"source",
		"-url", rig.baseURL,
		"-credentials", credsPath,
		"-device", rig.deviceID,
		"-id", "src-spot-takeover",
		"-operation", "select",
		"-source", "spotify",
		"-session", "spot-wait-1",
		"-takeover",
		"-wait",
	}, nil, &out, &errBuf, rig.dial); err != nil {
		t.Fatalf("source -takeover -wait failed: %v", err)
	}
	var spotRes pairingclient.SourceCommandResult
	if err := json.Unmarshal(out.Bytes(), &spotRes); err != nil {
		t.Fatal(err)
	}
	if spotRes.SourceCommand.Status != "confirmed" {
		t.Fatalf("expected confirmed spotify takeover command, got %+v", spotRes)
	}

	// Release active source with automatic lease resolution
	out.Reset()
	errBuf.Reset()
	if err := run(ctx, []string{
		"source",
		"-url", rig.baseURL,
		"-credentials", credsPath,
		"-device", rig.deviceID,
		"-id", "src-release-wait",
		"-operation", "release",
		"-wait",
	}, nil, &out, &errBuf, rig.dial); err != nil {
		t.Fatalf("source release -wait failed: %v", err)
	}
	var relRes pairingclient.SourceCommandResult
	if err := json.Unmarshal(out.Bytes(), &relRes); err != nil {
		t.Fatal(err)
	}
	if relRes.SourceCommand.Status != "confirmed" {
		t.Fatalf("expected confirmed source release command, got %+v", relRes)
	}

	out.Reset()
	errBuf.Reset()
	if err := run(ctx, []string{
		"status",
		"-url", rig.baseURL,
		"-credentials", credsPath,
		"-device", rig.deviceID,
	}, nil, &out, &errBuf, rig.dial); err != nil {
		t.Fatalf("status failed: %v", err)
	}
	var status statusSummary
	if err := json.Unmarshal(out.Bytes(), &status); err != nil {
		t.Fatal(err)
	}
	treble := status.State.Settings["treble"]
	if status.State.Backend != "simulated" || status.State.HardwareConnected ||
		treble.Fresh || treble.Provenance != "simulated_legacy_field_observation" ||
		treble.Reported != float64(4) || status.State.Source.Reported != "none" {
		t.Fatalf("unexpected treble/source state after outer bridge rehearsal: %+v", status.State)
	}
}

type syncBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *syncBuffer) Bytes() []byte {
	b.mu.Lock()
	defer b.mu.Unlock()
	return append([]byte(nil), b.buf.Bytes()...)
}

func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

func TestSpeakerctlWebSubcommandTwoRooms(t *testing.T) {
	rig1 := startCLIRig(t, "kitchen-a1")
	rig2 := startCLIRigWithBackend(t, "study-b2", &control.SimulatedBridge{Outer: true, Delay: 2 * time.Millisecond})
	pin1, _ := rig1.manager.RotatePIN()
	pin2, _ := rig2.manager.RotatePIN()

	creds1 := filepath.Join(t.TempDir(), "kitchen-creds.json")
	creds2 := filepath.Join(t.TempDir(), "study-creds.json")
	var out, errBuf bytes.Buffer
	ctx := context.Background()

	if err := run(ctx, []string{
		"pair", "-url", rig1.baseURL, "-device", rig1.deviceID, "-fingerprint", rig1.identity.Fingerprint(),
		"-pin", pin1, "-name", "Web CLI 1", "-credentials", creds1,
	}, nil, &out, &errBuf, rig1.dial); err != nil {
		t.Fatalf("pair 1: %v", err)
	}
	if err := run(ctx, []string{
		"pair", "-url", rig2.baseURL, "-device", rig2.deviceID, "-fingerprint", rig2.identity.Fingerprint(),
		"-pin", pin2, "-name", "Web CLI 2", "-credentials", creds2,
	}, nil, &out, &errBuf, rig2.dial); err != nil {
		t.Fatalf("pair 2: %v", err)
	}

	muxDial := func(ctx context.Context, network, addr string) (net.Conn, error) {
		if strings.HasSuffix(addr, ":9443") {
			return rig1.dial(ctx, network, addr)
		}
		return rig2.dial(ctx, network, addr)
	}

	webCtx, cancelWeb := context.WithCancel(context.Background())
	defer cancelWeb()

	var webOut, webErr syncBuffer
	done := make(chan error, 1)
	go func() {
		done <- run(webCtx, []string{
			"web",
			"-listen", "127.0.0.1:0",
			"-room", "kitchen-a1=https://127.0.0.1:9443=" + creds1 + "=Kitchen Speaker",
			"-room", "study-b2=https://127.0.0.1:9444=" + creds2 + "=Study Speaker",
		}, nil, &webOut, &webErr, muxDial)
	}()

	var summary webSummary
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		raw := webOut.Bytes()
		if len(raw) > 0 {
			if err := json.Unmarshal(raw, &summary); err == nil && summary.URL != "" {
				break
			}
		}
		time.Sleep(15 * time.Millisecond)
	}
	if summary.URL == "" || len(summary.Rooms) != 2 {
		t.Fatalf("web subcommand did not start cleanly: out=%q err=%q", webOut.String(), webErr.String())
	}

	req, err := http.NewRequest(
		http.MethodPost,
		summary.URL+"/api/group/set",
		strings.NewReader(`{"id_prefix":"cli-web-grp","devices":["kitchen-a1","study-b2"],"field":"loudness","value":true,"wait":true}`),
	)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-CSRF-Token", summary.CSRFToken)
	req.Header.Set("Origin", summary.URL)
	req.Header.Set("Sec-Fetch-Site", "same-origin")

	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("unexpected group set status: %d", resp.StatusCode)
	}
	var grpOut webcontrol.GroupSetResponse
	if err := json.NewDecoder(resp.Body).Decode(&grpOut); err != nil {
		t.Fatal(err)
	}
	if len(grpOut.Results) != 2 || grpOut.Results[0].Command.Status != "confirmed" || grpOut.Results[1].Command.Status != "outcome_unknown" {
		t.Fatalf("unexpected group results: %+v", grpOut)
	}

	cancelWeb()
	if err := <-done; err != nil {
		t.Fatalf("web server exit error: %v", err)
	}
}

func TestSpeakerctlWebDemoSubcommand(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	var out syncBuffer
	var errBuf syncBuffer
	done := make(chan error, 1)

	go func() {
		done <- run(ctx, []string{"web", "-demo", "-listen", "127.0.0.1:0"}, nil, &out, &errBuf, nil)
	}()

	var summary webSummary
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if out.buf.Len() > 0 {
			if err := json.Unmarshal(out.Bytes(), &summary); err == nil && summary.URL != "" {
				break
			}
		}
		time.Sleep(20 * time.Millisecond)
	}
	if summary.URL == "" {
		t.Fatalf("timed out waiting for demo webSummary: stdout=%s stderr=%s", out.String(), errBuf.String())
	}
	if len(summary.Rooms) != 3 || summary.Rooms[0] != "living-room-1" {
		t.Fatalf("unexpected demo rooms: %+v", summary)
	}

	resp, err := http.Get(summary.URL + "/api/rooms")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("unexpected GET /api/rooms status: %d", resp.StatusCode)
	}
	var roomsOut webcontrol.RoomsResponse
	if err := json.NewDecoder(resp.Body).Decode(&roomsOut); err != nil {
		t.Fatal(err)
	}
	if len(roomsOut.Rooms) != 3 {
		t.Fatalf("expected 3 demo rooms, got %d", len(roomsOut.Rooms))
	}

	cancel()
	if err := <-done; err != nil {
		t.Fatalf("web demo exit error: %v", err)
	}
}

func TestSpeakerctlDiscoverSubcommand(t *testing.T) {
	rig := startCLIRig(t, "kitchen-a1")
	_, _ = rig.manager.RotatePIN()

	rec, err := discovery.FromIdentity(rig.identity)
	if err != nil {
		t.Fatal(err)
	}
	responder, err := discovery.NewResponder(discovery.Advertisement{
		Record: rec,
		Host:   "127.0.0.1",
		Port:   uint16(rig.port),
	})
	if err != nil {
		t.Fatal(err)
	}
	udpSrv, err := responder.ListenLoopback("127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer udpSrv.Close()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() {
		_ = udpSrv.Serve(ctx)
	}()

	var out, errBuf bytes.Buffer
	if err := run(ctx, []string{"discover", "-server", udpSrv.Addr().String(), "-device", rig.deviceID}, nil, &out, &errBuf, rig.dial); err != nil {
		t.Fatalf("discover failed: %v (stderr=%s)", err, errBuf.String())
	}
	var summary discoverSummary
	if err := json.Unmarshal(out.Bytes(), &summary); err != nil {
		t.Fatal(err)
	}
	if summary.Record.DeviceID != rig.deviceID ||
		summary.Record.Fingerprint != rig.identity.Fingerprint() ||
		summary.Record.HardwareConnected ||
		summary.URL != rig.baseURL ||
		summary.Descriptor.Device != rig.deviceID ||
		summary.Descriptor.Fingerprint != rig.identity.Fingerprint() {
		t.Fatalf("unexpected discover summary: %+v", summary)
	}

	out.Reset()
	errBuf.Reset()
	if err := run(ctx, []string{"discover", "-server", udpSrv.Addr().String(), "-device", "wrong-room"}, nil, &out, &errBuf, rig.dial); !errors.Is(err, discovery.ErrMismatch) {
		t.Fatalf("expected ErrMismatch for wrong device filter, got %v", err)
	}
}
