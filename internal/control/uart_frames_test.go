package control

import (
	"bytes"
	"encoding/binary"
	"testing"

	"speakerplatform/internal/legacy"
)

func TestParseUnsolicitedOuterFrame(t *testing.T) {
	t.Run("10s factory reset 0x0096", func(t *testing.T) {
		raw := []byte{0xAA, 0xAA, 0x02, 0x00, 0x96, 0x00, 0x00, 0x00, 0x00, 0x00}
		mailbox, payload, rest, ok, needMore := parseUnsolicitedOuterFrame(raw)
		if !ok || needMore {
			t.Fatalf("expected ok=true needMore=false, got ok=%v needMore=%v", ok, needMore)
		}
		if mailbox != 0x0096 || len(payload) != 0 || len(rest) != 0 {
			t.Fatalf("unexpected parse: mailbox=0x%04x payload=%x rest=%x", mailbox, payload, rest)
		}
	})

	t.Run("3s restart/setup 0x008D", func(t *testing.T) {
		raw := []byte{0xAA, 0xAA, 0x02, 0x00, 0x8D, 0x00, 0x00, 0x00, 0x00, 0x00}
		mailbox, payload, rest, ok, needMore := parseUnsolicitedOuterFrame(raw)
		if !ok || needMore {
			t.Fatalf("expected ok=true needMore=false, got ok=%v needMore=%v", ok, needMore)
		}
		if mailbox != 0x008D || len(payload) != 0 || len(rest) != 0 {
			t.Fatalf("unexpected parse: mailbox=0x%04x payload=%x rest=%x", mailbox, payload, rest)
		}
	})

	t.Run("0x00D4 offline payload", func(t *testing.T) {
		raw := append([]byte{0xAA, 0xAA, 0x02, 0x00, 0xD4, 0x00, 0x00, 0x00, 0x00, 0x08}, []byte("offline\x00")...)
		mailbox, payload, rest, ok, needMore := parseUnsolicitedOuterFrame(raw)
		if !ok || needMore {
			t.Fatalf("expected ok=true needMore=false, got ok=%v needMore=%v", ok, needMore)
		}
		if mailbox != 0x00D4 || !bytes.Equal(payload, []byte("offline\x00")) || len(rest) != 0 {
			t.Fatalf("unexpected parse: mailbox=0x%04x payload=%x rest=%x", mailbox, payload, rest)
		}
	})

	t.Run("invalid non-zero CRC rejected and valid CRC accepted", func(t *testing.T) {
		raw := []byte{0xAA, 0xAA, 0x02, 0x00, 0x96, 0x00, 0x12, 0x34, 0x00, 0x00}
		_, _, rest, ok, needMore := parseUnsolicitedOuterFrame(raw)
		if ok || needMore || len(rest) != 8 {
			t.Fatalf("expected CRC rejection skipping header, got ok=%v needMore=%v len(rest)=%d", ok, needMore, len(rest))
		}

		crcInput := []byte{0xAA, 0xAA, 0x02, 0x00, 0x96, 0x00, 0x00, 0x00}
		binary.BigEndian.PutUint16(raw[6:8], legacy.CRC16XMODEM(crcInput))
		mailbox, payload, rest, ok, needMore := parseUnsolicitedOuterFrame(raw)
		if !ok || needMore || mailbox != 0x0096 || len(payload) != 0 || len(rest) != 0 {
			t.Fatalf("expected valid CRC acceptance, got ok=%v needMore=%v mailbox=0x%04x", ok, needMore, mailbox)
		}
	})

	t.Run("truncated frame requests more bytes", func(t *testing.T) {
		raw := []byte{0xAA, 0xAA, 0x02, 0x00, 0xD4, 0x00, 0x00, 0x00, 0x00, 0x08, 'o', 'f', 'f'}
		_, _, rest, ok, needMore := parseUnsolicitedOuterFrame(raw)
		if ok || !needMore || len(rest) != len(raw) {
			t.Fatalf("expected needMore=true with preserved frame, got ok=%v needMore=%v len(rest)=%d", ok, needMore, len(rest))
		}
	})
}
