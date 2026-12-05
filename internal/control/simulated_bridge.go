package control

import (
	"bytes"
	"context"
	"io"
	"net"
	"sync"
	"sync/atomic"
	"time"

	"speakerplatform/internal/bridge"
	"speakerplatform/internal/legacy"
)

// SimulatedBridge implements Backend using in-memory net.Pipe streams and
// bridge.Exchange (inner framing or Mailbox 112 with strict or stock MCU
// reply framing). It retains Backend.Name() == "simulated" and has no physical
// hardware, serial port, or network access.
type SimulatedBridge struct {
	mu         sync.Mutex
	Outer      bool
	StockMCU   bool
	Delay      time.Duration
	Values     map[string]int
	Calls      int
	Mismatch   bool
	OmitReply  bool
	CorruptCRC bool
	EchoSetter bool
	generation atomic.Uint64
}

func (b *SimulatedBridge) Name() string { return "simulated" }

func (b *SimulatedBridge) Initial() map[string]int {
	out := make(map[string]int, len(legacy.Fields()))
	for field := range legacy.Fields() {
		out[field] = 0
	}
	return out
}

func (b *SimulatedBridge) CallCount() int {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.Calls
}

func (b *SimulatedBridge) Apply(ctx context.Context, field string, value int) ApplyResult {
	gen := b.generation.Add(1)
	deadline, ok := ctx.Deadline()
	if !ok {
		deadline = time.Now().Add(time.Second)
	}

	b.mu.Lock()
	b.Calls++
	stockMCU := b.StockMCU
	outer := b.Outer || stockMCU
	delay := b.Delay
	mismatch := b.Mismatch
	omitReply := b.OmitReply
	corruptCRC := b.CorruptCRC
	echoSetter := b.EchoSetter
	b.mu.Unlock()

	var (
		exchange *bridge.Exchange
		err      error
	)
	switch {
	case stockMCU:
		exchange, err = bridge.NewStockMCU(gen, field, value, deadline)
	case outer:
		exchange, err = bridge.NewOuter(gen, field, value, deadline)
	default:
		exchange, err = bridge.New(gen, field, value, deadline)
	}
	if err != nil {
		return ApplyResult{}
	}

	client, peer := net.Pipe()
	go b.servePeer(ctx, peer, field, value, outer, stockMCU, delay, mismatch, omitReply, corruptCRC, echoSetter)

	result := exchange.Run(ctx, client)
	return ApplyResult{Bridge: &result}
}

func (b *SimulatedBridge) servePeer(
	ctx context.Context,
	peer net.Conn,
	field string,
	value int,
	outer bool,
	stockMCU bool,
	delay time.Duration,
	mismatch bool,
	omitReply bool,
	corruptCRC bool,
	echoSetter bool,
) {
	defer peer.Close()
	if deadline, ok := ctx.Deadline(); ok {
		_ = peer.SetDeadline(deadline)
	}

	expectedSetter, err := legacy.Setter(field, value)
	if err != nil {
		return
	}
	expectedGetter, err := legacy.Getter(field)
	if err != nil {
		return
	}

	if outer {
		wire := make([]byte, 31)
		if _, err := io.ReadFull(peer, wire); err != nil {
			return
		}
		var dec legacy.OuterDecoder
		frames, err := dec.Feed(wire)
		if err != nil || len(frames) != 2 || dec.Pending() != 0 {
			return
		}
		if frames[0].Kind != legacy.OuterKindCommand || frames[0].Mailbox != legacy.OuterSettingsMailbox ||
			frames[0].Status != 0 || !bytes.Equal(frames[0].Payload, expectedSetter) {
			return
		}
		if frames[1].Kind != legacy.OuterKindCommand || frames[1].Mailbox != legacy.OuterSettingsMailbox ||
			frames[1].Status != 0 || !bytes.Equal(frames[1].Payload, expectedGetter) {
			return
		}
	} else {
		wire := make([]byte, 11)
		if _, err := io.ReadFull(peer, wire); err != nil {
			return
		}
		if !bytes.Equal(wire[:6], expectedSetter) || !bytes.Equal(wire[6:11], expectedGetter) {
			return
		}
	}

	if delay > 0 {
		timer := time.NewTimer(delay)
		defer timer.Stop()
		select {
		case <-ctx.Done():
			return
		case <-timer.C:
		}
	}

	if omitReply {
		return
	}

	b.mu.Lock()
	if b.Values == nil {
		b.Values = b.Initial()
	}
	b.Values[field] = value
	readbackVal := value
	if mismatch {
		readbackVal = b.Initial()[field]
	}
	b.mu.Unlock()

	f := legacy.Fields()[field]
	raw, err := legacy.Encode(field, readbackVal)
	if err != nil {
		return
	}
	innerReply := []byte{0, 4, 0, f.Command, f.Getter, raw}
	if echoSetter {
		innerReply = expectedSetter
	}

	if !outer {
		_, _ = peer.Write(innerReply)
		return
	}

	kind, status := legacy.OuterKindResponse, byte(1)
	if stockMCU {
		kind, status = legacy.OuterKindCommand, 0
	}
	outerReply, err := legacy.WrapMailbox112(kind, status, innerReply)
	if err != nil {
		return
	}
	if stockMCU {
		clear(outerReply[6:8])
	}
	if corruptCRC {
		outerReply[7] ^= 0x01
	}
	_, _ = peer.Write(outerReply)
}
