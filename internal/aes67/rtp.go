// Package aes67 implements RFC 3550 RTP packetization and AES67 uncompressed
// audio streaming (L16 / L24 PCM at 48 kHz).
package aes67

import (
	"encoding/binary"
	"errors"
	"fmt"
)

var (
	ErrShortPacket   = errors.New("packet is shorter than minimum RTP header (12 bytes)")
	ErrBadVersion    = errors.New("unsupported RTP version (expected version 2)")
	ErrTruncated     = errors.New("packet truncated before expected header or payload boundary")
	ErrBadPayload    = errors.New("invalid or misaligned payload data")
	ErrUnsupportedPT = errors.New("unsupported RTP payload type")
)

const (
	RTPVersion = 2
	MinHeader  = 12

	// Common dynamic payload type for AES67 L16 48kHz audio.
	PayloadTypeL16 = 96
	// Common dynamic payload type for AES67 L24 48kHz audio.
	PayloadTypeL24 = 97
)

// Header models the standard 12-byte RFC 3550 RTP header and optional extensions.
type Header struct {
	Version        uint8
	Padding        bool
	Extension      bool
	CSRCCount      uint8
	Marker         bool
	PayloadType    uint8
	SequenceNumber uint16
	Timestamp      uint32
	SSRC           uint32
	CSRCs          []uint32
	ExtensionID    uint16
	ExtensionData  []byte
}

// Packet represents a parsed RFC 3550 RTP packet.
type Packet struct {
	Header  Header
	Payload []byte
}

// ParseRTP decodes a raw UDP datagram into an RTP Packet.
func ParseRTP(data []byte) (*Packet, error) {
	if len(data) < MinHeader {
		return nil, ErrShortPacket
	}

	b0 := data[0]
	version := b0 >> 6
	if version != RTPVersion {
		return nil, fmt.Errorf("%w: got %d", ErrBadVersion, version)
	}

	padding := (b0 & 0x20) != 0
	extension := (b0 & 0x10) != 0
	csrcCount := b0 & 0x0F

	b1 := data[1]
	marker := (b1 & 0x80) != 0
	payloadType := b1 & 0x7F

	seq := binary.BigEndian.Uint16(data[2:4])
	ts := binary.BigEndian.Uint32(data[4:8])
	ssrc := binary.BigEndian.Uint32(data[8:12])

	offset := MinHeader
	csrcTotalBytes := int(csrcCount) * 4
	if len(data) < offset+csrcTotalBytes {
		return nil, ErrTruncated
	}

	var csrcs []uint32
	if csrcCount > 0 {
		csrcs = make([]uint32, csrcCount)
		for i := 0; i < int(csrcCount); i++ {
			csrcs[i] = binary.BigEndian.Uint32(data[offset : offset+4])
			offset += 4
		}
	}

	var extID uint16
	var extData []byte
	if extension {
		if len(data) < offset+4 {
			return nil, ErrTruncated
		}
		extID = binary.BigEndian.Uint16(data[offset : offset+2])
		extWords := int(binary.BigEndian.Uint16(data[offset+2 : offset+4]))
		offset += 4
		extBytes := extWords * 4
		if len(data) < offset+extBytes {
			return nil, ErrTruncated
		}
		extData = make([]byte, extBytes)
		copy(extData, data[offset:offset+extBytes])
		offset += extBytes
	}

	padLen := 0
	if padding {
		if len(data) <= offset {
			return nil, ErrTruncated
		}
		padLen = int(data[len(data)-1])
		if padLen == 0 || padLen > len(data)-offset {
			return nil, ErrBadPayload
		}
	}

	payloadLen := len(data) - offset - padLen
	if payloadLen < 0 {
		return nil, ErrTruncated
	}

	payload := make([]byte, payloadLen)
	copy(payload, data[offset:offset+payloadLen])

	return &Packet{
		Header: Header{
			Version:        version,
			Padding:        padding,
			Extension:      extension,
			CSRCCount:      csrcCount,
			Marker:         marker,
			PayloadType:    payloadType,
			SequenceNumber: seq,
			Timestamp:      ts,
			SSRC:           ssrc,
			CSRCs:          csrcs,
			ExtensionID:    extID,
			ExtensionData:  extData,
		},
		Payload: payload,
	}, nil
}

// Marshal serializes an RTP Packet into RFC 3550 wire bytes.
func (p *Packet) Marshal() ([]byte, error) {
	if p == nil {
		return nil, errors.New("nil packet")
	}

	csrcBytes := len(p.Header.CSRCs) * 4
	extBytes := 0
	if p.Header.Extension {
		extBytes = 4 + len(p.Header.ExtensionData)
	}
	totalLen := MinHeader + csrcBytes + extBytes + len(p.Payload)
	buf := make([]byte, totalLen)

	b0 := byte(RTPVersion << 6)
	if p.Header.Padding {
		b0 |= 0x20
	}
	if p.Header.Extension {
		b0 |= 0x10
	}
	b0 |= byte(len(p.Header.CSRCs) & 0x0F)
	buf[0] = b0

	b1 := p.Header.PayloadType & 0x7F
	if p.Header.Marker {
		b1 |= 0x80
	}
	buf[1] = b1

	binary.BigEndian.PutUint16(buf[2:4], p.Header.SequenceNumber)
	binary.BigEndian.PutUint32(buf[4:8], p.Header.Timestamp)
	binary.BigEndian.PutUint32(buf[8:12], p.Header.SSRC)

	offset := MinHeader
	for _, csrc := range p.Header.CSRCs {
		binary.BigEndian.PutUint32(buf[offset:offset+4], csrc)
		offset += 4
	}

	if p.Header.Extension {
		binary.BigEndian.PutUint16(buf[offset:offset+2], p.Header.ExtensionID)
		words := uint16(len(p.Header.ExtensionData) / 4)
		binary.BigEndian.PutUint16(buf[offset+2:offset+4], words)
		offset += 4
		copy(buf[offset:], p.Header.ExtensionData)
		offset += len(p.Header.ExtensionData)
	}

	copy(buf[offset:], p.Payload)
	return buf, nil
}

// DecodeL16 decodes big-endian network audio samples into host native int16 PCM.
// channels specifies the expected number of interleaved audio channels (e.g. 1 or 2).
func DecodeL16(payload []byte, channels int) ([]int16, error) {
	if channels < 1 || channels > 8 {
		return nil, ErrBadPayload
	}
	frameBytes := 2 * channels
	if len(payload)%frameBytes != 0 {
		return nil, fmt.Errorf("%w: payload length %d not divisible by frame size %d", ErrBadPayload, len(payload), frameBytes)
	}

	sampleCount := len(payload) / 2
	out := make([]int16, sampleCount)
	for i := 0; i < sampleCount; i++ {
		out[i] = int16(binary.BigEndian.Uint16(payload[2*i : 2*i+2]))
	}
	return out, nil
}

// DecodeL24 decodes 24-bit big-endian network audio samples into host native int16 PCM (MSB 16 bits).
func DecodeL24(payload []byte, channels int) ([]int16, error) {
	if channels < 1 || channels > 8 {
		return nil, ErrBadPayload
	}
	frameBytes := 3 * channels
	if len(payload)%frameBytes != 0 {
		return nil, fmt.Errorf("%w: payload length %d not divisible by 24-bit frame size %d", ErrBadPayload, len(payload), frameBytes)
	}

	sampleCount := len(payload) / 3
	out := make([]int16, sampleCount)
	for i := 0; i < sampleCount; i++ {
		idx := 3 * i
		// Big-endian 24-bit: MSB at idx, middle at idx+1, LSB at idx+2.
		// Retain MSB 16 bits for S16LE host consumption.
		val := int32(int8(payload[idx]))<<16 | int32(payload[idx+1])<<8 | int32(payload[idx+2])
		out[i] = int16(val >> 8)
	}
	return out, nil
}

// EncodeL16 encodes host native int16 PCM into big-endian network audio bytes.
func EncodeL16(samples []int16) []byte {
	out := make([]byte, len(samples)*2)
	for i, s := range samples {
		binary.BigEndian.PutUint16(out[2*i:2*i+2], uint16(s))
	}
	return out
}
