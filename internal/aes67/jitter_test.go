package aes67

import (
	"testing"
)

func makePacket(seq uint16) *Packet {
	return &Packet{
		Header: Header{
			Version:        2,
			PayloadType:    PayloadTypeL16,
			SequenceNumber: seq,
			Timestamp:      uint32(seq) * 48,
		},
		Payload: []byte{0x00, 0x01, 0x00, 0x02},
	}
}

func TestJitterBufferInOrder(t *testing.T) {
	jb := NewJitterBuffer(16)

	for seq := uint16(10); seq < 20; seq++ {
		if !jb.Push(makePacket(seq)) {
			t.Fatalf("failed to push packet %d", seq)
		}
	}

	for expected := uint16(10); expected < 20; expected++ {
		pkt, ok, skipped := jb.Pop()
		if !ok || skipped || pkt == nil {
			t.Fatalf("expected packet %d, got ok=%v, skipped=%v", expected, ok, skipped)
		}
		if pkt.Header.SequenceNumber != expected {
			t.Fatalf("expected sequence %d, got %d", expected, pkt.Header.SequenceNumber)
		}
	}

	// Buffer should now be empty
	_, ok, _ := jb.Pop()
	if ok {
		t.Fatalf("expected empty buffer")
	}
}

func TestJitterBufferReordering(t *testing.T) {
	jb := NewJitterBuffer(16)

	// Arrival order: 100, 102, 101, 104, 103
	order := []uint16{100, 102, 101, 104, 103}
	for _, seq := range order {
		if !jb.Push(makePacket(seq)) {
			t.Fatalf("failed to push %d", seq)
		}
	}

	// Should be popped in strictly sorted sequence: 100, 101, 102, 103, 104
	for expected := uint16(100); expected <= 104; expected++ {
		pkt, ok, skipped := jb.Pop()
		if !ok || skipped || pkt == nil {
			t.Fatalf("expected packet %d, got ok=%v, skipped=%v", expected, ok, skipped)
		}
		if pkt.Header.SequenceNumber != expected {
			t.Fatalf("expected sequence %d, got %d", expected, pkt.Header.SequenceNumber)
		}
	}
}

func TestJitterBufferSequenceWrapAround(t *testing.T) {
	jb := NewJitterBuffer(16)

	// Wrap across uint16 boundary: 65534, 65535, 0, 1
	seqs := []uint16{65534, 65535, 0, 1}
	for _, seq := range seqs {
		if !jb.Push(makePacket(seq)) {
			t.Fatalf("failed to push wrap sequence %d", seq)
		}
	}

	for _, expected := range seqs {
		pkt, ok, skipped := jb.Pop()
		if !ok || skipped || pkt == nil {
			t.Fatalf("expected packet %d, got ok=%v, skipped=%v", expected, ok, skipped)
		}
		if pkt.Header.SequenceNumber != expected {
			t.Fatalf("expected sequence %d, got %d", expected, pkt.Header.SequenceNumber)
		}
	}
}

func TestJitterBufferDuplicateAndStale(t *testing.T) {
	jb := NewJitterBuffer(16)

	jb.Push(makePacket(50))
	pkt, ok, _ := jb.Pop()
	if !ok || pkt.Header.SequenceNumber != 50 {
		t.Fatalf("expected packet 50")
	}

	// Pushing 50 again now that it has been popped (it is stale)
	if jb.Push(makePacket(50)) {
		t.Errorf("expected stale packet 50 to be rejected")
	}

	// Pushing duplicate before pop
	jb.Push(makePacket(51))
	if !jb.Push(makePacket(51)) {
		// Overwriting existing slot is accepted
	}
}

func TestJitterBufferGapConcealment(t *testing.T) {
	jb := NewJitterBuffer(8)

	// Packet 200 arrives, packet 201 is lost, packet 202 arrives
	jb.Push(makePacket(200))
	jb.Push(makePacket(202))

	// Pop 200
	pkt, ok, skipped := jb.Pop()
	if !ok || skipped || pkt.Header.SequenceNumber != 200 {
		t.Fatalf("expected packet 200")
	}

	// Repeated queries for 201 should trigger concealment (skipped == true)
	var skippedDetected bool
	for i := 0; i < 5; i++ {
		_, ok, skipped = jb.Pop()
		if skipped {
			skippedDetected = true
			break
		}
	}

	if !skippedDetected {
		t.Fatalf("expected gap concealment (skipped) for missing packet 201")
	}

	// After skipping 201, next pop should yield 202
	pkt, ok, skipped = jb.Pop()
	if !ok || skipped || pkt.Header.SequenceNumber != 202 {
		t.Fatalf("expected packet 202 after skipping 201, got pkt=%v ok=%v skipped=%v", pkt, ok, skipped)
	}
}
