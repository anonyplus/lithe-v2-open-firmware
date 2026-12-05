package legacy

import (
	"encoding/binary"
	"errors"
	"fmt"
)

const (
	OuterHeaderBytes             = 10
	OuterRemoteID         uint16 = 0xAAAA
	OuterKindResponse     byte   = 1
	OuterKindCommand      byte   = 2
	OuterSettingsMailbox  uint16 = 112
	OuterMaxPayload              = 512
	OuterMaxBuffer               = 4096
	crc16XMODEMPolynomial uint16 = 0x1021
)

// OuterFrame represents one decoded 10-byte big-endian UART/LUCI envelope
// (`>HBHBHH`) whose CRC-16/XMODEM digest has been verified against its header
// and payload.
type OuterFrame struct {
	RemoteID uint16
	Kind     byte
	Mailbox  uint16
	Status   byte
	CRC      uint16
	Payload  []byte
}

// CRC16XMODEM computes the CRC-16/XMODEM digest (polynomial 0x1021, initial
// value 0x0000, no reflection, no final XOR), matching Python's
// binascii.crc_hqx(data, 0) used on the V2 outer UART/LUCI link.
func CRC16XMODEM(data []byte) uint16 {
	return updateCRC16XMODEM(0, data)
}

func updateCRC16XMODEM(crc uint16, data []byte) uint16 {
	for _, b := range data {
		crc ^= uint16(b) << 8
		for range 8 {
			if crc&0x8000 != 0 {
				crc = (crc << 1) ^ crc16XMODEMPolynomial
			} else {
				crc <<= 1
			}
		}
	}
	return crc
}

func outerPacketCRC(headerPrefix6, lengthField2, payload []byte) uint16 {
	crc := updateCRC16XMODEM(0, headerPrefix6)
	crc = updateCRC16XMODEM(crc, lengthField2)
	return updateCRC16XMODEM(crc, payload)
}

func validInnerSettingsPayload(inner []byte) bool {
	if len(inner) == 5 && inner[0] == 0 && inner[1] == 3 {
		for _, f := range fields {
			if inner[3] == f.Command && inner[4] == f.Getter && inner[2] == f.Command+f.Getter {
				return true
			}
		}
		return false
	}
	if len(inner) == 6 && inner[0] == 0 && inner[1] == 4 {
		for name, f := range fields {
			if inner[3] == f.Command && inner[4] == f.Setter {
				if _, err := Decode(name, inner[5]); err == nil && inner[2] == f.Command+f.Setter+inner[5] {
					return true
				}
				return false
			}
			if inner[3] == f.Command && inner[4] == f.Getter && inner[2] == 0 {
				if _, err := Decode(name, inner[5]); err == nil {
					return true
				}
				return false
			}
		}
	}
	return false
}

// WrapMailbox112 wraps an allowlisted inner 5-byte getter or 6-byte
// setter/readback frame in the 10-byte outer UART envelope for Mailbox 112
// (`0x0070`) with a verified CRC-16/XMODEM digest. Handshake (`0xAAAA`), reset,
// and non-settings payloads are refused.
func WrapMailbox112(kind, status byte, inner []byte) ([]byte, error) {
	if kind != OuterKindResponse && kind != OuterKindCommand {
		return nil, errors.New("unsupported outer frame kind")
	}
	if status > 1 {
		return nil, errors.New("unsupported outer frame status")
	}
	if !validInnerSettingsPayload(inner) {
		return nil, errors.New("payload is not an allowlisted V2 inner settings frame")
	}
	out := make([]byte, OuterHeaderBytes+len(inner))
	binary.BigEndian.PutUint16(out[0:2], OuterRemoteID)
	out[2] = kind
	binary.BigEndian.PutUint16(out[3:5], OuterSettingsMailbox)
	out[5] = status
	binary.BigEndian.PutUint16(out[8:10], uint16(len(inner)))
	copy(out[10:], inner)
	crc := outerPacketCRC(out[0:6], out[8:10], inner)
	binary.BigEndian.PutUint16(out[6:8], crc)
	return out, nil
}

// OuterGetter encodes an allowlisted 5-byte inner getter inside the 10-byte
// Mailbox 112 outer UART envelope (15 bytes total).
func OuterGetter(name string) ([]byte, error) {
	inner, err := Getter(name)
	if err != nil {
		return nil, err
	}
	return WrapMailbox112(OuterKindCommand, 0, inner)
}

// OuterSetter encodes an allowlisted 6-byte inner setter inside the 10-byte
// Mailbox 112 outer UART envelope (16 bytes total).
func OuterSetter(name string, value int) ([]byte, error) {
	inner, err := Setter(name, value)
	if err != nil {
		return nil, err
	}
	return WrapMailbox112(OuterKindCommand, 0, inner)
}

// ParseOuterReadback validates an outer Mailbox 112 frame and decodes its inner
// 6-byte getter readback for name. Request echoes, wrong mailboxes, and wrong
// fields fail closed.
func ParseOuterReadback(name string, frame OuterFrame) (int, error) {
	if frame.RemoteID != OuterRemoteID || frame.Mailbox != OuterSettingsMailbox || frame.Status > 1 {
		return 0, errors.New("not a Mailbox 112 settings readback envelope")
	}
	if frame.Kind != OuterKindResponse && frame.Kind != OuterKindCommand {
		return 0, errors.New("unsupported outer frame kind")
	}
	return ParseReadback(name, frame.Payload)
}

// OuterDecoder is a bounded stream decoder for 10-byte big-endian outer UART
// envelopes (`>HBHBHH`) with CRC-16/XMODEM verification. Like Decoder, it
// rejects malformed headers or CRC mismatches immediately rather than scanning
// ahead past corruption.
type OuterDecoder struct {
	buffer        []byte
	stockMCUReply bool
}

func (d *OuterDecoder) Reset()       { d.buffer = nil }
func (d *OuterDecoder) Pending() int { return len(d.buffer) }

func (d *OuterDecoder) Feed(data []byte) ([]OuterFrame, error) {
	if len(data) > OuterMaxBuffer || len(d.buffer)+len(data) > OuterMaxBuffer {
		d.Reset()
		return nil, errors.New("outer response budget exceeded")
	}
	d.buffer = append(d.buffer, data...)
	var frames []OuterFrame
	for len(d.buffer) >= OuterHeaderBytes {
		remoteID := binary.BigEndian.Uint16(d.buffer[0:2])
		kind := d.buffer[2]
		mailbox := binary.BigEndian.Uint16(d.buffer[3:5])
		status := d.buffer[5]
		crc := binary.BigEndian.Uint16(d.buffer[6:8])
		length := int(binary.BigEndian.Uint16(d.buffer[8:10]))
		if remoteID != OuterRemoteID {
			d.Reset()
			return nil, fmt.Errorf("invalid outer remote ID 0x%04x", remoteID)
		}
		if length < 5 || length > OuterMaxPayload {
			d.Reset()
			return nil, fmt.Errorf("invalid outer payload length %d", length)
		}
		total := OuterHeaderBytes + length
		if len(d.buffer) < total {
			break
		}
		payload := d.buffer[OuterHeaderBytes:total]
		if d.stockMCUReply {
			// The archived MCU emits kind 2, status 0 and zero CRC for
			// settings readbacks. Select this profile before reading any bytes.
			if kind != OuterKindCommand || mailbox != OuterSettingsMailbox || status != 0 ||
				crc != 0 || length != 6 || payload[2] != 0 {
				d.Reset()
				return nil, errors.New("invalid stock MCU settings envelope")
			}
		} else if crc != outerPacketCRC(d.buffer[0:6], d.buffer[8:10], payload) {
			d.Reset()
			return nil, errors.New("outer UART CRC-16/XMODEM mismatch")
		}
		frames = append(frames, OuterFrame{
			RemoteID: remoteID,
			Kind:     kind,
			Mailbox:  mailbox,
			Status:   status,
			CRC:      crc,
			Payload:  append([]byte(nil), payload...),
		})
		d.buffer = d.buffer[total:]
	}
	return frames, nil
}
