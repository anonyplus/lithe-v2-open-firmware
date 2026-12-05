package pcm

import (
	"context"
	"encoding/binary"
	"errors"
	"io"
	"net"
	"strings"
	"testing"
	"time"
)

func wireReply(r Request) []byte {
	b, _ := encodeRequest(r, 1)
	b = b[:HeaderBytes]
	copy(b, "PCMR")
	p := receipt(r)
	binary.LittleEndian.PutUint16(b[60:62], uint16(p.Effect))
	binary.LittleEndian.PutUint16(b[62:64], 0)
	return b
}
func testRequest() Request {
	return Request{Operation: Write, Sequence: 3, Token: Token{Instance: strings.Repeat("a", 32), Generation: 2}, Format: stereo, FirstFrame: 500, Frames: 2, Data: []byte{1, 2, 3, 4, 5, 6, 7, 8}}
}

func TestFragmentedAdapterReplyAndExactPCMBytes(t *testing.T) {
	client, server := net.Pipe()
	defer server.Close()
	driver, _ := NewStreamDriver(client)
	defer driver.Close()
	request := testRequest()
	wire, _ := encodeRequest(request, 1)
	finished := make(chan error, 1)
	go func() {
		b := make([]byte, len(wire))
		if _, err := io.ReadFull(server, b); err != nil {
			finished <- err
			return
		}
		if string(b) != string(wire) {
			finished <- ErrEvidence
			return
		}
		for _, v := range wireReply(request) {
			if _, err := server.Write([]byte{v}); err != nil {
				finished <- err
				return
			}
		}
		finished <- nil
	}()
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	p, err := driver.Exchange(ctx, request)
	if err != nil || !matches(request, p) || p.Effect != Accepted {
		t.Fatalf("%+v %v", p, err)
	}
	if err = <-finished; err != nil {
		t.Fatal(err)
	}
	if _, err = driver.Exchange(ctx, request); !errors.Is(err, ErrStale) {
		t.Fatal("request sequence reused")
	}
}

func TestTruncatedForeignOrInvalidReplyRetiresStream(t *testing.T) {
	for _, mode := range []string{"short", "generation", "sequence", "reserved", "version", "effect"} {
		t.Run(mode, func(t *testing.T) {
			client, server := net.Pipe()
			driver, _ := NewStreamDriver(client)
			defer driver.Close()
			r := testRequest()
			go func() {
				defer server.Close()
				b := make([]byte, HeaderBytes+len(r.Data))
				_, _ = io.ReadFull(server, b)
				reply := wireReply(r)
				switch mode {
				case "short":
					reply = reply[:31]
				case "generation":
					reply[16]++
				case "sequence":
					reply[8]++
				case "reserved":
					reply[62] = 1
				case "version":
					reply[4] = 2
				case "effect":
					reply[60] = 77
				}
				_, _ = server.Write(reply)
			}()
			ctx, cancel := context.WithTimeout(context.Background(), time.Second)
			defer cancel()
			if _, err := driver.Exchange(ctx, r); err == nil {
				t.Fatal("invalid receipt accepted")
			}
			r.Sequence++
			if _, err := driver.Exchange(ctx, r); !errors.Is(err, ErrClosed) {
				t.Fatal("failed transport reused")
			}
		})
	}
}

func TestAdapterCancellationClosesBothDirections(t *testing.T) {
	client, server := net.Pipe()
	defer server.Close()
	driver, _ := NewStreamDriver(client)
	defer driver.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Millisecond)
	defer cancel()
	if _, err := driver.Exchange(ctx, testRequest()); err == nil {
		t.Fatal("blocked write did not stop")
	}
	if !driver.retired.Load() {
		t.Fatal("cancelled stream reused")
	}
	_ = server.SetReadDeadline(time.Now().Add(time.Second))
	var b [1]byte
	if _, err := server.Read(b[:]); err == nil {
		t.Fatal("peer still writable after cancellation")
	}
}

func FuzzPCMReplyDecoder(f *testing.F) {
	f.Add(wireReply(testRequest()))
	f.Add([]byte("PCMR"))
	f.Add(make([]byte, 64))
	f.Fuzz(func(t *testing.T, b []byte) {
		p, err := decodeReply(b, 1)
		if err != nil {
			return
		}
		if len(b) != 64 || p.Effect < Accepted || p.Effect > Unknown {
			t.Fatal("invalid response contract")
		}
		// A decoded reply cannot prove any different generation's request.
		r := testRequest()
		r.Token.Generation = p.Token.Generation + 1
		if matches(r, p) {
			t.Fatal("foreign generation matched")
		}
	})
}

func TestScheduledReceiptsEchoClockAndDeadline(t *testing.T) {
	for _, mode := range []string{"valid", "clock", "deadline", "reserved", "version"} {
		t.Run(mode, func(t *testing.T) {
			client, server := net.Pipe()
			driver, _ := NewScheduledStreamDriver(client)
			defer driver.Close()
			r := testRequest()
			r.Timing = Timing{Clock: ClockMonotonicRaw, PlayTimeNS: 1234567890}
			wire, err := encodeRequest(r, 2)
			if err != nil {
				t.Fatal(err)
			}
			go func() {
				defer server.Close()
				b := make([]byte, len(wire))
				if _, err := io.ReadFull(server, b); err != nil || string(b) != string(wire) {
					return
				}
				b = b[:scheduledHeaderBytes]
				copy(b, "PCMR")
				binary.LittleEndian.PutUint16(b[60:62], uint16(Accepted))
				binary.LittleEndian.PutUint16(b[62:64], 0)
				switch mode {
				case "clock":
					b[64] = byte(ClockMonotonic)
				case "deadline":
					b[72]++
				case "reserved":
					b[66] = 1
				case "version":
					b[4] = 1
				}
				_, _ = server.Write(b)
			}()
			ctx, cancel := context.WithTimeout(context.Background(), time.Second)
			defer cancel()
			receipt, err := driver.Exchange(ctx, r)
			if mode == "valid" {
				if err != nil || receipt.Timing != r.Timing {
					t.Fatalf("missing scheduled timing receipt: %+v %v", receipt, err)
				}
				return
			}
			if !errors.Is(err, ErrEvidence) {
				t.Fatalf("invalid scheduled receipt accepted: %v", err)
			}
			r.Sequence++
			if _, err := driver.Exchange(ctx, r); !errors.Is(err, ErrClosed) {
				t.Fatalf("invalid scheduled stream reused: %v", err)
			}
		})
	}
}

func TestScheduledRequestsRequireV2AndAValidWriteClock(t *testing.T) {
	r := testRequest()
	r.Timing = Timing{Clock: ClockMonotonicRaw, PlayTimeNS: 1}
	if _, err := encodeRequest(r, 1); !errors.Is(err, ErrInput) {
		t.Fatal("version 1 silently discarded timing")
	}
	for _, invalid := range []Timing{{Clock: 3, PlayTimeNS: 1}, {Clock: ClockMonotonic}, {PlayTimeNS: 1}} {
		r.Timing = invalid
		if _, err := encodeRequest(r, 2); !errors.Is(err, ErrInput) {
			t.Fatalf("invalid timing accepted: %+v", invalid)
		}
	}
	r.Timing = Timing{Clock: ClockMonotonic, PlayTimeNS: 1}
	r.Operation, r.Data, r.Frames = Release, nil, 0
	if _, err := encodeRequest(r, 2); !errors.Is(err, ErrInput) {
		t.Fatal("release carried a frame deadline")
	}
}
