package pcm

import (
	"context"
	"encoding/binary"
	"encoding/hex"
	"io"
	"net"
	"sync/atomic"
	"time"
)

const HeaderBytes = 64
const MaxWirePayload = 65536

const scheduledHeaderBytes = 80

func headerBytes(version uint16) int {
	if version == 2 {
		return scheduledHeaderBytes
	}
	return HeaderBytes
}

// StreamDriver uses an already authenticated/privately inherited connected
// stream. It never dials an address. Cancellation or any framing/transport
// failure permanently retires the stream; uncertain requests are never retried.
type StreamDriver struct {
	conn         net.Conn
	version      uint16
	busy         atomic.Bool
	retired      atomic.Bool
	lastSequence uint64 // accessed by the sole Exchange owner
}

func NewStreamDriver(conn net.Conn) (*StreamDriver, error) {
	return newStreamDriver(conn, 1)
}

// NewScheduledStreamDriver selects private protocol v2. Both peers must be
// configured for v2, with the same local clock domain.
func NewScheduledStreamDriver(conn net.Conn) (*StreamDriver, error) {
	return newStreamDriver(conn, 2)
}

func newStreamDriver(conn net.Conn, version uint16) (*StreamDriver, error) {
	if conn == nil {
		return nil, ErrInput
	}
	return &StreamDriver{conn: conn, version: version}, nil
}
func (s *StreamDriver) Close() error { s.retired.Store(true); return s.conn.Close() }

// Retired reports whether the underlying stream has been closed or retired.
func (s *StreamDriver) Retired() bool { return s.retired.Load() }

func encodeRequest(r Request, version uint16) ([]byte, error) {
	if !r.Timing.valid() || (r.Timing != (Timing{}) && (version != 2 || r.Operation != Write)) {
		return nil, ErrInput
	}
	id, err := hex.DecodeString(r.Token.Instance)
	if err != nil || len(id) != 16 || r.Sequence == 0 || len(r.Data) > MaxWirePayload {
		return nil, ErrInput
	}
	switch r.Operation {
	case VerifyIdle:
		if r.Format != (Format{}) || r.FirstFrame != 0 || r.Frames != 0 || len(r.Data) != 0 {
			return nil, ErrInput
		}
	case Open, Release:
		if r.Token.Generation == 0 || r.Format.FrameBytes() == 0 || r.Frames != 0 || len(r.Data) != 0 {
			return nil, ErrInput
		}
		if r.Operation == Open && r.FirstFrame != 0 {
			return nil, ErrInput
		}
	case Write:
		width := r.Format.FrameBytes()
		if r.Token.Generation == 0 || width == 0 || r.Frames < 1 || r.Frames > 4096 || uint64(r.Frames)*uint64(width) != uint64(len(r.Data)) {
			return nil, ErrInput
		}
	default:
		return nil, ErrInput
	}
	header := headerBytes(version)
	b := make([]byte, header+len(r.Data))
	copy(b, "PCM1")
	binary.LittleEndian.PutUint16(b[4:6], version)
	binary.LittleEndian.PutUint16(b[6:8], uint16(r.Operation))
	binary.LittleEndian.PutUint64(b[8:16], r.Sequence)
	binary.LittleEndian.PutUint64(b[16:24], r.Token.Generation)
	copy(b[24:40], id)
	binary.LittleEndian.PutUint32(b[40:44], r.Format.Rate)
	binary.LittleEndian.PutUint16(b[44:46], r.Format.Channels)
	binary.LittleEndian.PutUint16(b[46:48], uint16(r.Format.Encoding))
	binary.LittleEndian.PutUint64(b[48:56], r.FirstFrame)
	binary.LittleEndian.PutUint32(b[56:60], r.Frames)
	binary.LittleEndian.PutUint32(b[60:64], uint32(len(r.Data)))
	if version == 2 {
		binary.LittleEndian.PutUint16(b[64:66], uint16(r.Timing.Clock))
		binary.LittleEndian.PutUint64(b[72:80], r.Timing.PlayTimeNS)
	}
	copy(b[header:], r.Data)
	return b, nil
}
func decodeReply(b []byte, version uint16) (Reply, error) {
	if len(b) != headerBytes(version) || string(b[:4]) != "PCMR" || binary.LittleEndian.Uint16(b[4:6]) != version || binary.LittleEndian.Uint16(b[62:64]) != 0 {
		return Reply{}, ErrEvidence
	}
	r := Reply{Operation: Operation(binary.LittleEndian.Uint16(b[6:8])), Sequence: binary.LittleEndian.Uint64(b[8:16]), Token: Token{Generation: binary.LittleEndian.Uint64(b[16:24]), Instance: hex.EncodeToString(b[24:40])},
		Format: Format{Rate: binary.LittleEndian.Uint32(b[40:44]), Channels: binary.LittleEndian.Uint16(b[44:46]), Encoding: Encoding(binary.LittleEndian.Uint16(b[46:48]))}, FirstFrame: binary.LittleEndian.Uint64(b[48:56]), Frames: binary.LittleEndian.Uint32(b[56:60]), Effect: Effect(binary.LittleEndian.Uint16(b[60:62]))}
	if version == 2 {
		r.Timing = Timing{Clock: Clock(binary.LittleEndian.Uint16(b[64:66])), PlayTimeNS: binary.LittleEndian.Uint64(b[72:80])}
		if b[66] != 0 || b[67] != 0 || binary.LittleEndian.Uint32(b[68:72]) != 0 ||
			!r.Timing.valid() || (r.Operation != Write && r.Timing != (Timing{})) {
			return Reply{}, ErrEvidence
		}
	}
	if r.Effect < Accepted || r.Effect > Unknown {
		return Reply{}, ErrEvidence
	}
	return r, nil
}
func (s *StreamDriver) Exchange(parent context.Context, r Request) (Reply, error) {
	if parent == nil {
		return Reply{}, ErrInput
	}
	if !s.busy.CompareAndSwap(false, true) {
		return Reply{}, ErrBusy
	}
	defer s.busy.Store(false)
	if s.retired.Load() {
		return Reply{}, ErrClosed
	}
	b, err := encodeRequest(r, s.version)
	if err != nil {
		return Reply{}, err
	}
	if r.Sequence <= s.lastSequence {
		return Reply{}, ErrStale
	}
	ctx, cancel := context.WithTimeout(parent, 30*time.Second)
	defer cancel()
	if ctx.Err() != nil {
		return Reply{}, ctx.Err()
	}
	deadline, _ := ctx.Deadline()
	if err = s.conn.SetDeadline(deadline); err != nil {
		_ = s.Close()
		return Reply{}, err
	}
	cancelled := make(chan struct{})
	stop := context.AfterFunc(ctx, func() { _ = s.Close(); close(cancelled) })
	defer func() {
		if !stop() {
			<-cancelled
		}
	}()
	s.lastSequence = r.Sequence
	for len(b) > 0 {
		var n int
		n, err = s.conn.Write(b)
		if err != nil {
			_ = s.Close()
			return Reply{}, err
		}
		if n <= 0 || n > len(b) {
			_ = s.Close()
			return Reply{}, io.ErrNoProgress
		}
		b = b[n:]
	}
	var storage [scheduledHeaderBytes]byte
	header := storage[:headerBytes(s.version)]
	if _, err = io.ReadFull(s.conn, header); err != nil {
		_ = s.Close()
		return Reply{}, err
	}
	p, err := decodeReply(header, s.version)
	if err != nil || !matches(r, p) {
		_ = s.Close()
		return Reply{}, ErrEvidence
	}
	if ctx.Err() != nil {
		_ = s.Close()
		return Reply{}, ctx.Err()
	}
	return p, nil
}
