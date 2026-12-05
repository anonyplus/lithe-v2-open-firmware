package bluetooth

import (
	"bytes"
	"strings"
	"testing"
)

func TestBuildHCICommands(t *testing.T) {
	reset := BuildHCIReset()
	if !bytes.Equal(reset, []byte{0x01, 0x03, 0x0C, 0x00}) {
		t.Fatalf("unexpected HCI_Reset packet: %x", reset)
	}

	namePkt := BuildWriteLocalName("Living Room 01")
	if len(namePkt) != 252 {
		t.Fatalf("expected 252-byte WriteLocalName packet, got %d", len(namePkt))
	}
	if namePkt[0] != 0x01 || namePkt[1] != 0x13 || namePkt[2] != 0x0C || namePkt[3] != 248 {
		t.Fatalf("unexpected WriteLocalName header: %x", namePkt[:4])
	}
	if got := string(bytes.TrimRight(namePkt[4:], "\x00")); got != "Living Room 01" {
		t.Fatalf("unexpected WriteLocalName payload: %q", got)
	}

	longPkt := BuildWriteLocalName(strings.Repeat("A", 300))
	if len(longPkt) != 252 || longPkt[251] != 0x00 {
		t.Fatalf("expected NUL-terminated 252-byte packet for long name")
	}

	cod := BuildWriteClassOfDevice(ClassOfDeviceLoudspeaker)
	if !bytes.Equal(cod, []byte{0x01, 0x24, 0x0C, 0x03, 0x14, 0x04, 0x24}) {
		t.Fatalf("unexpected WriteClassOfDevice packet: %x", cod)
	}

	scanOn := BuildWriteScanEnable(0x03)
	if !bytes.Equal(scanOn, []byte{0x01, 0x1A, 0x0C, 0x01, 0x03}) {
		t.Fatalf("unexpected WriteScanEnable(0x03) packet: %x", scanOn)
	}

	ssp := BuildWriteSimplePairingMode(true)
	if !bytes.Equal(ssp, []byte{0x01, 0x56, 0x0C, 0x01, 0x01}) {
		t.Fatalf("unexpected WriteSimplePairingMode(true) packet: %x", ssp)
	}
}

func TestHCIConfigurationCommandResult(t *testing.T) {
	for _, test := range []struct {
		name   string
		packet []byte
		done   bool
		status byte
	}{
		{"complete", []byte{4, 0x0e, 4, 1, 0x1a, 0x0c, 0}, true, 0},
		{"accepted still pending", []byte{4, 0x0f, 4, 0, 1, 0x1a, 0x0c}, false, 0},
		{"rejected", []byte{4, 0x0f, 4, 0x0c, 1, 0x1a, 0x0c}, true, 0x0c},
		{"wrong opcode", []byte{4, 0x0e, 4, 1, 0x24, 0x0c, 0}, false, 0},
		{"truncated", []byte{4, 0x0e, 5, 1, 0x1a, 0x0c, 0}, false, 0},
	} {
		t.Run(test.name, func(t *testing.T) {
			status, done := commandResult(test.packet, opcodeWriteScanEnable)
			if done != test.done || status != test.status {
				t.Fatalf("commandResult = (%d, %t), want (%d, %t)", status, done, test.status, test.done)
			}
		})
	}
}
