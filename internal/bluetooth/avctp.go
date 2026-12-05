package bluetooth

import (
	"encoding/binary"
	"sync"
)

const (
	avrcpProfileID uint16 = 0x110E

	avcRespNotImplemented byte = 0x08
	avcRespAccepted       byte = 0x09
	avcRespRejected       byte = 0x0A
	avcRespStable         byte = 0x0C
	avcRespChanged        byte = 0x0D
	avcRespInterim        byte = 0x0F

	avcOpVendorDependent byte = 0x00
	avcOpUnitInfo        byte = 0x30
	avcOpSubunitInfo     byte = 0x31
	avcOpPassThrough     byte = 0x7C

	avrcpPassVolUp   byte = 0x41
	avrcpPassVolDown byte = 0x42

	avrcpPDUGetCapabilities      byte = 0x10
	avrcpPDURegisterNotification byte = 0x31
	avrcpPDUSetAbsoluteVolume    byte = 0x50
	avrcpEventVolumeChanged      byte = 0x0D
)

// AVRCPVolumeToPercent converts an AVRCP 7-bit absolute volume (0..127) to 0..100%.
func AVRCPVolumeToPercent(v byte) int {
	return (int(v&0x7F)*100 + 63) / 127
}

// PercentToAVRCPVolume converts a 0..100% speaker volume to an AVRCP 7-bit volume (0..127).
func PercentToAVRCPVolume(pct int) byte {
	if pct <= 0 {
		return 0
	}
	if pct >= 100 {
		return 0x7F
	}
	return byte((pct*127 + 50) / 100)
}

func clampPercent(pct int) int {
	if pct < 0 {
		return 0
	}
	if pct > 100 {
		return 100
	}
	return pct
}

// AVCTPSession handles incoming AVCTP / AVRCP PDUs on L2CAP PSM 0x0017 so peers
// like Windows and Android complete AVRCP transport initialization and synchronize volume cleanly.
type AVCTPSession struct {
	mu               sync.Mutex
	volume           byte
	onVolume         func(pct int)
	volNotifyPending bool
	volNotifyTxLabel byte
	volNotifySubunit byte
}

// NewAVCTPSession creates an AVRCP responder initialized to 50% absolute volume.
func NewAVCTPSession() *AVCTPSession {
	return NewAVCTPSessionWithOptions(50, nil)
}

// NewAVCTPSessionWithOptions creates an AVRCP responder with initial speaker volume (0..100%)
// and an optional callback invoked when the remote peer changes volume.
func NewAVCTPSessionWithOptions(initialPct int, onVolume func(pct int)) *AVCTPSession {
	return &AVCTPSession{
		volume:           PercentToAVRCPVolume(clampPercent(initialPct)),
		onVolume:         onVolume,
		volNotifySubunit: 0x48,
	}
}

// HandlePDU processes one incoming AVCTP packet and returns the response packet, if any.
func (s *AVCTPSession) HandlePDU(pkt []byte) []byte {
	if len(pkt) < 3 {
		return nil
	}
	hdr := pkt[0]
	txLabel := (hdr >> 4) & 0x0F
	pktType := (hdr >> 2) & 0x03
	cr := (hdr >> 1) & 0x01 // 0 = Command, 1 = Response
	if pktType != 0 || cr != 0 {
		return nil
	}
	pid := binary.BigEndian.Uint16(pkt[1:3])
	if pid != avrcpProfileID {
		// IPID=1 (bit 0) + C/R=1 (bit 1) in single packet response header.
		return []byte{(hdr & 0xF0) | 0x03, pkt[1], pkt[2]}
	}
	avc := pkt[3:]
	if len(avc) < 3 {
		return nil
	}
	avcResp := s.handleAVC(txLabel, avc)
	if len(avcResp) == 0 {
		return nil
	}
	out := make([]byte, 3+len(avcResp))
	out[0] = (hdr & 0xF0) | 0x02 // Single packet, Response
	out[1] = pkt[1]
	out[2] = pkt[2]
	copy(out[3:], avcResp)
	return out
}

// NotifyVolume updates the AVRCP volume level and, if the peer has an active
// RegisterNotification(VOLUME_CHANGED), returns the AVCTP CHANGED response PDU.
func (s *AVCTPSession) NotifyVolume(pct int) []byte {
	pct = clampPercent(pct)
	target := PercentToAVRCPVolume(pct)

	s.mu.Lock()
	if AVRCPVolumeToPercent(s.volume) == pct {
		s.mu.Unlock()
		return nil
	}
	s.volume = target
	if !s.volNotifyPending {
		s.mu.Unlock()
		return nil
	}
	s.volNotifyPending = false
	txLabel := s.volNotifyTxLabel
	subunit := s.volNotifySubunit
	s.mu.Unlock()

	return []byte{
		(txLabel << 4) | 0x02,
		byte(avrcpProfileID >> 8),
		byte(avrcpProfileID & 0xFF),
		avcRespChanged,
		subunit,
		avcOpVendorDependent,
		0x00, 0x19, 0x58,
		avrcpPDURegisterNotification,
		0x00,
		0x00, 0x02,
		avrcpEventVolumeChanged,
		target,
	}
}

func (s *AVCTPSession) handleAVC(txLabel byte, avc []byte) []byte {
	subunit := avc[1]
	opcode := avc[2]
	body := avc[3:]

	reply := func(ctype byte, payload []byte) []byte {
		out := make([]byte, 3+len(payload))
		out[0] = ctype
		out[1] = subunit
		out[2] = opcode
		copy(out[3:], payload)
		return out
	}

	switch opcode {
	case avcOpUnitInfo, avcOpSubunitInfo:
		return reply(avcRespStable, []byte{0x07, 0x48, 0xFF, 0xFF, 0xFF})

	case avcOpPassThrough:
		if len(body) >= 1 && (body[0]&0x80) == 0 {
			opID := body[0] & 0x7F
			if opID == avrcpPassVolUp || opID == avrcpPassVolDown {
				s.mu.Lock()
				nextPct := AVRCPVolumeToPercent(s.volume)
				if opID == avrcpPassVolUp {
					nextPct = clampPercent(nextPct + 5)
				} else {
					nextPct = clampPercent(nextPct - 5)
				}
				s.volume = PercentToAVRCPVolume(nextPct)
				cb := s.onVolume
				s.mu.Unlock()
				if cb != nil {
					cb(nextPct)
				}
			}
		}
		return reply(avcRespAccepted, body)

	case avcOpVendorDependent:
		// Body: CompanyID(3B = 0x00,0x19,0x58) + PDU_ID(1B) + PktType(1B) + ParamLen(2B) + Params
		if len(body) < 7 {
			return reply(avcRespNotImplemented, body)
		}
		if body[0] != 0x00 || body[1] != 0x19 || body[2] != 0x58 {
			return reply(avcRespNotImplemented, body)
		}
		pduID := body[3]
		paramLen := int(binary.BigEndian.Uint16(body[5:7]))
		if len(body) < 7+paramLen {
			return reply(avcRespRejected, body[:7])
		}
		params := body[7 : 7+paramLen]
		vendorReply := func(ctype byte, respParams []byte) []byte {
			payload := make([]byte, 7+len(respParams))
			copy(payload[0:3], body[0:3])
			payload[3] = pduID
			payload[4] = 0x00 // Single packet
			binary.BigEndian.PutUint16(payload[5:7], uint16(len(respParams)))
			copy(payload[7:], respParams)
			return reply(ctype, payload)
		}

		switch pduID {
		case avrcpPDUGetCapabilities:
			if len(params) < 1 {
				return vendorReply(avcRespRejected, []byte{0x01})
			}
			switch params[0] {
			case 0x02: // COMPANY_ID
				return vendorReply(avcRespStable, []byte{0x02, 0x01, 0x00, 0x19, 0x58})
			case 0x03: // EVENTS_SUPPORTED
				return vendorReply(avcRespStable, []byte{0x03, 0x01, avrcpEventVolumeChanged})
			default:
				return vendorReply(avcRespRejected, []byte{0x01})
			}

		case avrcpPDURegisterNotification:
			if len(params) >= 1 && params[0] == avrcpEventVolumeChanged {
				s.mu.Lock()
				s.volNotifyPending = true
				s.volNotifyTxLabel = txLabel
				s.volNotifySubunit = subunit
				vol := s.volume
				s.mu.Unlock()
				return vendorReply(avcRespInterim, []byte{avrcpEventVolumeChanged, vol})
			}
			return reply(avcRespNotImplemented, body)

		case avrcpPDUSetAbsoluteVolume:
			if len(params) < 1 {
				return vendorReply(avcRespRejected, []byte{0x01})
			}
			vol := params[0] & 0x7F
			s.mu.Lock()
			s.volume = vol
			cb := s.onVolume
			s.mu.Unlock()
			if cb != nil {
				cb(AVRCPVolumeToPercent(vol))
			}
			return vendorReply(avcRespAccepted, []byte{vol})

		default:
			return reply(avcRespNotImplemented, body)
		}

	default:
		return reply(avcRespNotImplemented, body)
	}
}
