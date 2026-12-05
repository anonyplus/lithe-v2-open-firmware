package pairingapi

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"speakerplatform/internal/control"
	"speakerplatform/internal/pairing"
)

type clock struct {
	mu sync.Mutex
	at time.Time
}

func newClock() *clock { return &clock{at: time.Date(2026, 11, 3, 12, 0, 0, 0, time.UTC)} }
func (c *clock) now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.at
}
func (c *clock) add(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.at = c.at.Add(d)
}

type harness struct {
	t        *testing.T
	engine   *control.Engine
	server   *Server
	manager  *pairing.Manager
	identity *pairing.Identity
	pin      string
	base     string
	client   *http.Client
}

// start builds a real TLS listener on loopback and returns a client that pins
// the generated certificate.
func start(t *testing.T, edit func(*pairing.Config)) *harness {
	t.Helper()
	return newHarness(t, edit, true)
}

func newHarness(t *testing.T, edit func(*pairing.Config), withPIN bool) *harness {
	return newHarnessWith(t, edit, withPIN)
}

func newHarnessWith(t *testing.T, edit func(*pairing.Config), withPIN bool, options ...Option) *harness {
	t.Helper()
	engine, err := control.NewWithOptions(&control.Simulated{Delay: time.Millisecond}, control.Options{QueueDepth: 4})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(engine.Close)

	identity, err := pairing.NewIdentity("kitchen-a1", nil)
	if err != nil {
		t.Fatal(err)
	}
	config := pairing.Config{DeviceID: "kitchen-a1"}
	if edit != nil {
		edit(&config)
	}
	manager, err := pairing.New(config)
	if err != nil {
		t.Fatal(err)
	}
	pin := ""
	if withPIN {
		if pin, err = manager.RotatePIN(); err != nil {
			t.Fatal(err)
		}
	}
	server, err := New(engine, identity, manager, options...)
	if err != nil {
		t.Fatal(err)
	}
	listener, err := server.Listen("127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { done <- server.Serve(listener) }()
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = server.Shutdown(ctx)
		_ = listener.Close()
		select {
		case err := <-done:
			if err != nil && !errors.Is(err, http.ErrServerClosed) {
				t.Errorf("serve: %v", err)
			}
		case <-time.After(10 * time.Second):
			t.Error("server did not stop")
		}
	})

	pool := x509.NewCertPool()
	pool.AddCert(identity.Leaf())
	client := &http.Client{
		Timeout: 10 * time.Second,
		Transport: &http.Transport{
			ForceAttemptHTTP2: true,
			TLSClientConfig: &tls.Config{
				RootCAs:    pool,
				ServerName: identity.DeviceID() + ".local",
				MinVersion: tls.VersionTLS13,
			},
		},
	}
	return &harness{
		t:        t,
		engine:   engine,
		server:   server,
		manager:  manager,
		identity: identity,
		pin:      pin,
		base:     "https://" + listener.Addr().String(),
		client:   client,
	}
}

func (h *harness) do(method, path string, body any, token string) (int, []byte, http.Header) {
	h.t.Helper()
	status, data, header, err := h.raw(method, path, body, token)
	if err != nil {
		h.t.Fatalf("%s %s: %v", method, path, err)
	}
	return status, data, header
}

// raw is the goroutine-safe form of do; testing.T.Fatal is only legal from the
// test goroutine itself.
func (h *harness) raw(method, path string, body any, token string) (int, []byte, http.Header, error) {
	var reader io.Reader
	if body != nil {
		encoded, err := json.Marshal(body)
		if err != nil {
			return 0, nil, nil, err
		}
		reader = bytes.NewReader(encoded)
	}
	request, err := http.NewRequest(method, h.base+path, reader)
	if err != nil {
		return 0, nil, nil, err
	}
	if body != nil {
		request.Header.Set("Content-Type", "application/json")
	}
	if token != "" {
		request.Header.Set("Authorization", "Bearer "+token)
	}
	response, err := h.client.Do(request)
	if err != nil {
		return 0, nil, nil, err
	}
	defer response.Body.Close()
	data, err := io.ReadAll(io.LimitReader(response.Body, 1<<16))
	if err != nil {
		return 0, nil, nil, err
	}
	return response.StatusCode, data, response.Header, nil
}

func decodeJSON(t *testing.T, data []byte, value any) {
	t.Helper()
	if err := json.Unmarshal(data, value); err != nil {
		t.Fatalf("invalid response JSON %q: %v", data, err)
	}
}

// pair runs the full flow and returns the issued token.
func (h *harness) pair(name string) pairing.Token {
	h.t.Helper()
	status, data, _ := h.do("POST", "/v1/pairing/begin", nil, "")
	if status != 201 {
		h.t.Fatalf("begin: %d %s", status, data)
	}
	var challenge pairing.Challenge
	decodeJSON(h.t, data, &challenge)
	clientNonce := strings.Repeat("ab", 16)
	proof, err := pairing.Proof(h.pin, h.identity.DeviceID(), challenge.ID, challenge.ServerNonce, clientNonce)
	if err != nil {
		h.t.Fatal(err)
	}
	status, data, _ = h.do("POST", "/v1/pairing/complete", map[string]string{
		"session_id":   challenge.ID,
		"client_nonce": clientNonce,
		"proof":        proof,
		"name":         name,
	}, "")
	if status != 201 {
		h.t.Fatalf("complete: %d %s", status, data)
	}
	var token pairing.Token
	decodeJSON(h.t, data, &token)
	return token
}

func TestTLSListenerBindsItsOwnNameOnly(t *testing.T) {
	h := start(t, nil)
	status, data, _ := h.do("GET", "/v1/pairing", nil, "")
	if status != 200 {
		t.Fatalf("descriptor: %d %s", status, data)
	}
	var descriptor struct {
		Device      string `json:"device"`
		Fingerprint string `json:"fingerprint"`
		TLSMinimum  string `json:"tls_minimum"`
		ProofFormat string `json:"proof_format"`
		PINSet      bool   `json:"pin_set"`
	}
	decodeJSON(t, data, &descriptor)
	if descriptor.Device != "kitchen-a1" || descriptor.Fingerprint != h.identity.Fingerprint() ||
		descriptor.TLSMinimum != "1.3" || descriptor.ProofFormat != pairing.ProofFormat || !descriptor.PINSet {
		t.Fatalf("unexpected descriptor: %+v", descriptor)
	}

	// The negotiated connection is TLS 1.3 with HTTP/2.
	request, err := http.NewRequest("GET", h.base+"/v1/pairing", nil)
	if err != nil {
		t.Fatal(err)
	}
	response, err := h.client.Do(request)
	if err != nil {
		t.Fatal(err)
	}
	_ = response.Body.Close()
	if response.TLS == nil || response.TLS.Version != tls.VersionTLS13 {
		t.Fatalf("unexpected TLS state: %+v", response.TLS)
	}
	if response.ProtoMajor != 2 {
		t.Fatalf("expected HTTP/2, got %s", response.Proto)
	}

	// A client that pins the certificate but uses another name is refused.
	pool := x509.NewCertPool()
	pool.AddCert(h.identity.Leaf())
	wrong := &http.Client{Timeout: 5 * time.Second, Transport: &http.Transport{
		TLSClientConfig: &tls.Config{RootCAs: pool, ServerName: "other.local", MinVersion: tls.VersionTLS13},
	}}
	if _, err := wrong.Get(h.base + "/v1/pairing"); err == nil {
		t.Fatal("certificate accepted for an unrelated name")
	}

	// There is no plaintext service on the same port. Go's TLS stack answers a
	// plain HTTP request with a 400 and no application data, or the connection
	// fails outright; either way nothing from this handler is served.
	plain, err := http.Get(strings.Replace(h.base, "https://", "http://", 1) + "/v1/pairing")
	if err == nil {
		body, _ := io.ReadAll(io.LimitReader(plain.Body, 4096))
		_ = plain.Body.Close()
		if plain.StatusCode == 200 || bytes.Contains(body, []byte("fingerprint")) {
			t.Fatalf("plaintext request served application data: %d %s", plain.StatusCode, body)
		}
	}
}

func TestPairingGrantsAndRevokesAPIAccess(t *testing.T) {
	h := start(t, nil)
	if status, _, header := h.do("GET", "/v1/state", nil, ""); status != 401 || header.Get("WWW-Authenticate") != "Bearer" {
		t.Fatalf("unauthenticated state: %d %v", status, header)
	}
	if status, _, _ := h.do("GET", "/v1/state", nil, strings.Repeat("a", 64)); status != 401 {
		t.Fatalf("invented token accepted: %d", status)
	}

	token := h.pair("Pixel 9")
	if len(token.Value) != 64 || len(token.ID) != 16 {
		t.Fatalf("unexpected token: %+v", token)
	}
	status, data, _ := h.do("GET", "/v1/state", nil, token.Value)
	if status != 200 {
		t.Fatalf("state: %d %s", status, data)
	}
	var snapshot map[string]any
	decodeJSON(t, data, &snapshot)
	if snapshot["backend"] != "simulated" || snapshot["hardware_connected"] != false {
		t.Fatalf("unexpected state: %v", snapshot)
	}

	status, data, _ = h.do("GET", "/v1/pairing/status", nil, token.Value)
	if status != 200 {
		t.Fatalf("status: %d %s", status, data)
	}
	var counters pairing.Snapshot
	decodeJSON(t, data, &counters)
	if counters.Tokens != 1 || counters.Paired != 1 || !counters.PINSet {
		t.Fatalf("unexpected counters: %+v", counters)
	}
	for _, secret := range []string{h.pin, token.Value} {
		if bytes.Contains(data, []byte(secret)) {
			t.Fatal("status response leaked a credential")
		}
	}

	if status, _, _ := h.do("DELETE", "/v1/pairing/tokens/"+token.ID, nil, token.Value); status != 204 {
		t.Fatalf("revoke: %d", status)
	}
	if status, _, _ := h.do("GET", "/v1/state", nil, token.Value); status != 401 {
		t.Fatalf("revoked token still accepted: %d", status)
	}
	if status, _, _ := h.do("DELETE", "/v1/pairing/tokens/"+token.ID, nil, token.Value); status != 401 {
		t.Fatalf("revocation without a token succeeded: %d", status)
	}
	if status, _, _ := h.do("DELETE", "/v1/pairing/tokens/not-hex", nil, ""); status != 401 {
		t.Fatalf("invalid id handled before authentication: %d", status)
	}
}

func TestWrongPINIsCountedAndForcesCooldown(t *testing.T) {
	now := newClock()
	h := start(t, func(c *pairing.Config) {
		c.Now = now.now
		c.MaxAttempts = 2
		c.MaxSessions = 2
		c.Cooldown = 30 * time.Second
	})
	begin := func() pairing.Challenge {
		status, data, _ := h.do("POST", "/v1/pairing/begin", nil, "")
		if status != 201 {
			t.Fatalf("begin: %d %s", status, data)
		}
		var challenge pairing.Challenge
		decodeJSON(t, data, &challenge)
		return challenge
	}
	attempt := func(challenge pairing.Challenge, pin string) (int, []byte) {
		client := strings.Repeat("cd", 16)
		proof, err := pairing.Proof(pin, h.identity.DeviceID(), challenge.ID, challenge.ServerNonce, client)
		if err != nil {
			t.Fatal(err)
		}
		status, data, _ := h.do("POST", "/v1/pairing/complete", map[string]string{
			"session_id": challenge.ID, "client_nonce": client, "proof": proof, "name": "Pixel",
		}, "")
		return status, data
	}

	first := begin()
	if status, data := attempt(first, "00000000"); status != 403 {
		t.Fatalf("wrong PIN: %d %s", status, data)
	}
	// The failed challenge survives one rejected proof, so the correct PIN works.
	if status, data := attempt(first, h.pin); status != 201 {
		t.Fatalf("correct PIN after one failure: %d %s", status, data)
	}

	second := begin()
	if status, _ := attempt(second, "11111111"); status != 403 {
		t.Fatalf("wrong PIN: %d", status)
	}
	if status, _ := attempt(second, "22222222"); status != 403 {
		t.Fatalf("wrong PIN: %d", status)
	}
	status, data, header := h.do("POST", "/v1/pairing/begin", nil, "")
	if status != 429 {
		t.Fatalf("cooldown not enforced: %d %s", status, data)
	}
	if header.Get("Retry-After") == "" {
		t.Fatal("cooldown response has no Retry-After")
	}

	// After the window, pairing works again.
	now.add(31 * time.Second)
	if status, data, _ := h.do("POST", "/v1/pairing/begin", nil, ""); status != 201 {
		t.Fatalf("cooldown did not expire: %d %s", status, data)
	}
}

func TestNoPINRefusesPairing(t *testing.T) {
	h := newHarness(t, nil, false)
	status, data, _ := h.do("GET", "/v1/pairing", nil, "")
	if status != 200 || !bytes.Contains(data, []byte(`"pin_set":false`)) {
		t.Fatalf("descriptor: %d %s", status, data)
	}
	if status, data, _ := h.do("POST", "/v1/pairing/begin", nil, ""); status != 503 {
		t.Fatalf("begin without PIN: %d %s", status, data)
	}
	status, data, _ = h.do("POST", "/v1/pairing/complete", map[string]string{
		"session_id":   strings.Repeat("0", 32),
		"client_nonce": strings.Repeat("0", 32),
		"proof":        strings.Repeat("0", 64),
		"name":         "Pixel",
	}, "")
	if status != 503 {
		t.Fatalf("complete without PIN: %d %s", status, data)
	}
}

func TestExpiredTokenLosesAccess(t *testing.T) {
	now := newClock()
	h := start(t, func(c *pairing.Config) {
		c.Now = now.now
		c.TokenTTL = time.Minute
	})
	token := h.pair("Pixel")
	if status, _, _ := h.do("GET", "/v1/state", nil, token.Value); status != 200 {
		t.Fatalf("fresh token refused: %d", status)
	}
	now.add(2 * time.Minute)
	if status, _, _ := h.do("GET", "/v1/state", nil, token.Value); status != 401 {
		t.Fatalf("expired token accepted: %d", status)
	}
}

func TestRequestBoundsAndContentType(t *testing.T) {
	h := start(t, nil)
	post := func(contentType, body string) (int, []byte) {
		request, err := http.NewRequest("POST", h.base+"/v1/pairing/complete", strings.NewReader(body))
		if err != nil {
			t.Fatal(err)
		}
		request.Header.Set("Content-Type", contentType)
		response, err := h.client.Do(request)
		if err != nil {
			t.Fatal(err)
		}
		defer response.Body.Close()
		data, _ := io.ReadAll(io.LimitReader(response.Body, 1<<16))
		return response.StatusCode, data
	}
	valid := `{"session_id":"` + strings.Repeat("0", 32) + `","client_nonce":"` + strings.Repeat("0", 32) + `","proof":"` + strings.Repeat("0", 64) + `","name":"Pixel"}`
	if status, data := post("text/plain", valid); status != 415 {
		t.Fatalf("wrong content type: %d %s", status, data)
	}
	if status, data := post("application/json; charset=utf-8", valid); status != 415 {
		t.Fatalf("parameterised content type accepted: %d %s", status, data)
	}
	if status, data := post("application/json", valid+valid); status != 400 {
		t.Fatalf("two objects accepted: %d %s", status, data)
	}
	if status, data := post("application/json", strings.Replace(valid, `"Pixel"`, `"Pixel","extra":1`, 1)); status != 400 {
		t.Fatalf("unknown field accepted: %d %s", status, data)
	}
	oversized := `{"session_id":"` + strings.Repeat("a", 3000) + `"}`
	if status, data := post("application/json", oversized); status != 400 && status != 413 {
		t.Fatalf("oversized body: %d %s", status, data)
	}
	if status, data := post("application/json", `{"session_id":`); status != 400 {
		t.Fatalf("truncated JSON: %d %s", status, data)
	}
	// Bounds apply before routing: an oversized unknown route still fails.
	request, err := http.NewRequest("POST", h.base+"/v1/unknown", strings.NewReader(strings.Repeat("x", 5000)))
	if err != nil {
		t.Fatal(err)
	}
	request.Header.Set("Content-Type", "application/json")
	response, err := h.client.Do(request)
	if err != nil {
		t.Fatal(err)
	}
	_ = response.Body.Close()
	if response.StatusCode != 401 {
		t.Fatalf("unauthenticated unknown route: %d", response.StatusCode)
	}
}

func TestOriginRefusedAndSecretsStayHidden(t *testing.T) {
	h := start(t, nil)
	request, err := http.NewRequest("GET", h.base+"/v1/pairing", nil)
	if err != nil {
		t.Fatal(err)
	}
	request.Header.Set("Origin", "https://example.invalid")
	response, err := h.client.Do(request)
	if err != nil {
		t.Fatal(err)
	}
	data, _ := io.ReadAll(io.LimitReader(response.Body, 4096))
	_ = response.Body.Close()
	if response.StatusCode != 403 {
		t.Fatalf("origin accepted: %d %s", response.StatusCode, data)
	}

	token := h.pair("Pixel")
	status, descriptor, _ := h.do("GET", "/v1/pairing", nil, "")
	if status != 200 {
		t.Fatalf("descriptor: %d", status)
	}
	for _, secret := range []string{h.pin, token.Value, token.ID} {
		if bytes.Contains(descriptor, []byte(secret)) {
			t.Fatal("public descriptor leaked a credential")
		}
	}
	for _, path := range []string{"/v1/pairing/status", "/v1/state", "/v1/capabilities"} {
		if status, _, _ := h.do("GET", path, nil, ""); status != 401 {
			t.Fatalf("%s served without a token: %d", path, status)
		}
	}
}

func TestStoreOptionPersistsBeforeTheTokenIsReturned(t *testing.T) {
	store, err := pairing.NewStore(filepath.Join(t.TempDir(), "device.json"))
	if err != nil {
		t.Fatal(err)
	}
	h := newHarnessWith(t, nil, true, WithStore(store))
	token := h.pair("Pixel")
	loaded, state, err := store.Load("kitchen-a1")
	if err != nil {
		t.Fatalf("token was not persisted before the response: %v", err)
	}
	if loaded.Fingerprint() != h.identity.Fingerprint() {
		t.Fatal("stored identity does not match the served certificate")
	}
	restarted, err := pairing.New(pairing.Config{DeviceID: "kitchen-a1"})
	if err != nil {
		t.Fatal(err)
	}
	if err := restarted.Restore(state); err != nil {
		t.Fatal(err)
	}
	grant, err := restarted.Authenticate(token.Value)
	if err != nil || grant.ID != token.ID {
		t.Fatalf("token did not survive the store: %+v %v", grant, err)
	}
}

func TestPersistenceFailureKeepsThePreviousGrant(t *testing.T) {
	directory := filepath.Join(t.TempDir(), "store")
	if err := os.Mkdir(directory, 0o700); err != nil {
		t.Fatal(err)
	}
	store, err := pairing.NewStore(filepath.Join(directory, "device.json"))
	if err != nil {
		t.Fatal(err)
	}
	h := newHarnessWith(t, func(c *pairing.Config) { c.MaxTokens = 1 }, true, WithStore(store))
	token := h.pair("Existing")
	backup := directory + "-backup"
	if err := os.Rename(directory, backup); err != nil {
		t.Fatal(err)
	}
	status, data, _ := h.do("POST", "/v1/pairing/begin", nil, "")
	if status != 201 {
		t.Fatalf("begin: %d %s", status, data)
	}
	var challenge pairing.Challenge
	decodeJSON(t, data, &challenge)
	client := strings.Repeat("12", 16)
	proof, err := pairing.Proof(h.pin, h.identity.DeviceID(), challenge.ID, challenge.ServerNonce, client)
	if err != nil {
		t.Fatal(err)
	}
	status, data, _ = h.do("POST", "/v1/pairing/complete", map[string]string{
		"session_id": challenge.ID, "client_nonce": client, "proof": proof, "name": "Pixel",
	}, "")
	if status != 500 {
		t.Fatalf("unpersisted token was returned: %d %s", status, data)
	}
	if snapshot := h.manager.Snapshot(); snapshot.Tokens != 1 || snapshot.Paired != 1 {
		t.Fatalf("failed issue changed the previous token table: %+v", snapshot)
	}
	path := "/v1/pairing/tokens/" + token.ID
	if status, _, _ := h.do("DELETE", path, nil, token.Value); status != 500 {
		t.Fatalf("revocation claimed success with the store unavailable: %d", status)
	}
	if status, _, _ := h.do("GET", "/v1/state", nil, token.Value); status != 200 {
		t.Fatalf("failed issue or revocation invalidated the existing token: %d", status)
	}
	if err := os.Rename(backup, directory); err != nil {
		t.Fatal(err)
	}
	if status, _, _ := h.do("DELETE", path, nil, token.Value); status != 204 {
		t.Fatalf("retry did not revoke after the store recovered: %d", status)
	}
	if status, _, _ := h.do("GET", "/v1/state", nil, token.Value); status != 401 {
		t.Fatalf("revoked token still admitted: %d", status)
	}
}

func TestRevocationIsPersisted(t *testing.T) {
	store, err := pairing.NewStore(filepath.Join(t.TempDir(), "device.json"))
	if err != nil {
		t.Fatal(err)
	}
	h := newHarnessWith(t, nil, true, WithStore(store))
	token := h.pair("Pixel")
	if status, _, _ := h.do("DELETE", "/v1/pairing/tokens/"+token.ID, nil, token.Value); status != 204 {
		t.Fatalf("revoke: %d", status)
	}
	_, state, err := store.Load("kitchen-a1")
	if err != nil {
		t.Fatal(err)
	}
	restarted, err := pairing.New(pairing.Config{DeviceID: "kitchen-a1"})
	if err != nil {
		t.Fatal(err)
	}
	if err := restarted.Restore(state); err != nil {
		t.Fatal(err)
	}
	if _, err := restarted.Authenticate(token.Value); !errors.Is(err, pairing.ErrToken) {
		t.Fatal("a revoked token came back from the store")
	}
	if _, err := os.Stat(store.Path()); err != nil {
		t.Fatalf("store file missing after revocation: %v", err)
	}
}

func TestConfigurationIsRefused(t *testing.T) {
	engine, err := control.NewWithOptions(&control.Simulated{Delay: time.Millisecond}, control.Options{QueueDepth: 2})
	if err != nil {
		t.Fatal(err)
	}
	defer engine.Close()
	identity, err := pairing.NewIdentity("kitchen-a1", nil)
	if err != nil {
		t.Fatal(err)
	}
	other, err := pairing.New(pairing.Config{DeviceID: "living-room"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := New(engine, identity, other); !errors.Is(err, ErrConfig) {
		t.Fatalf("mismatched device accepted: %v", err)
	}
	if _, err := New(nil, identity, other); !errors.Is(err, ErrConfig) {
		t.Fatalf("nil engine accepted: %v", err)
	}
	if _, err := New(engine, nil, nil); !errors.Is(err, ErrConfig) {
		t.Fatalf("nil identity accepted: %v", err)
	}
	manager, err := pairing.New(pairing.Config{DeviceID: "kitchen-a1"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := New(engine, identity, manager, WithStore(nil)); !errors.Is(err, ErrConfig) {
		t.Fatalf("nil store option accepted: %v", err)
	}
	if _, err := New(engine, identity, manager, nil); !errors.Is(err, ErrConfig) {
		t.Fatalf("nil option accepted: %v", err)
	}
	server, err := New(engine, identity, manager)
	if err != nil {
		t.Fatal(err)
	}
	for _, address := range []string{"0.0.0.0:0", ":0", "192.168.50.1:0", "localhost:0"} {
		if _, err := server.Listen(address); err == nil {
			t.Fatalf("non-loopback address %q accepted", address)
		}
	}
}

func TestConcurrentPairingOverHTTP(t *testing.T) {
	h := start(t, func(c *pairing.Config) { c.MaxSessions = 4 })
	var group sync.WaitGroup
	results := make(chan string, 8)
	for index := range 8 {
		group.Add(1)
		go func() {
			defer group.Done()
			status, data, _, err := h.raw("POST", "/v1/pairing/begin", nil, "")
			if err != nil {
				results <- err.Error()
				return
			}
			if status == 429 {
				return
			}
			if status != 201 {
				results <- fmt.Sprintf("begin %d %s", status, data)
				return
			}
			var challenge pairing.Challenge
			if err := json.Unmarshal(data, &challenge); err != nil {
				results <- err.Error()
				return
			}
			client := strings.Repeat("ef", 16)
			proof, err := pairing.Proof(h.pin, h.identity.DeviceID(), challenge.ID, challenge.ServerNonce, client)
			if err != nil {
				results <- err.Error()
				return
			}
			status, data, _, err = h.raw("POST", "/v1/pairing/complete", map[string]string{
				"session_id": challenge.ID, "client_nonce": client, "proof": proof,
				"name": fmt.Sprintf("client-%d", index),
			}, "")
			if err != nil {
				results <- err.Error()
				return
			}
			if status != 201 {
				results <- fmt.Sprintf("complete %d %s", status, data)
			}
		}()
	}
	group.Wait()
	close(results)
	for failure := range results {
		t.Error(failure)
	}
	if n := h.manager.Snapshot().Tokens; n < 1 || n > 8 {
		t.Fatalf("unexpected token count: %d", n)
	}
	// The listener is still healthy after concurrent pairing.
	if status, _, _ := h.do("GET", "/v1/pairing", nil, ""); status != 200 {
		t.Fatalf("descriptor after load: %d", status)
	}
}

func TestHouseholdAdminPairOverTLS(t *testing.T) {
	h := start(t, nil)
	tok := h.pair("owner-phone")

	// Before admin password is set, descriptor reports admin_password_set=false and admin-pair returns 503.
	stCode, descRaw, _ := h.do("GET", "/v1/pairing", nil, "")
	if stCode != 200 || !strings.Contains(string(descRaw), `"admin_password_set":false`) {
		t.Fatalf("unexpected initial descriptor: %d %s", stCode, descRaw)
	}
	stCode, _, _ = h.do("POST", "/v1/pairing/admin-pair", map[string]string{"password": "HouseholdSecret1", "name": "second-phone"}, "")
	if stCode != 503 {
		t.Fatalf("expected 503 before admin password configured, got %d", stCode)
	}

	// Owner sets Household Admin Password.
	stCode, _, _ = h.do("POST", "/v1/admin/password", map[string]any{"new_password": "HouseholdSecret1", "disable_ssh": true}, tok.Value)
	if stCode != 200 {
		t.Fatalf("expected 200 setting admin password, got %d", stCode)
	}
	stCode, descRaw, _ = h.do("GET", "/v1/pairing", nil, "")
	if stCode != 200 || !strings.Contains(string(descRaw), `"admin_password_set":true`) {
		t.Fatalf("unexpected updated descriptor: %d %s", stCode, descRaw)
	}

	// Wrong password is rejected with 403.
	stCode, _, _ = h.do("POST", "/v1/pairing/admin-pair", map[string]string{"password": "WrongPassword", "name": "second-phone"}, "")
	if stCode != 403 {
		t.Fatalf("expected 403 for wrong password, got %d", stCode)
	}

	// Correct Household Admin Password issues both bearer token and admin token.
	stCode, pairRaw, _ := h.do("POST", "/v1/pairing/admin-pair", map[string]string{"password": "HouseholdSecret1", "name": "second-phone"}, "")
	if stCode != 201 {
		t.Fatalf("expected 201 from admin-pair, got %d: %s", stCode, pairRaw)
	}
	var paired struct {
		Token      string `json:"token"`
		ID         string `json:"id"`
		Name       string `json:"name"`
		AdminToken string `json:"admin_token"`
	}
	decodeJSON(t, pairRaw, &paired)
	if len(paired.Token) != 64 || len(paired.ID) != 16 || len(paired.AdminToken) != 64 {
		t.Fatalf("malformed admin-pair tokens: %+v", paired)
	}

	// Issued bearer token + X-Admin-Token can invoke admin-gated system endpoints.
	req, _ := http.NewRequest("POST", h.base+"/v1/system/reboot", strings.NewReader(`{"confirm":true}`))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+paired.Token)
	req.Header.Set("X-Admin-Token", paired.AdminToken)
	resp, err := h.client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != 202 {
		t.Fatalf("expected 202 with paired bearer + admin token, got %d", resp.StatusCode)
	}
}

func TestManagementPINChangeRequiresAdminMode(t *testing.T) {
	pinFile := filepath.Join(t.TempDir(), "speakerd-pairing.json.pin")
	h := newHarnessWith(t, nil, true, WithPINPath(pinFile))
	tok := h.pair("owner-phone")

	// Unauthenticated request rejected with 401.
	if st, _, _ := h.do("POST", "/v1/pairing/pin", map[string]string{"pin": "87654321"}, ""); st != 401 {
		t.Fatalf("expected 401 without bearer token, got %d", st)
	}

	// Before Admin Password is set, changing the Management PIN is refused with 403.
	if st, data, _ := h.do("POST", "/v1/pairing/pin", map[string]string{"pin": "87654321"}, tok.Value); st != 403 {
		t.Fatalf("expected 403 before admin password configured, got %d: %s", st, data)
	}

	// Set Admin Password, obtain admin token.
	st, pwRaw, _ := h.do("POST", "/v1/admin/password", map[string]any{"new_password": "HouseholdSecret1"}, tok.Value)
	if st != 200 {
		t.Fatalf("expected 200 setting admin password, got %d: %s", st, pwRaw)
	}
	var setOut struct {
		AdminToken string `json:"admin_token"`
	}
	decodeJSON(t, pwRaw, &setOut)

	// Missing X-Admin-Token is refused with 403.
	if st, _, _ := h.do("POST", "/v1/pairing/pin", map[string]string{"pin": "87654321"}, tok.Value); st != 403 {
		t.Fatalf("expected 403 without X-Admin-Token, got %d", st)
	}

	doWithAdmin := func(body string) int {
		req, _ := http.NewRequest("POST", h.base+"/v1/pairing/pin", strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Authorization", "Bearer "+tok.Value)
		req.Header.Set("X-Admin-Token", setOut.AdminToken)
		resp, err := h.client.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		return resp.StatusCode
	}

	// Invalid PIN rejected with 400.
	if st := doWithAdmin(`{"pin":"1234"}`); st != 400 {
		t.Fatalf("expected 400 for 4-digit PIN, got %d", st)
	}
	// Valid 8-digit PIN succeeds and persists to pinFile.
	if st := doWithAdmin(`{"pin":"87654321"}`); st != 200 {
		t.Fatalf("expected 200 setting management PIN, got %d", st)
	}
	saved, err := os.ReadFile(pinFile)
	if err != nil || strings.TrimSpace(string(saved)) != "87654321" {
		t.Fatalf("expected persisted PIN 87654321, got %q err=%v", string(saved), err)
	}
	// New client pairs using the new PIN.
	h.pin = "87654321"
	second := h.pair("second-phone")
	if len(second.Value) != 64 {
		t.Fatalf("expected valid token paired with new PIN, got %+v", second)
	}
}
