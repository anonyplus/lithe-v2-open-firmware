package aes67

import (
	"bytes"
	"testing"
)

func TestParseRTPStandard(t *testing.T) {
	// Standard RTP packet: V=2, P=0, X=0, CC=0, M=0, PT=96, Seq=1000, TS=48000, SSRC=0x12345678
	// 4 samples of stereo L16 (8 int16 = 16 bytes)
	samples := []int16{100, -100, 200, -200, 300, -300, 400, -400}
	payload := EncodeL16(samples)

	pkt := &Packet{
		Header: Header{
			Version:        2,
			PayloadType:    PayloadTypeL16,
			SequenceNumber: 1000,
			Timestamp:      48000,
			SSRC:           0x12345678,
		},
		Payload: payload,
	}

	wire, err := pkt.Marshal()
	if err != nil {
		t.Fatalf("Marshal failed: %v", err)
	}

	if len(wire) != MinHeader+len(payload) {
		t.Fatalf("expected wire length %d, got %d", MinHeader+len(payload), len(wire))
	}

	parsed, err := ParseRTP(wire)
	if err != nil {
		t.Fatalf("ParseRTP failed: %v", err)
	}

	if parsed.Header.Version != 2 || parsed.Header.PayloadType != PayloadTypeL16 ||
		parsed.Header.SequenceNumber != 1000 || parsed.Header.Timestamp != 48000 ||
		parsed.Header.SSRC != 0x12345678 {
		t.Fatalf("Header mismatch: %+v", parsed.Header)
	}

	if !bytes.Equal(parsed.Payload, payload) {
		t.Fatalf("Payload mismatch")
	}

	decoded, err := DecodeL16(parsed.Payload, 2)
	if err != nil {
		t.Fatalf("DecodeL16 failed: %v", err)
	}

	for i := range samples {
		if decoded[i] != samples[i] {
			t.Errorf("sample %d mismatch: got %d, want %d", i, decoded[i], samples[i])
		}
	}
}

func TestParseRTPWithCSRCAndExtension(t *testing.T) {
	extData := []byte{0x01, 0x02, 0x03, 0x04} // 1 word = 4 bytes
	pkt := &Packet{
		Header: Header{
			Version:        2,
			Extension:      true,
			CSRCCount:      2,
			PayloadType:    PayloadTypeL16,
			SequenceNumber: 42,
			Timestamp:      96000,
			SSRC:           0xAABBCCDD,
			CSRCs:          []uint32{0x11111111, 0x22222222},
			ExtensionID:    0xBEDE,
			ExtensionData:  extData,
		},
		Payload: []byte{0x00, 0x01, 0x00, 0x02},
	}

	wire, err := pkt.Marshal()
	if err != nil {
		t.Fatalf("Marshal failed: %v", err)
	}

	parsed, err := ParseRTP(wire)
	if err != nil {
		t.Fatalf("ParseRTP failed: %v", err)
	}

	if len(parsed.Header.CSRCs) != 2 || parsed.Header.CSRCs[0] != 0x11111111 || parsed.Header.CSRCs[1] != 0x22222222 {
		t.Errorf("CSRCs mismatch: %v", parsed.Header.CSRCs)
	}

	if !parsed.Header.Extension || parsed.Header.ExtensionID != 0xBEDE || !bytes.Equal(parsed.Header.ExtensionData, extData) {
		t.Errorf("Extension mismatch: %+v", parsed.Header)
	}
}

func TestParseRTPInvalid(t *testing.T) {
	// Too short
	if _, err := ParseRTP([]byte{0x80, 0x60}); err == nil {
		t.Errorf("expected error on short packet, got nil")
	}

	// Bad version (0 instead of 2)
	badVer := make([]byte, 12)
	badVer[0] = 0x00 // version 0
	if _, err := ParseRTP(badVer); err == nil {
		t.Errorf("expected error on version 0, got nil")
	}

	// Truncated CSRCs
	badCSRC := make([]byte, 14)
	badCSRC[0] = 0x82 // V=2, CC=2 (requires 12 + 8 = 20 bytes)
	if _, err := ParseRTP(badCSRC); err == nil {
		t.Errorf("expected error on truncated CSRC, got nil")
	}
}

func TestDecodeL24(t *testing.T) {
	// 2 samples of stereo 24-bit audio: 2 channels * 3 bytes = 6 bytes
	// Channel 0: 0x7F0000 (+max ~32512), Channel 1: 0x800000 (-max -32768)
	payload := []byte{0x7F, 0x00, 0x00, 0x80, 0x00, 0x00}
	decoded, err := DecodeL24(payload, 2)
	if err != nil {
		t.Fatalf("DecodeL24 failed: %v", err)
	}

	if len(decoded) != 2 {
		t.Fatalf("expected 2 samples, got %d", len(decoded))
	}

	if decoded[0] != 0x7F00 {
		t.Errorf("sample 0 expected 0x7F00, got %04x", decoded[0])
	}
	if decoded[1] != -32768 {
		t.Errorf("sample 1 expected -32768, got %d", decoded[1])
	}

	// Misaligned payload length
	if _, err := DecodeL24([]byte{0x01, 0x02, 0x03, 0x04}, 2); err == nil {
		t.Errorf("expected error on misaligned 24-bit payload")
	}
}

func TestParseRTPCopiesPayloadIndependentOfCallerBuffer(t *testing.T) {
	wire, err := (&Packet{
		Header: Header{
			Version:        2,
			PayloadType:    PayloadTypeL16,
			SequenceNumber: 7,
			Timestamp:      352,
			SSRC:           0x41503250,
		},
		Payload: EncodeL16([]int16{1234, -5678}),
	}).Marshal()
	if err != nil {
		t.Fatalf("Marshal failed: %v", err)
	}
	parsed, err := ParseRTP(wire)
	if err != nil {
		t.Fatalf("ParseRTP failed: %v", err)
	}
	want := append([]byte(nil), parsed.Payload...)
	for i := MinHeader; i < len(wire); i++ {
		wire[i] = 0xAA
	}
	if !bytes.Equal(parsed.Payload, want) {
		t.Fatalf("ParseRTP aliased caller buffer: got %v, want %v", parsed.Payload, want)
	}
}
