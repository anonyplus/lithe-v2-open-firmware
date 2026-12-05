package indicator

import (
	"encoding/binary"
	"errors"
	"fmt"
	"time"
)

const (
	// LEDCommandID is the Mailbox 0x0070 binary command ID for LED override control.
	LEDCommandID byte = 0x30

	SubCapability byte = 0x01
	SubSet        byte = 0x02
	SubRelease    byte = 0x03
	SubRead       byte = 0x04

	ProtocolVersion byte = 0x01
)

var (
	ErrMalformedReply = errors.New("malformed LED protocol reply")
	ErrRejected       = errors.New("LED override rejected by MCU")
)

type SetReply struct {
	Accepted  bool
	Sequence  uint16
	Remaining time.Duration
}

type ReadReply struct {
	OverrideActive bool
	Levels         Levels
	Remaining      time.Duration
}

func EncodeCapabilityRequest() []byte {
	return []byte{0x00, 0x03, 0x00, LEDCommandID, SubCapability}
}

func DecodeCapabilityReply(payload []byte) (Capability, error) {
	if len(payload) != 10 || payload[0] != 0x00 || payload[1] != 0x08 ||
		payload[2] != 0x00 || payload[3] != LEDCommandID || payload[4] != SubCapability {
		return Capability{}, ErrMalformedReply
	}
	ver := payload[5]
	channels := int(payload[6])
	maxLevel := payload[7]
	maxLease := time.Duration(binary.BigEndian.Uint16(payload[8:10])) * time.Millisecond
	if ver != ProtocolVersion || channels != 3 || maxLevel == 0 || maxLevel > MaxLevel || maxLease < MinLease {
		return Capability{}, ErrMalformedReply
	}
	return Capability{
		Version:  fmt.Sprintf("v%d", ver),
		Channels: channels,
		MaxLevel: maxLevel,
		MaxLease: maxLease,
	}, nil
}

func EncodeSetRequest(o Override) ([]byte, error) {
	if err := o.Validate(); err != nil {
		return nil, err
	}
	leaseMS := uint16(o.Lease / time.Millisecond)
	b := make([]byte, 13)
	b[0] = 0x00
	b[1] = 0x0B
	b[2] = 0x00
	b[3] = LEDCommandID
	b[4] = SubSet
	b[5] = ProtocolVersion
	binary.BigEndian.PutUint16(b[6:8], o.Sequence)
	binary.BigEndian.PutUint16(b[8:10], leaseMS)
	b[10] = o.Levels[0]
	b[11] = o.Levels[1]
	b[12] = o.Levels[2]
	return b, nil
}

func DecodeSetReply(payload []byte, expectedSeq uint16) (SetReply, error) {
	if len(payload) != 10 || payload[0] != 0x00 || payload[1] != 0x08 ||
		payload[2] != 0x00 || payload[3] != LEDCommandID || payload[4] != SubSet {
		return SetReply{}, ErrMalformedReply
	}
	seq := binary.BigEndian.Uint16(payload[6:8])
	if seq != expectedSeq {
		return SetReply{}, ErrMalformedReply
	}
	rem := time.Duration(binary.BigEndian.Uint16(payload[8:10])) * time.Millisecond
	return SetReply{
		Accepted:  payload[5] == 1,
		Sequence:  seq,
		Remaining: rem,
	}, nil
}

func EncodeReleaseRequest(seq uint16) []byte {
	b := make([]byte, 7)
	b[0] = 0x00
	b[1] = 0x05
	b[2] = 0x00
	b[3] = LEDCommandID
	b[4] = SubRelease
	binary.BigEndian.PutUint16(b[5:7], seq)
	return b
}

func DecodeReleaseReply(payload []byte, expectedSeq uint16) error {
	if len(payload) != 8 || payload[0] != 0x00 || payload[1] != 0x06 ||
		payload[2] != 0x00 || payload[3] != LEDCommandID || payload[4] != SubRelease {
		return ErrMalformedReply
	}
	if payload[5] != 1 || binary.BigEndian.Uint16(payload[6:8]) != expectedSeq {
		return ErrMalformedReply
	}
	return nil
}

func EncodeReadRequest() []byte {
	return []byte{0x00, 0x03, 0x00, LEDCommandID, SubRead}
}

func DecodeReadReply(payload []byte) (ReadReply, error) {
	if len(payload) != 11 || payload[0] != 0x00 || payload[1] != 0x09 ||
		payload[2] != 0x00 || payload[3] != LEDCommandID || payload[4] != SubRead {
		return ReadReply{}, ErrMalformedReply
	}
	return ReadReply{
		OverrideActive: payload[5] == 1,
		Levels:         Levels{payload[6], payload[7], payload[8]},
		Remaining:      time.Duration(binary.BigEndian.Uint16(payload[9:11])) * time.Millisecond,
	}, nil
}
