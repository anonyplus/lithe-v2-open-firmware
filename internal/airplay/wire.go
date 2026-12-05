// Package airplay connects the pinned open receiver backend to registered source
// and PCM contracts. This version requires an explicit unscheduled/null lab scope.
package airplay

import (
	"encoding/binary"
	"errors"
	"math"

	"speakerplatform/internal/pcm"
)

const HeaderBytes = 96
const MaxPayload = 16384

type Operation uint16

const (
	Hello Operation = 1
	Open  Operation = 2
	Ready Operation = 3
	Audio Operation = 4
	Flush Operation = 5
	Stop  Operation = 6
	Poll  Operation = 7
)

type Effect uint16

const (
	Accepted      Effect = 1
	StopRequested Effect = 2
	Rejected      Effect = 3
)

var ErrProtocol = errors.New("invalid native receiver frame")
var ErrState = errors.New("native receiver session state is not verified")

type Header struct {
	Operation                 Operation
	Sequence, Session         uint64
	Nonce                     [16]byte
	Format                    pcm.Format
	FirstFrame                uint64
	Frames, PayloadBytes, RTP uint32
	SampleType, Clock         uint16
	PlayTimeNS                uint64
	Connection                uint32
}

func decode(b []byte) (Header, error) {
	if len(b) != HeaderBytes || string(b[:4]) != "SPSN" || binary.LittleEndian.Uint16(b[4:6]) != 1 || binary.LittleEndian.Uint16(b[84:86]) != 0 || binary.LittleEndian.Uint16(b[86:88]) != 0 || binary.LittleEndian.Uint64(b[88:96]) != 0 {
		return Header{}, ErrProtocol
	}
	h := Header{Operation: Operation(binary.LittleEndian.Uint16(b[6:8])), Sequence: binary.LittleEndian.Uint64(b[8:16]), Session: binary.LittleEndian.Uint64(b[16:24]),
		Format:     pcm.Format{Rate: binary.LittleEndian.Uint32(b[40:44]), Channels: binary.LittleEndian.Uint16(b[44:46]), Encoding: pcm.Encoding(binary.LittleEndian.Uint16(b[46:48]))},
		FirstFrame: binary.LittleEndian.Uint64(b[48:56]), Frames: binary.LittleEndian.Uint32(b[56:60]), PayloadBytes: binary.LittleEndian.Uint32(b[60:64]), RTP: binary.LittleEndian.Uint32(b[64:68]), SampleType: binary.LittleEndian.Uint16(b[68:70]), Clock: binary.LittleEndian.Uint16(b[70:72]), PlayTimeNS: binary.LittleEndian.Uint64(b[72:80]), Connection: binary.LittleEndian.Uint32(b[80:84])}
	copy(h.Nonce[:], b[24:40])
	if h.Sequence == 0 || h.Operation < Hello || h.Operation > Poll || h.Clock < 1 || h.Clock > 2 {
		return Header{}, ErrProtocol
	}
	if h.Operation == Hello {
		if h.Session != 0 || h.Connection != 0 || h.Format != (pcm.Format{}) || h.FirstFrame != 0 {
			return Header{}, ErrProtocol
		}
	} else if h.Session == 0 || h.Connection == 0 || h.Connection > math.MaxInt32 || h.Format.FrameBytes() == 0 {
		return Header{}, ErrProtocol
	}
	if h.Operation == Audio {
		if h.Frames == 0 || h.Frames > 4096 || h.PayloadBytes > MaxPayload || uint64(h.Frames)*uint64(h.Format.FrameBytes()) != uint64(h.PayloadBytes) || uint64(h.Frames) > math.MaxUint64-h.FirstFrame {
			return Header{}, ErrProtocol
		}
		if h.SampleType > 1 || (h.SampleType == 0 && (h.RTP != 0 || h.PlayTimeNS != 0)) || (h.SampleType == 1 && h.PlayTimeNS == 0) {
			return Header{}, ErrProtocol
		}
	} else if h.Frames != 0 || h.PayloadBytes != 0 || h.RTP != 0 || h.SampleType != 0 || h.PlayTimeNS != 0 {
		return Header{}, ErrProtocol
	}
	if (h.Operation == Open || h.Operation == Ready) && h.FirstFrame != 0 {
		return Header{}, ErrProtocol
	}
	return h, nil
}
func encode(h Header, magic string, effect Effect) []byte {
	b := make([]byte, HeaderBytes)
	copy(b, magic)
	binary.LittleEndian.PutUint16(b[4:6], 1)
	binary.LittleEndian.PutUint16(b[6:8], uint16(h.Operation))
	binary.LittleEndian.PutUint64(b[8:16], h.Sequence)
	binary.LittleEndian.PutUint64(b[16:24], h.Session)
	copy(b[24:40], h.Nonce[:])
	binary.LittleEndian.PutUint32(b[40:44], h.Format.Rate)
	binary.LittleEndian.PutUint16(b[44:46], h.Format.Channels)
	binary.LittleEndian.PutUint16(b[46:48], uint16(h.Format.Encoding))
	binary.LittleEndian.PutUint64(b[48:56], h.FirstFrame)
	binary.LittleEndian.PutUint32(b[56:60], h.Frames)
	binary.LittleEndian.PutUint32(b[60:64], h.PayloadBytes)
	binary.LittleEndian.PutUint32(b[64:68], h.RTP)
	binary.LittleEndian.PutUint16(b[68:70], h.SampleType)
	binary.LittleEndian.PutUint16(b[70:72], h.Clock)
	binary.LittleEndian.PutUint64(b[72:80], h.PlayTimeNS)
	binary.LittleEndian.PutUint32(b[80:84], h.Connection)
	binary.LittleEndian.PutUint16(b[84:86], uint16(effect))
	return b
}
