package bluetooth

import (
	"encoding/binary"
	"fmt"
	"os"
)

const (
	l2capCIDSignaling uint16 = 0x0001
	l2capMinDynCID    uint16 = 0x0040

	l2capCodeCmdReject  byte = 0x01
	l2capCodeConnReq    byte = 0x02
	l2capCodeConnRsp    byte = 0x03
	l2capCodeConfigReq  byte = 0x04
	l2capCodeConfigRsp  byte = 0x05
	l2capCodeDisconnReq byte = 0x06
	l2capCodeDisconnRsp byte = 0x07
	l2capCodeEchoReq    byte = 0x08
	l2capCodeEchoRsp    byte = 0x09
	l2capCodeInfoReq    byte = 0x0A
	l2capCodeInfoRsp    byte = 0x0B

	psmSDP   uint16 = 0x0001
	psmAVCTP uint16 = 0x0017
	psmAVDTP uint16 = 0x0019
)

type l2capChannelKind uint8

const (
	l2capChanSDP l2capChannelKind = iota + 1
	l2capChanAVCTP
	l2capChanAVDTPSig
	l2capChanAVDTPMedia
)

func (k l2capChannelKind) String() string {
	switch k {
	case l2capChanSDP:
		return "SDP"
	case l2capChanAVCTP:
		return "AVCTP"
	case l2capChanAVDTPSig:
		return "AVDTP-Sig"
	case l2capChanAVDTPMedia:
		return "AVDTP-Media"
	default:
		return fmt.Sprintf("unknown(%d)", k)
	}
}

type l2capChannel struct {
	localCID         uint16
	remoteCID        uint16
	psm              uint16
	kind             l2capChannelKind
	localMTU         uint16
	remoteConfigDone bool
	localConfigDone  bool
}

func buildL2CAPSignaling(code, id byte, payload []byte) []byte {
	out := make([]byte, 4+len(payload))
	out[0] = code
	out[1] = id
	binary.LittleEndian.PutUint16(out[2:4], uint16(len(payload)))
	copy(out[4:], payload)
	return out
}

func l2capConfigMTU(mtu uint16) []byte {
	return []byte{0x01, 0x02, byte(mtu), byte(mtu >> 8)}
}

func l2capRequestsNonBasicMode(opts []byte) bool {
	for i := 0; i+2 <= len(opts); {
		optType := opts[i] & 0x7F
		optLen := int(opts[i+1])
		if i+2+optLen > len(opts) {
			return false
		}
		if optType == 0x04 && optLen >= 1 && opts[i+2] != 0x00 {
			return true
		}
		i += 2 + optLen
	}
	return false
}

func (s *UserStack) sendL2CAPSig(handle uint16, code, id byte, payload []byte) {
	s.queueL2CAPPDU(handle, l2capCIDSignaling, buildL2CAPSignaling(code, id, payload))
}

func (s *UserStack) handleL2CAPPDU(conn *userACLConn, cid uint16, payload []byte) {
	if cid == l2capCIDSignaling {
		s.handleL2CAPSignaling(conn, payload)
		return
	}
	ch := conn.channels[cid]
	if ch == nil {
		return
	}
	switch ch.kind {
	case l2capChanSDP:
		resp := HandleSDPPDU(payload)
		if len(resp) > 0 {
			s.queueL2CAPPDU(conn.handle, ch.remoteCID, resp)
		}

	case l2capChanAVCTP:
		resp := conn.avctp.HandlePDU(payload)
		if len(resp) > 0 {
			s.queueL2CAPPDU(conn.handle, ch.remoteCID, resp)
		}

	case l2capChanAVDTPSig:
		if len(payload) >= 2 && (payload[0]&0x03) == avdtpMsgCommand {
			fmt.Fprintf(os.Stderr, "bt avdtp: sig=0x%02x from %s (%dB)\n", payload[1]&0x3F, formatBDAddr(conn.addr), len(payload))
		}
		resp := conn.avdtp.HandleSignaling(payload)
		if len(resp) > 0 {
			s.queueL2CAPPDU(conn.handle, ch.remoteCID, resp)
		}

	case l2capChanAVDTPMedia:
		conn.enqueueMedia(payload)
	}
}

func (s *UserStack) handleL2CAPSignaling(conn *userACLConn, payload []byte) {
	for off := 0; off+4 <= len(payload); {
		code := payload[off]
		id := payload[off+1]
		cmdLen := int(binary.LittleEndian.Uint16(payload[off+2 : off+4]))
		off += 4
		if off+cmdLen > len(payload) {
			return
		}
		body := payload[off : off+cmdLen]
		off += cmdLen

		switch code {
		case l2capCodeInfoReq:
			if len(body) < 2 {
				continue
			}
			infoType := binary.LittleEndian.Uint16(body[0:2])
			switch infoType {
			case 0x0002: // Extended Features: Fixed Channels (0x80) only
				s.sendL2CAPSig(conn.handle, l2capCodeInfoRsp, id, []byte{
					0x02, 0x00, 0x00, 0x00,
					0x80, 0x00, 0x00, 0x00,
				})
			case 0x0003: // Fixed Channels: L2CAP Signaling (0x0001 -> bit 1)
				s.sendL2CAPSig(conn.handle, l2capCodeInfoRsp, id, []byte{
					0x03, 0x00, 0x00, 0x00,
					0x02, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00,
				})
			default:
				s.sendL2CAPSig(conn.handle, l2capCodeInfoRsp, id, []byte{
					body[0], body[1], 0x01, 0x00, // Not Supported
				})
			}

		case l2capCodeConnReq:
			if len(body) < 4 {
				continue
			}
			psm := binary.LittleEndian.Uint16(body[0:2])
			scid := binary.LittleEndian.Uint16(body[2:4])
			kind, mtu, rejectRes := conn.classifyPSM(psm)
			if rejectRes != 0 {
				var rsp [8]byte
				binary.LittleEndian.PutUint16(rsp[2:4], scid)
				binary.LittleEndian.PutUint16(rsp[4:6], rejectRes)
				s.sendL2CAPSig(conn.handle, l2capCodeConnRsp, id, rsp[:])
				fmt.Fprintf(os.Stderr, "bt l2cap: rejected CONN_REQ %s psm=0x%04x scid=0x%04x res=0x%04x\n",
					formatBDAddr(conn.addr), psm, scid, rejectRes)
				continue
			}
			dcid := conn.allocCID()
			ch := &l2capChannel{
				localCID:  dcid,
				remoteCID: scid,
				psm:       psm,
				kind:      kind,
				localMTU:  mtu,
			}
			conn.channels[dcid] = ch
			var rsp [8]byte
			binary.LittleEndian.PutUint16(rsp[0:2], dcid)
			binary.LittleEndian.PutUint16(rsp[2:4], scid)
			s.sendL2CAPSig(conn.handle, l2capCodeConnRsp, id, rsp[:])

			cfgReq := make([]byte, 4+4)
			binary.LittleEndian.PutUint16(cfgReq[0:2], scid)
			copy(cfgReq[4:], l2capConfigMTU(mtu))
			s.sendL2CAPSig(conn.handle, l2capCodeConfigReq, conn.allocSigID(), cfgReq)
			fmt.Fprintf(os.Stderr, "bt l2cap: %s channel opened by %s dcid=0x%04x scid=0x%04x\n",
				kind, formatBDAddr(conn.addr), dcid, scid)

		case l2capCodeConfigReq:
			if len(body) < 4 {
				continue
			}
			dcid := binary.LittleEndian.Uint16(body[0:2])
			flags := binary.LittleEndian.Uint16(body[2:4])
			opts := body[4:]
			ch := conn.channels[dcid]
			if ch == nil {
				var rej [6]byte
				binary.LittleEndian.PutUint16(rej[0:2], 0x0002) // Invalid CID
				binary.LittleEndian.PutUint16(rej[2:4], dcid)
				s.sendL2CAPSig(conn.handle, l2capCodeCmdReject, id, rej[:])
				continue
			}
			if l2capRequestsNonBasicMode(opts) {
				// Counter-propose Basic L2CAP Mode (mode=0) just like stock Bluedroid.
				var rsp [17]byte
				binary.LittleEndian.PutUint16(rsp[0:2], ch.remoteCID)
				binary.LittleEndian.PutUint16(rsp[2:4], flags&0x0001)
				binary.LittleEndian.PutUint16(rsp[4:6], 0x0001) // Unacceptable Parameters
				rsp[6] = 0x04
				rsp[7] = 0x09
				s.sendL2CAPSig(conn.handle, l2capCodeConfigRsp, id, rsp[:])
				continue
			}
			var rsp [6]byte
			binary.LittleEndian.PutUint16(rsp[0:2], ch.remoteCID)
			binary.LittleEndian.PutUint16(rsp[2:4], flags&0x0001)
			s.sendL2CAPSig(conn.handle, l2capCodeConfigRsp, id, rsp[:])
			if (flags & 0x0001) == 0 {
				ch.remoteConfigDone = true
			}

		case l2capCodeConfigRsp:
			if len(body) < 6 {
				continue
			}
			scid := binary.LittleEndian.Uint16(body[0:2])
			flags := binary.LittleEndian.Uint16(body[2:4])
			result := binary.LittleEndian.Uint16(body[4:6])
			ch := conn.channels[scid]
			if ch == nil {
				continue
			}
			switch result {
			case 0x0000:
				if (flags & 0x0001) == 0 {
					ch.localConfigDone = true
				}
			case 0x0001: // Peer counter-proposed configuration parameters.
				var retryOpts []byte
				if len(body) >= 10 && body[6] == 0x01 && body[7] == 0x02 {
					retryOpts = body[6:10]
				}
				cfgReq := make([]byte, 4+len(retryOpts))
				binary.LittleEndian.PutUint16(cfgReq[0:2], ch.remoteCID)
				copy(cfgReq[4:], retryOpts)
				s.sendL2CAPSig(conn.handle, l2capCodeConfigReq, conn.allocSigID(), cfgReq)
			}

		case l2capCodeDisconnReq:
			if len(body) < 4 {
				continue
			}
			dcid := binary.LittleEndian.Uint16(body[0:2])
			scid := binary.LittleEndian.Uint16(body[2:4])
			s.sendL2CAPSig(conn.handle, l2capCodeDisconnRsp, id, body[:4])
			if ch := conn.channels[dcid]; ch != nil {
				delete(conn.channels, dcid)
				fmt.Fprintf(os.Stderr, "bt l2cap: %s channel closed by %s dcid=0x%04x\n",
					ch.kind, formatBDAddr(conn.addr), dcid)
				if ch.kind == l2capChanAVDTPMedia || ch.kind == l2capChanAVDTPSig {
					conn.avdtp.endStream()
				}
			}
			_ = scid

		case l2capCodeDisconnRsp:

		case l2capCodeEchoReq:
			s.sendL2CAPSig(conn.handle, l2capCodeEchoRsp, id, body)

		case l2capCodeCmdReject:

		default:
			s.sendL2CAPSig(conn.handle, l2capCodeCmdReject, id, []byte{0x00, 0x00})
		}
	}
}
