package legacyserver

import (
	"context"
	"io"
	"net"
	"strings"
	"testing"
	"time"

	"speakerplatform/internal/control"
	"speakerplatform/internal/legacy"
)

type testBackend struct {
	values map[string]int
}

func TestUnauthenticatedLegacyListenerRejectsLAN(t *testing.T) {
	for _, address := range []string{"0.0.0.0:0", "192.168.50.55:50007", "[::]:0"} {
		server, err := NewServer(new(control.Engine), address)
		if server != nil {
			_ = server.Close()
		}
		if err == nil || !strings.Contains(err.Error(), "explicit loopback IP") {
			t.Errorf("expected loopback-only rejection for %q, got %v", address, err)
		}
	}
}

func newTestBackend() *testBackend {
	return &testBackend{
		values: map[string]int{
			"treble": 0, "mid": 0, "bass": 0,
			"preset_index": 0, "loudness": 0,
			"night_mode": 0, "balance": 0,
			"output": 0, "bluetooth_available": 1,
			"aux_available": 1,
		},
	}
}

func (b *testBackend) Name() string { return "simulated" }
func (b *testBackend) Initial() map[string]int {
	out := make(map[string]int, len(b.values))
	for k, v := range b.values {
		out[k] = v
	}
	return out
}
func (b *testBackend) Apply(ctx context.Context, field string, value int) control.ApplyResult {
	b.values[field] = value
	return control.ApplyResult{
		Simulation: &control.SimulationResult{
			Attempted: true,
			Observation: &control.LogicalObservation{
				Value:      value,
				ObservedAt: time.Now().UTC(),
			},
		},
	}
}

func TestLegacyServerGettersAndSetters(t *testing.T) {
	backend := newTestBackend()
	engine, err := control.New(backend, 8)
	if err != nil {
		t.Fatalf("control.New failed: %v", err)
	}
	defer engine.Close()

	srv, err := NewServer(engine, "127.0.0.1:0")
	if err != nil {
		t.Fatalf("NewServer failed: %v", err)
	}
	defer srv.Close()

	conn, err := net.Dial("tcp", srv.Addr())
	if err != nil {
		t.Fatalf("Dial failed: %v", err)
	}
	defer conn.Close()

	// 1. Send getter for treble (command 0x09, getter 1)
	getterTreble, err := legacy.Getter("treble")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := conn.Write(getterTreble); err != nil {
		t.Fatal(err)
	}

	reply := make([]byte, 6)
	if _, err := io.ReadFull(conn, reply); err != nil {
		t.Fatalf("read getter reply failed: %v", err)
	}
	val, err := legacy.ParseReadback("treble", reply)
	if err != nil {
		t.Fatalf("ParseReadback failed: %v", err)
	}
	if val != 0 {
		t.Fatalf("expected treble 0, got %d", val)
	}

	// 2. Send setter for bass = 3 (command 0x09, setter 6, value 3)
	setterBass, err := legacy.Setter("bass", 3)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := conn.Write(setterBass); err != nil {
		t.Fatal(err)
	}

	if _, err := io.ReadFull(conn, reply); err != nil {
		t.Fatalf("read setter reply failed: %v", err)
	}
	bassVal, err := legacy.ParseReadback("bass", reply)
	if err != nil {
		t.Fatalf("ParseReadback for bass failed: %v", err)
	}
	if bassVal != 3 {
		t.Fatalf("expected bass 3, got %d", bassVal)
	}

	// Verify engine snapshot updated
	snap := engine.Snapshot()
	if snap.Settings["bass"].Reported != 3 {
		t.Fatalf("expected engine snapshot bass 3, got %v", snap.Settings["bass"].Reported)
	}

	// 3. Test boolean setter: night_mode = true (1)
	setterNight, err := legacy.Setter("night_mode", 1)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := conn.Write(setterNight); err != nil {
		t.Fatal(err)
	}
	if _, err := io.ReadFull(conn, reply); err != nil {
		t.Fatalf("read night_mode reply failed: %v", err)
	}
	nightVal, err := legacy.ParseReadback("night_mode", reply)
	if err != nil {
		t.Fatalf("ParseReadback for night_mode failed: %v", err)
	}
	if nightVal != 1 {
		t.Fatalf("expected night_mode 1, got %d", nightVal)
	}

	snap = engine.Snapshot()
	if snap.Settings["night_mode"].Reported != true {
		t.Fatalf("expected engine snapshot night_mode true, got %v", snap.Settings["night_mode"].Reported)
	}
}

func TestLegacyServerMalformedFrameHandling(t *testing.T) {
	backend := newTestBackend()
	engine, err := control.New(backend, 8)
	if err != nil {
		t.Fatal(err)
	}
	defer engine.Close()

	srv, err := NewServer(engine, "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer srv.Close()

	conn, err := net.Dial("tcp", srv.Addr())
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()

	// Send an invalid length header (length > 512)
	badHeader := []byte{0x04, 0x00, 0x01, 0x02}
	_, _ = conn.Write(badHeader)

	// Connection should close safely on decoder error
	buf := make([]byte, 16)
	_ = conn.SetReadDeadline(time.Now().Add(200 * time.Millisecond))
	_, err = conn.Read(buf)
	if err == nil {
		t.Fatal("expected connection to close or error on malformed frame")
	}
}
