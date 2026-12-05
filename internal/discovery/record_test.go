package discovery

import (
	"context"
	"errors"
	"net"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"speakerplatform/internal/control"
	"speakerplatform/internal/pairing"
	"speakerplatform/internal/pairingapi"
	"speakerplatform/internal/pairingclient"
)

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

func TestRecordRoundTripAndValidationBounds(t *testing.T) {
	id, err := pairing.NewIdentity("kitchen-a1", nil)
	if err != nil {
		t.Fatal(err)
	}
	rec, err := FromIdentity(id)
	if err != nil {
		t.Fatalf("FromIdentity: %v", err)
	}
	txt, err := rec.FormatTXT()
	if err != nil {
		t.Fatalf("FormatTXT: %v", err)
	}
	parsed, err := ParseTXT(txt)
	if err != nil {
		t.Fatalf("ParseTXT: %v", err)
	}
	if parsed != rec {
		t.Fatalf("round-trip mismatch: %+v != %+v", parsed, rec)
	}

	// Reject duplicate keys, unknown keys, missing keys, bad values and hardware=1.
	badCases := [][]string{
		{},
		append(append([]string{}, txt...), "extra=1"),
		append(append([]string{}, txt[:len(txt)-1]...), "hw=1"),
		{"v=2", "id=kitchen-a1", "fp=" + id.Fingerprint(), "api=1", "schema=1.3", "tls=1.3", "proto=lithe-pair-v1", "backend=simulated", "hw=0"},
		{"v=1", "id=BAD_ID", "fp=" + id.Fingerprint(), "api=1", "schema=1.3", "tls=1.3", "proto=lithe-pair-v1", "backend=simulated", "hw=0"},
		{"v=1", "id=kitchen-a1", "fp=not-hex", "api=1", "schema=1.3", "tls=1.3", "proto=lithe-pair-v1", "backend=simulated", "hw=0"},
		{"v=1", "id=kitchen-a1", "fp=" + id.Fingerprint(), "api=1", "schema=1.3", "tls=1.2", "proto=lithe-pair-v1", "backend=simulated", "hw=0"},
		{"v=1", "id=kitchen-a1", "fp=" + id.Fingerprint(), "api=1", "schema=1.3", "tls=1.3", "proto=lithe-pair-v1", "backend=hardware", "hw=0"},
		{"v=1", "v=1", "id=kitchen-a1", "fp=" + id.Fingerprint(), "api=1", "schema=1.3", "tls=1.3", "proto=lithe-pair-v1", "backend=simulated"},
	}
	for i, tc := range badCases {
		if _, err := ParseTXT(tc); !errors.Is(err, ErrRecord) {
			t.Fatalf("case %d accepted invalid TXT %v: %v", i, tc, err)
		}
	}

	// Validate loopback endpoints only.
	if u, err := ValidateLoopbackEndpoint("127.0.0.1", 9443); err != nil || u != "https://127.0.0.1:9443" {
		t.Fatalf("ValidateLoopbackEndpoint IPv4: %s %v", u, err)
	}
	if u, err := ValidateLoopbackEndpoint("::1", 9443); err != nil || u != "https://[::1]:9443" {
		t.Fatalf("ValidateLoopbackEndpoint IPv6: %s %v", u, err)
	}
	for _, host := range []string{"0.0.0.0", "192.168.50.55", "localhost", "kitchen-a1.local", ""} {
		if _, err := ValidateLoopbackEndpoint(host, 9443); !errors.Is(err, ErrEndpoint) {
			t.Fatalf("non-loopback host %q accepted: %v", host, err)
		}
	}
	if _, err := ValidateLoopbackEndpoint("127.0.0.1", 0); !errors.Is(err, ErrEndpoint) {
		t.Fatalf("port 0 accepted: %v", err)
	}
}

func TestProbeAndVerifyRejectsSpoofedTXTAndPairsWhenMatched(t *testing.T) {
	engine, err := control.NewWithOptions(&control.Simulated{Delay: time.Millisecond}, control.Options{QueueDepth: 4})
	if err != nil {
		t.Fatal(err)
	}
	defer engine.Close()

	identity, err := pairing.NewIdentity("kitchen-a1", nil)
	if err != nil {
		t.Fatal(err)
	}
	manager, err := pairing.New(pairing.Config{DeviceID: "kitchen-a1"})
	if err != nil {
		t.Fatal(err)
	}
	pin, err := manager.RotatePIN()
	if err != nil {
		t.Fatal(err)
	}
	srv, err := pairingapi.New(engine, identity, manager)
	if err != nil {
		t.Fatal(err)
	}
	var ln net.Listener
	var dial pairingclient.DialFunc
	if canDialLoopback() {
		ln, err = srv.Listen("127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
	} else {
		pl := newPipeListener("127.0.0.1:49444")
		ln = pl
		dial = pl.DialContext
	}
	done := make(chan error, 1)
	go func() { done <- srv.Serve(ln) }()
	defer func() {
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		_ = srv.Shutdown(ctx)
		_ = ln.Close()
		if err := <-done; err != nil && !errors.Is(err, http.ErrServerClosed) && !errors.Is(err, net.ErrClosed) {
			t.Errorf("serve: %v", err)
		}
	}()

	host, portStr, err := net.SplitHostPort(ln.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	portNum, err := strconv.ParseUint(portStr, 10, 16)
	if err != nil {
		t.Fatal(err)
	}

	rec, err := FromIdentity(identity)
	if err != nil {
		t.Fatal(err)
	}
	txt, err := rec.FormatTXT()
	if err != nil {
		t.Fatal(err)
	}

	ctx := context.Background()
	client, desc, err := ProbeAndVerify(ctx, host, uint16(portNum), txt, dial)
	if err != nil {
		t.Fatalf("ProbeAndVerify: %v", err)
	}
	defer client.CloseIdleConnections()
	if desc.Fingerprint != identity.Fingerprint() || client.Fingerprint() != identity.Fingerprint() {
		t.Fatalf("fingerprint mismatch: %s vs %s", desc.Fingerprint, identity.Fingerprint())
	}

	cred, err := client.Pair(ctx, pin, "Discovered CLI")
	if err != nil {
		t.Fatalf("Pair via discovered client: %v", err)
	}
	state, err := client.State(ctx)
	if err != nil || state.HardwareConnected || state.Backend != "simulated" {
		t.Fatalf("State after discovery pair: %+v %v", state, err)
	}
	if err := client.RevokeToken(ctx, cred.TokenID); err != nil {
		t.Fatalf("RevokeToken: %v", err)
	}

	// A TXT record carrying a different fingerprint for the same device ID is
	// rejected with ErrMismatch when cross-checked against the live TLS endpoint.
	spoofedRec := rec
	spoofedRec.Fingerprint = strings.Repeat("0", 64)
	spoofedTXT, err := spoofedRec.FormatTXT()
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := ProbeAndVerify(ctx, host, uint16(portNum), spoofedTXT, dial); !errors.Is(err, ErrMismatch) {
		t.Fatalf("expected ErrMismatch for spoofed TXT fingerprint, got %v", err)
	}
}

func FuzzParseTXT(f *testing.F) {
	f.Add("v=1\nid=kitchen-a1\nfp=" + strings.Repeat("a", 64) + "\napi=1\nschema=1.3\ntls=1.3\nproto=lithe-pair-v1\nbackend=simulated\nhw=0")
	f.Add("v=1\nid=bad\n")
	f.Fuzz(func(t *testing.T, raw string) {
		entries := strings.Split(raw, "\n")
		rec, err := ParseTXT(entries)
		if err == nil {
			if err := rec.Validate(); err != nil {
				t.Fatalf("parsed record failed Validate: %v", err)
			}
			formatted, err := rec.FormatTXT()
			if err != nil {
				t.Fatalf("FormatTXT failed on valid record: %v", err)
			}
			reparsed, err := ParseTXT(formatted)
			if err != nil || reparsed != rec {
				t.Fatalf("round-trip mismatch: %+v vs %+v (%v)", reparsed, rec, err)
			}
		}
	})
}
