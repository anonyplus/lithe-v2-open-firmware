//go:build linux

package bluetooth

import (
	"context"
	"encoding/binary"
	"errors"
	"net"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

const fixtureHCIDevice = 0xfffe

func TestMissingProxyNeverOpensDirectHCI(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	path := filepath.Join(t.TempDir(), "missing.sock")
	tx, _, closeTransport, _, err := openHCITransport(ctx, fixtureHCIDevice, path)
	if closeTransport != nil {
		defer closeTransport()
	}
	if tx != nil || !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("got transport %T, error %v; want only the proxy timeout", tx, err)
	}
}

func TestProxyInitFailureDoesNotResetController(t *testing.T) {
	path := filepath.Join(t.TempDir(), "hci.sock")
	proxy, err := net.ListenUnix("unix", &net.UnixAddr{Name: path, Net: "unix"})
	if err != nil {
		t.Fatal(err)
	}
	defer proxy.Close()
	_ = proxy.SetDeadline(time.Now().Add(3 * time.Second))
	ctx, cancel := context.WithTimeout(context.Background(), 4*time.Second)
	defer cancel()
	result := make(chan error, 1)
	ready := make(chan struct{}, 1)
	sink := NewUserChannelSink(UserChannelConfig{DevID: fixtureHCIDevice, ProxySocketPath: path, Name: "Test"})
	go func() {
		result <- sink.Serve(ctx, func() { ready <- struct{}{} })
	}()
	conn, err := proxy.AcceptUnix()
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	_ = conn.SetDeadline(time.Now().Add(3 * time.Second))
	packet, err := ReadFramedPacket(conn, make([]byte, maxFramedHCIPkt))
	if err != nil || len(packet) < 5 {
		t.Fatalf("read first HCI command: %x, %v", packet, err)
	}
	if op := binary.LittleEndian.Uint16(packet[1:3]); op != opcodeWriteScanEnable || packet[4] != 0 {
		t.Fatalf("first proxied command must suspend scanning: %x", packet)
	}
	reply := []byte{0x04, 0x0E, 4, 1, packet[1], packet[2], 0x0C}
	if err := WriteFramedPacket(conn, reply); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-result:
		if err == nil || !strings.Contains(err.Error(), "warm HCI initialization") {
			t.Fatalf("unexpected error: %v", err)
		}
	case <-ctx.Done():
		t.Fatal("Bluetooth initialization did not stop after command rejection")
	}
	select {
	case <-ready:
		t.Fatal("Bluetooth reported ready after initialization failed")
	default:
	}
	reader := newFramedReader(conn)
	for {
		packet, err := reader.next()
		if err != nil {
			break
		}
		if len(packet) >= 3 && binary.LittleEndian.Uint16(packet[1:3]) == opcodeReset {
			t.Fatal("proxied initialization failure issued a cold reset")
		}
	}
}
