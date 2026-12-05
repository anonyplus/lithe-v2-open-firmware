package aes67

import (
	"errors"
	"sync"
)

var (
	ErrBufferFull = errors.New("jitter buffer full")
	ErrBufferEmpty = errors.New("jitter buffer empty")
)

// SeqDiff calculates the signed modular difference (a - b) for 16-bit sequence numbers.
// Returns > 0 if a is after b, < 0 if a is before b, and 0 if equal.
func SeqDiff(a, b uint16) int16 {
	return int16(a - b)
}

// JitterBuffer implements a bounded reordering jitter buffer for RTP audio streams.
type JitterBuffer struct {
	mu           sync.Mutex
	capacity     int
	initialized  bool
	expectedSeq  uint16
	slots        map[uint16]*Packet
	maxLateDrop  int16
	maxAheadDrop int16
	consecutiveGaps int
}

// NewJitterBuffer creates a buffer with the given capacity (maximum out-of-order packet depth).
func NewJitterBuffer(capacity int) *JitterBuffer {
	if capacity < 4 {
		capacity = 16
	}
	return &JitterBuffer{
		capacity:     capacity,
		slots:        make(map[uint16]*Packet, capacity),
		maxLateDrop:  -64,
		maxAheadDrop: int16(capacity * 2),
	}
}

// Push inserts an incoming RTP packet into the jitter buffer.
// Returns true if buffered or ready, false if dropped as duplicate or excessively stale.
func (jb *JitterBuffer) Push(pkt *Packet) bool {
	if pkt == nil {
		return false
	}

	jb.mu.Lock()
	defer jb.mu.Unlock()

	seq := pkt.Header.SequenceNumber

	if !jb.initialized {
		jb.initialized = true
		jb.expectedSeq = seq
		jb.slots[seq] = pkt
		return true
	}

	diff := SeqDiff(seq, jb.expectedSeq)

	// If packet is older than our late-drop horizon, discard
	if diff < 0 {
		return false
	}

	// If packet is excessively far ahead (beyond max ahead drop), re-synchronize
	if diff > jb.maxAheadDrop {
		// Flush old slots and jump expectedSeq to current
		jb.slots = make(map[uint16]*Packet, jb.capacity)
		jb.expectedSeq = seq
		jb.slots[seq] = pkt
		return true
	}

	// If buffer is already at capacity and this packet would exceed it
	if len(jb.slots) >= jb.capacity {
		if _, exists := jb.slots[seq]; !exists {
			return false
		}
	}

	// Store packet
	jb.slots[seq] = pkt
	return true
}

// Pop retrieves the next in-sequence packet, or drops a missing packet if timeout/gap threshold is reached.
// Returns the packet and a boolean indicating whether a valid packet was returned.
// If a missing packet had to be skipped (packet loss concealment point), popped is nil and skipped is true.
func (jb *JitterBuffer) Pop() (pkt *Packet, ok bool, skipped bool) {
	jb.mu.Lock()
	defer jb.mu.Unlock()

	if !jb.initialized || len(jb.slots) == 0 {
		return nil, false, false
	}

	// Check if expected packet is in slots
	if p, found := jb.slots[jb.expectedSeq]; found {
		delete(jb.slots, jb.expectedSeq)
		jb.expectedSeq++
		jb.consecutiveGaps = 0
		return p, true, false
	}

	// Expected packet is missing. Check if we have packets further ahead.
	minAhead := int16(32767)
	for seq := range jb.slots {
		d := SeqDiff(seq, jb.expectedSeq)
		if d > 0 && d < minAhead {
			minAhead = d
		}
	}

	// If buffer has accumulated ahead packets or repeated missing queries, skip the gap
	if len(jb.slots) >= jb.capacity/2 || jb.consecutiveGaps >= 2 {
		jb.expectedSeq++
		jb.consecutiveGaps = 0
		return nil, false, true // gap occurred, caller should conceal with silence
	}

	jb.consecutiveGaps++
	return nil, false, false
}

// Reset clears buffer state and sequence tracking.
func (jb *JitterBuffer) Reset() {
	jb.mu.Lock()
	defer jb.mu.Unlock()
	jb.initialized = false
	jb.slots = make(map[uint16]*Packet, jb.capacity)
	jb.consecutiveGaps = 0
}

// Depth returns the current number of buffered packets awaiting playback.
func (jb *JitterBuffer) Depth() int {
	jb.mu.Lock()
	defer jb.mu.Unlock()
	return len(jb.slots)
}
