package pairing

import (
	"bytes"
	"crypto/rand"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net"
	"strings"
	"sync"
	"testing"
	"time"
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

func manager(t *testing.T, edit func(*Config)) (*Manager, *clock) {
	t.Helper()
	now := newClock()
	config := Config{DeviceID: "kitchen-a1", Now: now.now}
	if edit != nil {
		edit(&config)
	}
	m, err := New(config)
	if err != nil {
		t.Fatal(err)
	}
	return m, now
}

func nonce() (string, error) {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", err
	}
	return hex.EncodeToString(b[:]), nil
}

func mustNonce(t *testing.T) string {
	t.Helper()
	value, err := nonce()
	if err != nil {
		t.Fatal(err)
	}
	return value
}

// complete pairs an existing challenge and returns the issued token.
func complete(t *testing.T, m *Manager, c Challenge, pin, name string) Token {
	t.Helper()
	client := mustNonce(t)
	proof, err := Proof(pin, m.DeviceID(), c.ID, c.ServerNonce, client)
	if err != nil {
		t.Fatal(err)
	}
	token, err := m.Complete(c.ID, client, proof, name)
	if err != nil {
		t.Fatal(err)
	}
	return token
}

func pair(t *testing.T, m *Manager, pin, name string) Token {
	t.Helper()
	c, err := m.Begin()
	if err != nil {
		t.Fatal(err)
	}
	return complete(t, m, c, pin, name)
}

func TestIdentityBindsCertificateToDevice(t *testing.T) {
	before := time.Now().UTC()
	identity, err := NewIdentity("kitchen-a1", nil)
	if err != nil {
		t.Fatal(err)
	}
	leaf := identity.Leaf()
	if leaf.IsCA || leaf.KeyUsage != x509.KeyUsageDigitalSignature {
		t.Fatalf("unexpected key usage: ca=%v usage=%v", leaf.IsCA, leaf.KeyUsage)
	}
	if len(leaf.ExtKeyUsage) != 1 || leaf.ExtKeyUsage[0] != x509.ExtKeyUsageServerAuth {
		t.Fatalf("unexpected extended usage: %v", leaf.ExtKeyUsage)
	}
	if leaf.Subject.CommonName != "lithe-kitchen-a1" || len(leaf.DNSNames) != 2 || leaf.DNSNames[0] != "kitchen-a1.local" {
		t.Fatalf("unexpected subject/names: %v %v", leaf.Subject.CommonName, leaf.DNSNames)
	}
	if len(leaf.IPAddresses) != 2 || !leaf.IPAddresses[0].IsLoopback() || !leaf.IPAddresses[1].IsLoopback() {
		t.Fatalf("unexpected address names: %v", leaf.IPAddresses)
	}
	if !leaf.NotAfter.After(before.Add(360*24*time.Hour)) || leaf.NotAfter.After(before.Add(366*24*time.Hour)) {
		t.Fatalf("certificate lifetime is not about one year: %s", leaf.NotAfter)
	}
	sum := sha256.Sum256(leaf.Raw)
	if identity.Fingerprint() != hex.EncodeToString(sum[:]) || len(identity.Fingerprint()) != 64 {
		t.Fatal("fingerprint is not the certificate digest")
	}
	if err := identity.Verify([][]byte{leaf.Raw}, nil); err != nil {
		t.Fatalf("self-verification failed: %v", err)
	}
	if err := identity.Verify([][]byte{}, nil); err == nil {
		t.Fatal("empty certificate accepted")
	}
	config := identity.ServerConfig()
	if config.MinVersion != tls.VersionTLS13 || len(config.Certificates) != 1 {
		t.Fatalf("unexpected TLS config: min=%x certs=%d", config.MinVersion, len(config.Certificates))
	}
	config.MinVersion = tls.VersionTLS12
	config.Certificates = nil
	if fresh := identity.ServerConfig(); fresh.MinVersion != tls.VersionTLS13 || len(fresh.Certificates) != 1 {
		t.Fatal("returned TLS config aliases the stored identity")
	}
	for _, bad := range []string{"", "ab", "Kitchen", "-room", "room_1", strings.Repeat("a", 33)} {
		if _, err := NewIdentity(bad, nil); !errors.Is(err, ErrDevice) {
			t.Fatalf("accepted device id %q", bad)
		}
	}
}

func TestIdentityCompletesTLS13Handshake(t *testing.T) {
	identity, err := NewIdentity("living-room", nil)
	if err != nil {
		t.Fatal(err)
	}
	roots := x509.NewCertPool()
	roots.AddCert(identity.Leaf())
	handshake := func(serverName string) (tls.ConnectionState, error) {
		serverConn, clientConn := net.Pipe()
		deadline := time.Now().Add(10 * time.Second)
		_ = serverConn.SetDeadline(deadline)
		_ = clientConn.SetDeadline(deadline)
		server := tls.Server(serverConn, identity.ServerConfig())
		client := tls.Client(clientConn, &tls.Config{RootCAs: roots, ServerName: serverName, MinVersion: tls.VersionTLS13})
		results := make(chan error, 1)
		go func() { results <- server.Handshake() }()
		clientErr := client.Handshake()
		serverErr := <-results
		if clientErr == nil {
			clientErr = serverErr
		}
		state := client.ConnectionState()
		// Closing a tls.Conn writes a close_notify that the peer is not reading;
		// close the raw pipes instead of waiting for that write.
		_ = clientConn.Close()
		_ = serverConn.Close()
		return state, clientErr
	}
	state, err := handshake("living-room.local")
	if err != nil {
		t.Fatalf("handshake failed: %v", err)
	}
	if state.Version != tls.VersionTLS13 || len(state.PeerCertificates) != 1 {
		t.Fatalf("unexpected negotiated state: %x %d", state.Version, len(state.PeerCertificates))
	}
	if _, err := handshake("other.local"); err == nil {
		t.Fatal("certificate accepted for an unrelated name")
	}
}

func TestPairingIssuesHashedRevocableToken(t *testing.T) {
	m, _ := manager(t, nil)
	pin, err := m.RotatePIN()
	if err != nil || len(pin) != 8 {
		t.Fatalf("%q %v", pin, err)
	}
	token := pair(t, m, pin, "Pixel 9")
	if len(token.Value) != 64 || len(token.ID) != 16 || token.Name != "Pixel 9" {
		t.Fatalf("unexpected token: %+v", token)
	}
	grant, err := m.Authenticate(token.Value)
	if err != nil || grant.ID != token.ID || grant.Name != "Pixel 9" {
		t.Fatalf("%+v %v", grant, err)
	}
	snapshot := m.Snapshot()
	if snapshot.Tokens != 1 || snapshot.Paired != 1 || !snapshot.PINSet {
		t.Fatalf("unexpected snapshot: %+v", snapshot)
	}
	if !m.Revoke(token.ID) {
		t.Fatal("revocation failed")
	}
	if _, err := m.Authenticate(token.Value); !errors.Is(err, ErrToken) {
		t.Fatal("revoked token still accepted")
	}
	if m.Revoke(token.ID) {
		t.Fatal("second revocation reported success")
	}
	if n := m.Snapshot().Tokens; n != 0 {
		t.Fatalf("revoked token still counted: %d", n)
	}
}

func TestProofIsBoundToEveryTranscriptField(t *testing.T) {
	m, _ := manager(t, nil)
	pin, _ := m.RotatePIN()
	first, err := m.Begin()
	if err != nil {
		t.Fatal(err)
	}
	second, err := m.Begin()
	if err != nil {
		t.Fatal(err)
	}
	client := mustNonce(t)
	proof, err := Proof(pin, m.DeviceID(), first.ID, first.ServerNonce, client)
	if err != nil {
		t.Fatal(err)
	}
	if len(proof) != 64 {
		t.Fatalf("proof is not 64 hex characters: %q", proof)
	}
	if again, _ := Proof(pin, m.DeviceID(), first.ID, first.ServerNonce, client); proof != again {
		t.Fatal("proof is not deterministic")
	}
	if _, err := m.Complete(second.ID, client, proof, "bad"); !errors.Is(err, ErrProof) {
		t.Fatalf("proof accepted for another session: %v", err)
	}
	if _, err := m.Complete(first.ID, mustNonce(t), proof, "bad"); !errors.Is(err, ErrProof) {
		t.Fatalf("proof accepted for another client nonce: %v", err)
	}
	calls := []func() (string, error){
		func() (string, error) { return Proof("1234567", "kitchen-a1", first.ID, first.ServerNonce, client) },
		func() (string, error) { return Proof(pin, "Kitchen", first.ID, first.ServerNonce, client) },
		func() (string, error) { return Proof(pin, "kitchen-a1", "short", first.ServerNonce, client) },
		func() (string, error) { return Proof(pin, "kitchen-a1", first.ID, "SHORT", client) },
		func() (string, error) { return Proof(pin, "kitchen-a1", first.ID, first.ServerNonce, "") },
	}
	for index, call := range calls {
		if _, err := call(); !errors.Is(err, ErrRequest) {
			t.Fatalf("malformed proof input %d accepted", index)
		}
	}
	if _, err := m.Complete(first.ID, client, strings.Repeat("z", 64), "bad"); !errors.Is(err, ErrRequest) {
		t.Fatal("non-hex proof accepted")
	}
	if _, err := m.Complete(first.ID, client, strings.Repeat("0", 64), "nope/name"); !errors.Is(err, ErrRequest) {
		t.Fatal("invalid client name accepted")
	}
	if _, err := m.Complete(first.ID, client, proof, "Pixel"); err != nil {
		t.Fatalf("challenge was consumed by rejected attempts: %v", err)
	}
}

func TestRepeatedFailuresForceCooldownAndDropChallenge(t *testing.T) {
	m, now := manager(t, func(c *Config) {
		c.MaxAttempts = 3
		c.MaxSessions = 1
		c.Cooldown = 30 * time.Second
	})
	pin, _ := m.RotatePIN()
	c, err := m.Begin()
	if err != nil {
		t.Fatal(err)
	}
	client := mustNonce(t)
	wrong, err := Proof("00000000", m.DeviceID(), c.ID, c.ServerNonce, client)
	if err != nil {
		t.Fatal(err)
	}
	for attempt := 1; attempt <= 3; attempt++ {
		if _, err := m.Complete(c.ID, client, wrong, "Pixel"); !errors.Is(err, ErrProof) {
			t.Fatalf("attempt %d: %v", attempt, err)
		}
	}
	if got := m.Snapshot().Attempts; got != 3 {
		t.Fatalf("unexpected rejection count: %d", got)
	}
	if _, err := m.Begin(); !errors.Is(err, ErrCooldown) {
		t.Fatal("cooldown not applied after the attempt budget")
	}
	now.add(31 * time.Second)
	retry, err := m.Begin()
	if err != nil {
		t.Fatalf("cooldown did not expire: %v", err)
	}
	// The correct PIN still pairs after the cooldown.
	complete(t, m, retry, pin, "Pixel")
}

func TestChallengeIsSingleUseAndExpires(t *testing.T) {
	m, now := manager(t, func(c *Config) {
		c.ChallengeTTL = 5 * time.Second
		c.MaxSessions = 1
	})
	if _, err := m.Begin(); !errors.Is(err, ErrNoPIN) {
		t.Fatal("challenge issued without a PIN")
	}
	pin, _ := m.RotatePIN()
	c, err := m.Begin()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := m.Begin(); !errors.Is(err, ErrBusy) {
		t.Fatal("pending session bound was not enforced")
	}
	client := mustNonce(t)
	proof, err := Proof(pin, m.DeviceID(), c.ID, c.ServerNonce, client)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := m.Complete(c.ID, client, proof, "Pixel"); err != nil {
		t.Fatal(err)
	}
	if _, err := m.Complete(c.ID, client, proof, "Pixel"); !errors.Is(err, ErrChallenge) {
		t.Fatal("consumed challenge was reusable")
	}
	next, err := m.Begin()
	if err != nil {
		t.Fatal(err)
	}
	now.add(6 * time.Second)
	if _, err := m.Complete(next.ID, client, proof, "Pixel"); !errors.Is(err, ErrChallenge) {
		t.Fatal("expired challenge was accepted")
	}
	if m.Snapshot().Pending != 0 {
		t.Fatalf("expired challenge was retained: %+v", m.Snapshot())
	}
}

func TestTokenExpiryEvictionAndAuthenticationBounds(t *testing.T) {
	m, now := manager(t, func(c *Config) {
		c.TokenTTL = time.Hour
		c.MaxTokens = 2
	})
	pin, _ := m.RotatePIN()
	first := pair(t, m, pin, "one")
	second := pair(t, m, pin, "two")
	third := pair(t, m, pin, "three")
	if _, err := m.Authenticate(first.Value); !errors.Is(err, ErrToken) {
		t.Fatal("oldest token was not evicted at the bound")
	}
	if _, err := m.Authenticate(second.Value); err != nil {
		t.Fatal(err)
	}
	if _, err := m.Authenticate(third.Value); err != nil {
		t.Fatal(err)
	}
	now.add(2 * time.Hour)
	if _, err := m.Authenticate(third.Value); !errors.Is(err, ErrToken) {
		t.Fatal("expired token was accepted")
	}
	if n := m.Snapshot().Tokens; n != 0 {
		t.Fatalf("expired tokens were retained: %d", n)
	}
	for _, bad := range []string{"", "short", strings.Repeat("A", 64), strings.Repeat("g", 64)} {
		if _, err := m.Authenticate(bad); !errors.Is(err, ErrToken) {
			t.Fatalf("malformed token %q accepted", bad)
		}
	}
}

func TestSnapshotAndGrantNeverCarrySecrets(t *testing.T) {
	m, _ := manager(t, nil)
	pin, _ := m.RotatePIN()
	pending, err := m.Begin()
	if err != nil {
		t.Fatal(err)
	}
	token := pair(t, m, pin, "Pixel")
	grant, err := m.Authenticate(token.Value)
	if err != nil {
		t.Fatal(err)
	}
	for name, value := range map[string]any{"snapshot": m.Snapshot(), "grant": grant} {
		encoded, err := json.Marshal(value)
		if err != nil {
			t.Fatal(err)
		}
		for _, secret := range []string{pin, token.Value, pending.ServerNonce} {
			if bytes.Contains(encoded, []byte(secret)) {
				t.Fatalf("%s leaked a credential", name)
			}
		}
	}
	encoded, err := json.Marshal(token)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Contains(encoded, []byte(token.Value)) {
		t.Fatal("issued token was not returned to the caller")
	}
}

func TestPINValidationAndRotation(t *testing.T) {
	m, _ := manager(t, nil)
	for _, bad := range []string{"", "1234567", "123456789", "1234567a", "1234 678"} {
		if err := m.SetPIN(bad); !errors.Is(err, ErrRequest) {
			t.Fatalf("accepted PIN %q", bad)
		}
	}
	if err := m.SetPIN("00123456"); err != nil {
		t.Fatal("a PIN with leading zeros was rejected")
	}
	seen := map[string]bool{}
	for range 16 {
		pin, err := m.RotatePIN()
		if err != nil || len(pin) != 8 || strings.Trim(pin, "0123456789") != "" {
			t.Fatalf("unexpected PIN %q %v", pin, err)
		}
		seen[pin] = true
	}
	if len(seen) < 2 {
		t.Fatal("PIN rotation produced a constant value")
	}
}

func TestConfigBounds(t *testing.T) {
	base := Config{DeviceID: "kitchen-a1"}
	if _, err := New(base); err != nil {
		t.Fatal("defaults were rejected")
	}
	invalid := map[string]func(*Config){
		"device":         func(c *Config) { c.DeviceID = "Kitchen" },
		"challenge":      func(c *Config) { c.ChallengeTTL = 500 * time.Millisecond },
		"challenge-long": func(c *Config) { c.ChallengeTTL = 6 * time.Minute },
		"token":          func(c *Config) { c.TokenTTL = 10*365*24*time.Hour + time.Hour },
		"sessions":       func(c *Config) { c.MaxSessions = 9 },
		"attempts":       func(c *Config) { c.MaxAttempts = 21 },
		"cooldown":       func(c *Config) { c.Cooldown = 11 * time.Minute },
		"maxTokens":      func(c *Config) { c.MaxTokens = 65 },
	}
	for name, edit := range invalid {
		config := base
		edit(&config)
		if _, err := New(config); err == nil {
			t.Fatalf("invalid configuration %s was accepted", name)
		}
	}
	m, err := New(Config{DeviceID: "kitchen-a1", Random: bytes.NewReader(nil)})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := m.RotatePIN(); err == nil {
		t.Fatal("exhausted randomness was not reported")
	}
}

func TestConcurrentPairingRespectsBounds(t *testing.T) {
	m, _ := manager(t, func(c *Config) { c.MaxSessions = 4 })
	pin, _ := m.RotatePIN()
	var group sync.WaitGroup
	for range 24 {
		group.Add(1)
		go func() {
			defer group.Done()
			c, err := m.Begin()
			if err != nil {
				if !errors.Is(err, ErrBusy) {
					t.Error(err)
				}
				return
			}
			client, err := nonce()
			if err != nil {
				t.Error(err)
				return
			}
			proof, err := Proof(pin, m.DeviceID(), c.ID, c.ServerNonce, client)
			if err != nil {
				t.Error(err)
				return
			}
			if _, err := m.Complete(c.ID, client, proof, "worker"); err != nil {
				t.Error(err)
			}
		}()
	}
	group.Wait()
	if n := m.Snapshot().Tokens; n < 1 || n > 24 {
		t.Fatalf("unexpected token count: %d", n)
	}
}

func FuzzPairingInputs(f *testing.F) {
	f.Add("12345678", "kitchen-a1", "0123456789abcdef0123456789abcdef", "fedcba9876543210fedcba9876543210", strings.Repeat("0", 64))
	f.Add("", "", "", "", "")
	f.Add("12345678", "kitchen-a1", "0123456789abcdef0123456789abcdef", "", strings.Repeat("f", 64))
	f.Fuzz(func(t *testing.T, pin, device, session, client, proof string) {
		at := time.Date(2026, 11, 3, 12, 0, 0, 0, time.UTC)
		m, err := New(Config{DeviceID: "kitchen-a1", Now: func() time.Time { return at }})
		if err != nil {
			t.Fatal(err)
		}
		if err := m.SetPIN("12345678"); err != nil {
			t.Fatal(err)
		}
		if _, err := Proof(pin, device, session, client, client); err == nil && pin == "12345678" && device == "kitchen-a1" {
			if len(session) != 32 || len(client) != 32 {
				t.Fatal("valid proof emitted for a malformed transcript")
			}
		}
		// No challenge exists, so no attacker-supplied value may issue a token.
		if token, err := m.Complete(session, client, proof, "attacker"); err == nil {
			t.Fatalf("unauthenticated pairing issued a token: %+v", token)
		}
		if grant, err := m.Authenticate(proof); err == nil {
			t.Fatalf("unauthenticated token accepted: %+v", grant)
		}
		if m.Revoke(proof) {
			t.Fatal("unknown token reported as revoked")
		}
		if s := m.Snapshot(); s.Tokens != 0 || s.Paired != 0 {
			t.Fatalf("unauthenticated input changed state: %+v", s)
		}
	})
}
