package legacy

import (
	"encoding/binary"
	"encoding/hex"
	"errors"
	"testing"
	"time"
)

func TestCRC16XMODEMStandardVectorAndOuterFrames(t *testing.T) {
	// Standard CRC-16/XMODEM check value for ASCII "123456789" is 0x31C3.
	if got := CRC16XMODEM([]byte("123456789")); got != 0x31C3 {
		t.Fatalf("CRC16XMODEM(\"123456789\") = 0x%04x, want 0x31c3", got)
	}

	getter, err := OuterGetter("treble")
	if err != nil {
		t.Fatal(err)
	}
	if len(getter) != 15 {
		t.Fatalf("len(OuterGetter) = %d, want 15", len(getter))
	}
	if binary.BigEndian.Uint16(getter[0:2]) != OuterRemoteID ||
		getter[2] != OuterKindCommand ||
		binary.BigEndian.Uint16(getter[3:5]) != OuterSettingsMailbox ||
		getter[5] != 0 ||
		binary.BigEndian.Uint16(getter[8:10]) != 5 {
		t.Fatalf("unexpected outer getter header: %x", getter[:10])
	}

	setter, err := OuterSetter("mid", -2)
	if err != nil {
		t.Fatal(err)
	}
	if len(setter) != 16 {
		t.Fatalf("len(OuterSetter) = %d, want 16", len(setter))
	}

	// Refuse startup handshake bytes, reset, or malformed inner frames.
	for _, bad := range [][]byte{
		{0xaa, 0xaa, 0xaa, 0xaa, 0xaa},
		{0, 3, 0, 0xff, 1},
		{0, 4, 0, 9, 2, 7},
		nil,
	} {
		if _, err := WrapMailbox112(OuterKindCommand, 0, bad); err == nil {
			t.Fatalf("WrapMailbox112 accepted disallowed payload %x", bad)
		}
	}
}

func TestOuterDecoderAndSessionEveryFragmentBoundary(t *testing.T) {
	cases := []struct {
		name, wire string
		value      int
	}{
		{"treble", "000400090102", 2},
		{"mid", "000400090312", -2},
		{"bass", "000400090503", 3},
		{"preset_index", "0004000a0102", 2},
		{"loudness", "0004000b0101", 1},
		{"night_mode", "0004000c0101", 1},
		{"balance", "0004000e01f2", -2},
		{"output", "0004000f0101", 1},
		{"bluetooth_available", "000400200101", 1},
		{"aux_available", "000400210101", 1},
	}
	now := time.Unix(2000, 0)
	for _, tc := range cases {
		inner, err := hex.DecodeString(tc.wire)
		if err != nil {
			t.Fatal(err)
		}
		outer, err := WrapMailbox112(OuterKindResponse, 1, inner)
		if err != nil {
			t.Fatalf("%s: WrapMailbox112 failed: %v", tc.name, err)
		}
		for split := 0; split <= len(outer); split++ {
			s, err := NewOuterSession(11)
			if err != nil {
				t.Fatal(err)
			}
			ticket, err := s.Begin(tc.name, now.Add(time.Second), now)
			if err != nil {
				t.Fatal(err)
			}
			cand, err := s.Feed(ticket, outer[:split], now)
			if err != nil {
				t.Fatalf("%s split %d first feed: %v", tc.name, split, err)
			}
			if cand == nil {
				cand, err = s.Feed(ticket, outer[split:], now)
				if err != nil {
					t.Fatalf("%s split %d second feed: %v", tc.name, split, err)
				}
			}
			if cand == nil || cand.Field != tc.name || cand.Value != tc.value ||
				cand.CommandConfirmed || cand.Evidence != "outer_crc_and_field_match" {
				t.Fatalf("%s split %d unexpected candidate: %+v", tc.name, split, cand)
			}
		}
	}
}

func TestOuterSessionSealsOnCRCMismatchWrongMailboxAndEcho(t *testing.T) {
	inner, _ := hex.DecodeString("000400090102")
	validOuter, err := WrapMailbox112(OuterKindResponse, 1, inner)
	if err != nil {
		t.Fatal(err)
	}
	corruptCRC := append([]byte(nil), validOuter...)
	corruptCRC[7] ^= 0x01

	corruptPayload := append([]byte(nil), validOuter...)
	corruptPayload[len(corruptPayload)-1] ^= 0x01

	// Build a valid-CRC outer frame for a non-settings mailbox (e.g. mailbox 90).
	wrongMailbox := append([]byte(nil), validOuter...)
	binary.BigEndian.PutUint16(wrongMailbox[3:5], 90)
	crc := outerPacketCRC(wrongMailbox[0:6], wrongMailbox[8:10], wrongMailbox[10:])
	binary.BigEndian.PutUint16(wrongMailbox[6:8], crc)

	outerEcho, err := OuterGetter("treble")
	if err != nil {
		t.Fatal(err)
	}

	now := time.Unix(3000, 0)
	for name, payload := range map[string][]byte{
		"corrupt_crc":     corruptCRC,
		"corrupt_payload": corruptPayload,
		"wrong_mailbox":   wrongMailbox,
		"getter_echo":     outerEcho,
		"duplicate":       append(append([]byte(nil), validOuter...), validOuter...),
		"trailing_byte":   append(append([]byte(nil), validOuter...), 0xaa),
	} {
		s, err := NewOuterSession(21)
		if err != nil {
			t.Fatal(err)
		}
		ticket, err := s.Begin("treble", now.Add(time.Second), now)
		if err != nil {
			t.Fatal(err)
		}
		if got, err := s.Feed(ticket, payload, now); got != nil || !errors.Is(err, ErrAmbiguous) {
			t.Fatalf("%s: expected ErrAmbiguous, got %+v %v", name, got, err)
		}
		if got, err := s.Feed(ticket, validOuter, now); got != nil || !errors.Is(err, ErrTicket) {
			t.Fatalf("%s: sealed outer session accepted follow-up frame: %+v %v", name, got, err)
		}
	}
}

func TestStockMCUSessionArchivedReplies(t *testing.T) {
	// The retained MCU emulation emitted these readbacks in kind-2,
	// status-0 envelopes with a zero CRC field.
	cases := []struct {
		field, payload string
		value          int
	}{
		{"treble", "000400090100", 0},
		{"mid", "000400090300", 0},
		{"bass", "000400090500", 0},
		{"preset_index", "0004000a0100", 0},
		{"loudness", "0004000b0100", 0},
		{"night_mode", "0004000c0100", 0},
		{"balance", "0004000e0100", 0},
		{"output", "0004000f0100", 0},
		{"bluetooth_available", "000400200101", 1},
	}
	now := time.Unix(4000, 0)
	for _, tc := range cases {
		frame, err := hex.DecodeString("aaaa0200700000000006" + tc.payload)
		if err != nil {
			t.Fatal(err)
		}
		var strict OuterDecoder
		if _, err := strict.Feed(frame); err == nil {
			t.Fatalf("%s: strict profile accepted a stock zero-CRC reply", tc.field)
		}
		for split := 0; split < len(frame); split++ {
			session, err := NewStockMCUSession(1)
			if err != nil {
				t.Fatal(err)
			}
			ticket, err := session.Begin(tc.field, now.Add(time.Second), now)
			if err != nil {
				t.Fatal(err)
			}
			if got, err := session.Feed(ticket, frame[:split], now); got != nil || err != nil {
				t.Fatalf("%s split %d: premature result %+v %v", tc.field, split, got, err)
			}
			got, err := session.Feed(ticket, frame[split:], now)
			if err != nil || got == nil || got.Field != tc.field || got.Value != tc.value ||
				got.CommandConfirmed || got.Evidence != "outer_zero_crc_field_match" {
				t.Fatalf("%s split %d: unexpected result %+v %v", tc.field, split, got, err)
			}
		}
	}
}

func TestStockMCUSessionRejectsUnexpectedReply(t *testing.T) {
	now := time.Unix(4000, 0)
	for name, wire := range map[string]string{
		"nonzero_crc":    "aaaa0200700000010006000400090100",
		"wrong_kind":     "aaaa0100700000000006000400090100",
		"wrong_status":   "aaaa0200700100000006000400090100",
		"wrong_mailbox":  "aaaa0200710000000006000400090100",
		"wrong_field":    "aaaa0200700000000006000400090300",
		"inner_checksum": "aaaa0200700000000006000401090100",
		"getter_echo":    "aaaa020070000000000500030a0901",
		"trailing_byte":  "aaaa0200700000000006000400090100aa",
	} {
		frame, err := hex.DecodeString(wire)
		if err != nil {
			t.Fatal(err)
		}
		session, err := NewStockMCUSession(1)
		if err != nil {
			t.Fatal(err)
		}
		ticket, err := session.Begin("treble", now.Add(time.Second), now)
		if err != nil {
			t.Fatal(err)
		}
		if got, err := session.Feed(ticket, frame, now); got != nil || !errors.Is(err, ErrAmbiguous) {
			t.Fatalf("%s: unexpected result %+v %v", name, got, err)
		}
	}
}

func FuzzOuterDecoder(f *testing.F) {
	inner, _ := hex.DecodeString("000400090102")
	validOuter, _ := WrapMailbox112(OuterKindResponse, 1, inner)
	f.Add(validOuter, byte(3))
	f.Add([]byte{0xaa, 0xaa, 1, 0, 112, 0, 0, 0, 0, 6, 0, 4, 0, 9, 1, 2}, byte(2))
	f.Fuzz(func(t *testing.T, data []byte, width byte) {
		if len(data) > 8192 {
			return
		}
		var d OuterDecoder
		step := int(width) + 1
		for start := 0; start < len(data); start += step {
			end := start + step
			if end > len(data) {
				end = len(data)
			}
			frames, _ := d.Feed(data[start:end])
			if d.Pending() > OuterMaxBuffer {
				t.Fatal("unbounded retained outer buffer")
			}
			for _, frame := range frames {
				if frame.RemoteID != OuterRemoteID || len(frame.Payload) < 5 || len(frame.Payload) > OuterMaxPayload {
					t.Fatalf("invalid emitted outer frame: %+v", frame)
				}
			}
		}
	})
}
