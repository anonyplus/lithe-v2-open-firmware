package bluetooth

import (
	"bytes"
	"encoding/binary"
	"path/filepath"
	"sync"
	"testing"
	"time"
)

type recordingTransport struct {
	mu   sync.Mutex
	pkts [][]byte
}

func (r *recordingTransport) WritePacket(pkt []byte) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.pkts = append(r.pkts, append([]byte(nil), pkt...))
	return nil
}

func (r *recordingTransport) drain() [][]byte {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := r.pkts
	r.pkts = nil
	return out
}

func makeACLStartPkt(handle, cid uint16, payload []byte) []byte {
	pkt := make([]byte, 5+4+len(payload))
	pkt[0] = hciPacketACL
	binary.LittleEndian.PutUint16(pkt[1:3], (handle&0x0FFF)|0x2000)
	binary.LittleEndian.PutUint16(pkt[3:5], uint16(4+len(payload)))
	binary.LittleEndian.PutUint16(pkt[5:7], uint16(len(payload)))
	binary.LittleEndian.PutUint16(pkt[7:9], cid)
	copy(pkt[9:], payload)
	return pkt
}

func reassembleACLPackets(pkts [][]byte, cidFilter uint16) [][]byte {
	type rxState struct {
		need int
		cid  uint16
		buf  []byte
	}
	byHandle := make(map[uint16]*rxState)
	var out [][]byte
	for _, pkt := range pkts {
		if len(pkt) < 5 || pkt[0] != hciPacketACL {
			continue
		}
		hdr := binary.LittleEndian.Uint16(pkt[1:3])
		handle := hdr & 0x0FFF
		pb := (hdr >> 12) & 0x03
		aclLen := int(binary.LittleEndian.Uint16(pkt[3:5]))
		data := pkt[5 : 5+aclLen]
		st := byHandle[handle]
		if st == nil {
			st = &rxState{}
			byHandle[handle] = st
		}
		if pb == 0x02 {
			st.need = int(binary.LittleEndian.Uint16(data[0:2]))
			st.cid = binary.LittleEndian.Uint16(data[2:4])
			st.buf = append(st.buf[:0], data[4:]...)
		} else if pb == 0x01 {
			st.buf = append(st.buf, data...)
		}
		if len(st.buf) >= st.need && st.need >= 0 {
			if st.cid == cidFilter || cidFilter == 0 {
				out = append(out, append([]byte(nil), st.buf[:st.need]...))
			}
			st.need = 0
			st.buf = st.buf[:0]
		}
	}
	return out
}

func TestUserHCICommandBuilders(t *testing.T) {
	sc := BuildWriteSecureConnectionsHostSupport(true)
	if !bytes.Equal(sc, []byte{0x01, 0x7A, 0x0C, 0x01, 0x01}) {
		t.Fatalf("unexpected 0x0C7A packet: %x", sc)
	}

	hb := BuildHostBufferSize(1691, 255, 20, 10)
	if !bytes.Equal(hb, []byte{0x01, 0x33, 0x0C, 0x07, 0x9B, 0x06, 0xFF, 0x14, 0x00, 0x0A, 0x00}) {
		t.Fatalf("unexpected 0x0C33 packet: %x", hb)
	}

	rbs := BuildReadBufferSize()
	if !bytes.Equal(rbs, []byte{0x01, 0x05, 0x10, 0x00}) {
		t.Fatalf("unexpected 0x1005 packet: %x", rbs)
	}

	addr := [6]byte{0x65, 0x2A, 0x9C, 0x04, 0x3B, 0xD4}
	acc := BuildAcceptConnectionRequest(addr, 0x01)
	if len(acc) != 11 || acc[1] != 0x09 || acc[2] != 0x04 || acc[10] != 0x01 {
		t.Fatalf("unexpected 0x0409 packet: %x", acc)
	}

	pktType := BuildChangeConnectionPacketType(0x0001, 0xCC18)
	if !bytes.Equal(pktType, []byte{0x01, 0x0F, 0x04, 0x04, 0x01, 0x00, 0x18, 0xCC}) {
		t.Fatalf("unexpected 0x040F packet: %x", pktType)
	}

	eir := BuildWriteExtendedInquiryResponse("Living Room 01", []uint16{0x110B, 0x110C, 0x110E, 0x1200})
	if len(eir) != 245 || eir[1] != 0x52 || eir[2] != 0x0C || eir[3] != 241 || eir[4] != 1 {
		t.Fatalf("unexpected EIR header: len=%d head=%x", len(eir), eir[:6])
	}
	if eir[5] != byte(1+len("Living Room 01")) || eir[6] != 0x09 {
		t.Fatalf("unexpected EIR name AD header: %x", eir[5:7])
	}
	if string(eir[7:7+len("Living Room 01")]) != "Living Room 01" {
		t.Fatalf("unexpected EIR name value")
	}
	uOff := 7 + len("Living Room 01")
	wantUUIDs := []byte{9, 0x03, 0x0B, 0x11, 0x0C, 0x11, 0x0E, 0x11, 0x00, 0x12}
	if !bytes.Equal(eir[uOff:uOff+len(wantUUIDs)], wantUUIDs) {
		t.Fatalf("unexpected EIR UUID list: got %x want %x", eir[uOff:uOff+len(wantUUIDs)], wantUUIDs)
	}
}

func TestUserStackRunInitNegotiatesSCAndBuffers(t *testing.T) {
	tx := &recordingTransport{}
	stack := NewUserStack(tx, UserStackConfig{
		Name:         "Living Room 01",
		Discoverable: true,
	})

	err := stack.RunInit(func(_ time.Duration) ([]byte, error) {
		sent := tx.drain()
		if len(sent) == 0 {
			return nil, nil
		}
		last := sent[len(sent)-1]
		op := binary.LittleEndian.Uint16(last[1:3])
		if op == opcodeReadBufferSize {
			// Simulate SD8887 Read_Buffer_Size response: aclMTU=1021 (0x03FD), scoLen=120, aclPkts=7, scoPkts=6.
			return []byte{0x04, 0x0E, 11, 1, 0x05, 0x10, 0x00, 0xFD, 0x03, 120, 7, 0, 6, 0}, nil
		}
		return []byte{0x04, 0x0E, 4, 1, last[1], last[2], 0x00}, nil
	})
	if err != nil {
		t.Fatalf("RunInit failed: %v", err)
	}
	mtu, pkts := stack.ACLLimits()
	if mtu != 1021 || pkts != 7 {
		t.Fatalf("ACLLimits = (%d, %d), want (1021, 7)", mtu, pkts)
	}

	var saw0C7A, sawEIR, sawScan3 bool
	for _, step := range stack.InitSteps() {
		op := binary.LittleEndian.Uint16(step.Packet[1:3])
		if op == opcodeWriteSecureConnHostSupport && step.Packet[4] == 0x01 {
			saw0C7A = true
		}
		if op == opcodeWriteEIR && bytes.Contains(step.Packet, []byte("Living Room 01")) {
			sawEIR = true
		}
		if op == opcodeWriteScanEnable && step.Packet[4] == 0x03 {
			sawScan3 = true
		}
	}
	if !saw0C7A || !sawEIR || !sawScan3 {
		t.Fatalf("missing required init step: sc=%t eir=%t scan=%t", saw0C7A, sawEIR, sawScan3)
	}
}

func TestUserStackRunInitWarmSkipsHCIReset(t *testing.T) {
	tx := &recordingTransport{}
	stack := NewUserStack(tx, UserStackConfig{
		Name:         "Living Room 01",
		Discoverable: false,
	})

	warmSteps := stack.InitStepsWarm()
	var sawReset, sawReadBuf, sawEventMask, sawLocalName, sawScan bool
	for _, step := range warmSteps {
		switch step.Opcode {
		case opcodeReset:
			sawReset = true
		case opcodeReadBufferSize:
			sawReadBuf = true
		case opcodeSetEventMask:
			sawEventMask = true
		case opcodeWriteLocalName:
			sawLocalName = true
		case opcodeWriteScanEnable:
			sawScan = true
		}
	}
	if sawReset {
		t.Fatal("InitStepsWarm must omit opcodeReset (HCI_Reset)")
	}
	if !sawReadBuf || !sawEventMask || !sawLocalName || !sawScan {
		t.Fatalf("InitStepsWarm missing expected steps: buf=%t mask=%t name=%t scan=%t",
			sawReadBuf, sawEventMask, sawLocalName, sawScan)
	}

	err := stack.RunInitWarm(func(_ time.Duration) ([]byte, error) {
		sent := tx.drain()
		if len(sent) == 0 {
			return nil, nil
		}
		last := sent[len(sent)-1]
		op := binary.LittleEndian.Uint16(last[1:3])
		if op == opcodeReset {
			t.Fatal("RunInitWarm sent opcodeReset (HCI_Reset)")
		}
		if op == opcodeReadBufferSize {
			return []byte{0x04, 0x0E, 11, 1, 0x05, 0x10, 0x00, 0xFD, 0x03, 120, 7, 0, 6, 0}, nil
		}
		return []byte{0x04, 0x0E, 4, 1, last[1], last[2], 0x00}, nil
	})
	if err != nil {
		t.Fatalf("RunInitWarm failed: %v", err)
	}
	if mtu, pkts := stack.ACLLimits(); mtu != 1021 || pkts != 7 {
		t.Fatalf("ACLLimits after RunInitWarm = (%d, %d), want (1021, 7)", mtu, pkts)
	}
}

func connectionRequest(addr [6]byte) []byte {
	return append(append([]byte{hciPacketEvent, evtConnectionRequest, 10}, addr[:]...), 0, 0, 0, 1)
}

func connectionComplete(addr [6]byte, handle byte, status byte) []byte {
	return append(append([]byte{hciPacketEvent, evtConnectionComplete, 11, status, handle, 0}, addr[:]...), 1, 0)
}

func TestUserStackAdmitsOnePeerAtATime(t *testing.T) {
	tx := &recordingTransport{}
	stack := NewUserStack(tx, UserStackConfig{Discoverable: true})
	defer stack.Shutdown()
	first, second := [6]byte{1}, [6]byte{2}

	check := func(want []byte) {
		t.Helper()
		got := tx.drain()
		if len(got) != 1 || !bytes.Equal(got[0], want) {
			t.Fatalf("got %x, want %x", got, want)
		}
	}
	stack.HandlePacket(connectionRequest(first))
	check(BuildAcceptConnectionRequest(first, 1))
	stack.HandlePacket(connectionRequest(second))
	check(BuildRejectConnectionRequest(second, 0x0D))

	// A failed completion for the rejected peer must leave the slot reserved.
	stack.HandlePacket(connectionComplete(second, 0, 0x0D))
	stack.HandlePacket(connectionRequest(second))
	check(BuildRejectConnectionRequest(second, 0x0D))
	stack.HandlePacket(connectionComplete(first, 1, 0))
	tx.drain()
	original := stack.conns[1]
	if original == nil {
		t.Fatal("first peer was not admitted")
	}

	stack.HandlePacket(connectionRequest(second))
	check(BuildRejectConnectionRequest(second, 0x0D))
	stack.HandlePacket(connectionComplete(second, 2, 0))
	check(BuildDisconnect(2, 0x13))
	if len(stack.conns) != 1 || stack.conns[1] != original {
		t.Fatal("second connection interfered with the active peer")
	}

	stack.HandlePacket([]byte{hciPacketEvent, evtDisconnectionComplete, 4, 0, 1, 0, 0x13})
	stack.HandlePacket(connectionRequest(second))
	check(BuildAcceptConnectionRequest(second, 1))
	stack.HandlePacket(connectionComplete(second, 0, 0x04))
	stack.HandlePacket(connectionRequest(first))
	check(BuildAcceptConnectionRequest(first, 1))

	// A controller error for Accept itself has no subsequent completion.
	stack.HandlePacket([]byte{hciPacketEvent, evtCommandStatus, 4, 0x0C, 1, 0x09, 0x04})
	stack.HandlePacket(connectionRequest(second))
	check(BuildAcceptConnectionRequest(second, 1))
}

func TestUserStackACLFragmentationReassemblyAndCredits(t *testing.T) {
	tx := &recordingTransport{}
	stack := NewUserStack(tx, UserStackConfig{Name: "TestSpeaker"})
	stack.aclMTU = 16
	stack.aclTotalPkt = 2
	stack.txCredits = 2

	addr := [6]byte{0x01, 0x02, 0x03, 0x04, 0x05, 0x06}
	// Connect handle 1 and drain setup commands.
	stack.HandlePacket(connectionRequest(addr))
	stack.HandlePacket(connectionComplete(addr, 1, 0))
	tx.drain()
	defer stack.Shutdown()

	// Enqueue a 30-byte Echo_Req payload over L2CAP -> 4 (sig) + 30 = 34B L2CAP + 4B L2CAP hdr = 38B total = 3 ACL chunks (16+16+6).
	echoPayload := bytes.Repeat([]byte{0x5A}, 30)
	echoSig := buildL2CAPSignaling(l2capCodeEchoReq, 9, echoPayload)

	// Send fragmented incoming Echo_Req to test RX reassembly.
	l2Total := make([]byte, 4+len(echoSig))
	binary.LittleEndian.PutUint16(l2Total[0:2], uint16(len(echoSig)))
	binary.LittleEndian.PutUint16(l2Total[2:4], l2capCIDSignaling)
	copy(l2Total[4:], echoSig)

	frag1 := append([]byte{hciPacketACL, 0x01, 0x20, 16, 0}, l2Total[:16]...)
	frag2 := append([]byte{hciPacketACL, 0x01, 0x10, 16, 0}, l2Total[16:32]...)
	frag3 := append([]byte{hciPacketACL, 0x01, 0x10, byte(len(l2Total) - 32), 0}, l2Total[32:]...)
	stack.HandlePacket(frag1)
	stack.HandlePacket(frag2)
	if len(tx.drain()) != 0 {
		t.Fatalf("unexpected response before final ACL continuation fragment")
	}
	stack.HandlePacket(frag3)

	// First 2 chunks should have been written immediately (txCredits=2 -> 0); 3rd chunk remains queued!
	firstBatch := tx.drain()
	if len(firstBatch) != 2 {
		t.Fatalf("expected 2 ACL TX fragments while txCredits=2, got %d", len(firstBatch))
	}
	if stack.txCredits != 0 || len(stack.txQueue) != 1 || stack.conns[1].inFlight != 2 {
		t.Fatalf("unexpected credit state: credits=%d queue=%d inFlight=%d",
			stack.txCredits, len(stack.txQueue), stack.conns[1].inFlight)
	}

	// Simulate EVT 0x13 struct-of-arrays with 2 handles: handle 2 completed 0, handle 1 completed 2!
	evt13 := []byte{
		0x04, evtNumberOfCompletedPackets, 9,
		2,          // Num_Handles = 2
		0x02, 0x00, // handle 2
		0x01, 0x00, // handle 1
		0x00, 0x00, // completed for handle 2
		0x02, 0x00, // completed for handle 1
	}
	stack.HandlePacket(evt13)

	secondBatch := tx.drain()
	if len(secondBatch) != 1 {
		t.Fatalf("expected remaining 1 queued ACL TX fragment after EVT 0x13, got %d", len(secondBatch))
	}
	if stack.txCredits != 1 || stack.conns[1].inFlight != 1 {
		t.Fatalf("unexpected post-EVT13 credits=%d inFlight=%d", stack.txCredits, stack.conns[1].inFlight)
	}

	all := append(firstBatch, secondBatch...)
	pdus := reassembleACLPackets(all, l2capCIDSignaling)
	if len(pdus) != 1 || pdus[0][0] != l2capCodeEchoRsp || !bytes.Equal(pdus[0][4:], echoPayload) {
		t.Fatalf("reassembled Echo_Rsp mismatch: %v", pdus)
	}
}

func TestUserStackFullSessionSDP_SSPSC_AVCTP_AVDTP_AndReconnect(t *testing.T) {
	keyPath := t.TempDir() + "/bt-keys.json"
	store := NewLinkKeyStore(keyPath)
	tx := &recordingTransport{}

	var (
		mu           sync.Mutex
		streamStates []bool
		pcmBytes     int
	)
	pcmReady := make(chan struct{}, 4)
	stack := NewUserStack(tx, UserStackConfig{
		Name:         "Living Room 01",
		KeyStore:     store,
		Discoverable: true,
		OnState: func(active bool, _ CodecType) {
			mu.Lock()
			streamStates = append(streamStates, active)
			mu.Unlock()
		},
		OnPCM: func(pcm []byte, rate int) {
			mu.Lock()
			pcmBytes += len(pcm)
			mu.Unlock()
			select {
			case pcmReady <- struct{}{}:
			default:
			}
		},
	})
	defer stack.Shutdown()

	drainAndAck := func() [][]byte {
		var all [][]byte
		for {
			pkts := tx.drain()
			if len(pkts) == 0 {
				break
			}
			all = append(all, pkts...)
			aclCount := make(map[uint16]uint16)
			for _, p := range pkts {
				if len(p) >= 5 && p[0] == hciPacketACL {
					h := binary.LittleEndian.Uint16(p[1:3]) & 0x0FFF
					aclCount[h]++
				}
			}
			if len(aclCount) > 0 {
				var handles, counts []byte
				for h, c := range aclCount {
					handles = binary.LittleEndian.AppendUint16(handles, h)
					counts = binary.LittleEndian.AppendUint16(counts, c)
				}
				params := append([]byte{byte(len(aclCount))}, handles...)
				params = append(params, counts...)
				evt := append([]byte{hciPacketEvent, evtNumberOfCompletedPackets, byte(len(params))}, params...)
				stack.HandlePacket(evt)
			}
		}
		return all
	}

	peer := [6]byte{0x65, 0x2A, 0x9C, 0x04, 0x3B, 0xD4}
	const handle uint16 = 0x0001

	// 1. Incoming Connection_Request -> Accept_Connection_Request, then Connection_Complete.
	connReqEvt := append([]byte{0x04, evtConnectionRequest, 10}, peer[:]...)
	connReqEvt = append(connReqEvt, 0x0C, 0x02, 0x00, 0x01)
	stack.HandlePacket(connReqEvt)
	if pkts := drainAndAck(); len(pkts) != 1 || binary.LittleEndian.Uint16(pkts[0][1:3]) != opcodeAcceptConnectionRequest {
		t.Fatalf("expected Accept_Connection_Request, got %v", pkts)
	}

	connCompEvt := append([]byte{0x04, evtConnectionComplete, 11, 0x00, 0x01, 0x00}, peer[:]...)
	connCompEvt = append(connCompEvt, 0x01, 0x00)
	stack.HandlePacket(connCompEvt)
	setupCmds := drainAndAck()
	if len(setupCmds) != 4 {
		t.Fatalf("expected Write_Link_Policy + Change_Packet_Type + Read_Remote_Features + Remote_Name_Request, got %d", len(setupCmds))
	}
	if op := binary.LittleEndian.Uint16(setupCmds[3][1:3]); op != opcodeRemoteNameRequest {
		t.Fatalf("expected 4th setup cmd Remote_Name_Request (0x0419), got 0x%04x", op)
	}

	// 2. Plaintext L2CAP Info_Req(2, 3) & SDP (UUID 0x0100 + UUID 0x1200).
	stack.HandlePacket(makeACLStartPkt(handle, l2capCIDSignaling, buildL2CAPSignaling(l2capCodeInfoReq, 1, []byte{0x02, 0x00})))
	stack.HandlePacket(makeACLStartPkt(handle, l2capCIDSignaling, buildL2CAPSignaling(l2capCodeInfoReq, 2, []byte{0x03, 0x00})))
	stack.HandlePacket(makeACLStartPkt(handle, l2capCIDSignaling, buildL2CAPSignaling(l2capCodeConnReq, 3, []byte{0x01, 0x00, 0x40, 0x00})))
	sigPDUs := reassembleACLPackets(drainAndAck(), l2capCIDSignaling)
	if len(sigPDUs) < 4 || sigPDUs[0][0] != l2capCodeInfoRsp || sigPDUs[2][0] != l2capCodeConnRsp {
		t.Fatalf("unexpected L2CAP Info/SDP signaling replies: %v", sigPDUs)
	}
	sdpLocalCID := binary.LittleEndian.Uint16(sigPDUs[2][4:6])

	// Peer configures SDP channel and receives Config_Rsp.
	stack.HandlePacket(makeACLStartPkt(handle, l2capCIDSignaling, buildL2CAPSignaling(l2capCodeConfigReq, 4, []byte{
		byte(sdpLocalCID), byte(sdpLocalCID >> 8), 0x00, 0x00, 0x01, 0x02, 0x00, 0x04,
	})))
	drainAndAck()

	// SDP query UUID 0x0100 (all L2CAP services) & UUID 0x1200 (PnP Info).
	sdpAllReq := []byte{0x06, 0x00, 0x01, 0x00, 0x0F, 0x35, 0x03, 0x19, 0x01, 0x00, 0x03, 0xE8, 0x35, 0x05, 0x0A, 0x00, 0x00, 0xFF, 0xFF, 0x00}
	stack.HandlePacket(makeACLStartPkt(handle, sdpLocalCID, sdpAllReq))
	sdpResps := reassembleACLPackets(drainAndAck(), 0x0040)
	if len(sdpResps) != 1 || !bytes.Contains(sdpResps[0], []byte{0x19, 0x11, 0x0B}) ||
		!bytes.Contains(sdpResps[0], []byte{0x19, 0x11, 0x0C}) ||
		!bytes.Contains(sdpResps[0], []byte{0x19, 0x12, 0x00}) {
		t.Fatalf("SDP 0x0100 response missing expected service records: %x", sdpResps)
	}
	sdpPnPReq := []byte{0x06, 0x00, 0x02, 0x00, 0x0F, 0x35, 0x03, 0x19, 0x12, 0x00, 0x03, 0xE8, 0x35, 0x05, 0x0A, 0x02, 0x00, 0x02, 0x05, 0x00}
	stack.HandlePacket(makeACLStartPkt(handle, sdpLocalCID, sdpPnPReq))
	pnpResps := reassembleACLPackets(drainAndAck(), 0x0040)
	if len(pnpResps) != 1 || !bytes.Contains(pnpResps[0], []byte{0x09, 0x00, 0x0F}) {
		t.Fatalf("SDP 0x1200 PnP response missing VendorID 0x000F: %x", pnpResps)
	}

	// 3. SSP + Secure Connections pairing -> key_type=7 persisted, Encryption_Change(enabled=2).
	stack.HandlePacket(append([]byte{0x04, evtIOCapabilityRequest, 6}, peer[:]...))
	stack.HandlePacket(append([]byte{0x04, evtUserConfirmationRequest, 10}, append(peer[:], 0, 0, 0, 0)...))
	var scKey [16]byte
	for i := range scKey {
		scKey[i] = byte(0xA0 + i)
	}
	lkNotif := append([]byte{0x04, evtLinkKeyNotification, 23}, peer[:]...)
	lkNotif = append(lkNotif, scKey[:]...)
	lkNotif = append(lkNotif, 0x07) // P-256 Unauthenticated Combination Key
	stack.HandlePacket(lkNotif)
	stack.HandlePacket([]byte{0x04, evtEncryptionChange, 4, 0x00, 0x01, 0x00, 0x02})
	drainAndAck()

	entries := NewLinkKeyStore(keyPath).Entries()
	if len(entries) != 1 || entries[0].Key != scKey || entries[0].KeyType != 0x07 {
		t.Fatalf("expected saved key_type=7 P-256 key, got %+v", entries)
	}

	// 4. Reject AVCTP browsing (0x001B) and connect AVCTP (0x0017) with ERTM->Basic fallback.
	stack.HandlePacket(makeACLStartPkt(handle, l2capCIDSignaling, buildL2CAPSignaling(l2capCodeConnReq, 5, []byte{0x1B, 0x00, 0x41, 0x00})))
	browsingRsp := reassembleACLPackets(drainAndAck(), l2capCIDSignaling)
	if len(browsingRsp) != 1 || binary.LittleEndian.Uint16(browsingRsp[0][8:10]) != 0x0002 {
		t.Fatalf("expected PSM 0x001B rejection 0x0002, got %x", browsingRsp)
	}

	stack.HandlePacket(makeACLStartPkt(handle, l2capCIDSignaling, buildL2CAPSignaling(l2capCodeConnReq, 6, []byte{0x17, 0x00, 0x42, 0x00})))
	avctpConn := reassembleACLPackets(drainAndAck(), l2capCIDSignaling)
	avctpDCID := binary.LittleEndian.Uint16(avctpConn[0][4:6])

	// Windows proposes ERTM mode=3; verify speaker counter-proposes mode=0 with Unacceptable Parameters (0x0001).
	ertmOpts := []byte{byte(avctpDCID), byte(avctpDCID >> 8), 0, 0, 0x04, 0x09, 0x03, 63, 16, 0, 0, 0, 0, 0xFF, 0xFF}
	stack.HandlePacket(makeACLStartPkt(handle, l2capCIDSignaling, buildL2CAPSignaling(l2capCodeConfigReq, 7, ertmOpts)))
	ertmRsp := reassembleACLPackets(drainAndAck(), l2capCIDSignaling)
	if len(ertmRsp) != 1 || binary.LittleEndian.Uint16(ertmRsp[0][8:10]) != 0x0001 || ertmRsp[0][12] != 0x00 {
		t.Fatalf("expected Basic Mode counter-proposal, got %x", ertmRsp)
	}
	// Peer sends Basic mode -> accepted, then AVRCP GetCapabilities(0x03), RegisterNotification(0x0D), SetAbsoluteVolume(0x50).
	stack.HandlePacket(makeACLStartPkt(handle, l2capCIDSignaling, buildL2CAPSignaling(l2capCodeConfigReq, 8, []byte{byte(avctpDCID), byte(avctpDCID >> 8), 0, 0})))
	drainAndAck()
	avctpGetCaps := []byte{0x10, 0x11, 0x0E, 0x01, 0x48, 0x00, 0x00, 0x19, 0x58, 0x10, 0x00, 0x00, 0x01, 0x03}
	stack.HandlePacket(makeACLStartPkt(handle, avctpDCID, avctpGetCaps))
	avctpResp := reassembleACLPackets(drainAndAck(), 0x0042)
	if len(avctpResp) != 1 || avctpResp[0][3] != avcRespStable || avctpResp[0][15] != avrcpEventVolumeChanged {
		t.Fatalf("unexpected AVRCP GetCapabilities response: %x", avctpResp)
	}

	// 5. Connect AVDTP signaling (0x0019), run DISCOVER/SET_CONFIGURATION/OPEN, open media (0x0019), START, stream SBC!
	stack.HandlePacket(makeACLStartPkt(handle, l2capCIDSignaling, buildL2CAPSignaling(l2capCodeConnReq, 9, []byte{0x19, 0x00, 0x43, 0x00})))
	avdtpSigConn := reassembleACLPackets(drainAndAck(), l2capCIDSignaling)
	avdtpSigDCID := binary.LittleEndian.Uint16(avdtpSigConn[0][4:6])

	stack.HandlePacket(makeACLStartPkt(handle, avdtpSigDCID, []byte{0x00, avdtpSigDiscover}))
	stack.HandlePacket(makeACLStartPkt(handle, avdtpSigDCID, []byte{0x10, avdtpSigGetCapabilities, seidSBC << 2}))
	stack.HandlePacket(makeACLStartPkt(handle, avdtpSigDCID, []byte{0x20, avdtpSigSetConfiguration, seidSBC << 2, 0x04, 0x01, 0x00}))
	stack.HandlePacket(makeACLStartPkt(handle, avdtpSigDCID, []byte{0x30, avdtpSigOpen, seidSBC << 2}))
	avdtpResps := reassembleACLPackets(drainAndAck(), 0x0043)
	if len(avdtpResps) != 4 || avdtpResps[3][0]&0x03 != avdtpMsgResponseAccept {
		t.Fatalf("expected 4 AVDTP accepts, got %v", avdtpResps)
	}

	// Open second PSM 0x0019 channel (media).
	stack.HandlePacket(makeACLStartPkt(handle, l2capCIDSignaling, buildL2CAPSignaling(l2capCodeConnReq, 10, []byte{0x19, 0x00, 0x44, 0x00})))
	mediaConnRsp := reassembleACLPackets(drainAndAck(), l2capCIDSignaling)
	mediaDCID := binary.LittleEndian.Uint16(mediaConnRsp[0][4:6])

	// Start stream + feed valid SBC RTP frame.
	stack.HandlePacket(makeACLStartPkt(handle, avdtpSigDCID, []byte{0x40, avdtpSigStart, seidSBC << 2}))
	drainAndAck()

	b1 := byte((2 << 6) | (3 << 4) | (3 << 2) | (0 << 1) | 1)
	sbcHdr, err := ParseSBCHeader([]byte{sbcSyncWord, b1, 32, 0x00})
	if err != nil {
		t.Fatal(err)
	}
	sbcFrame := make([]byte, sbcHdr.FrameLen)
	sbcFrame[0], sbcFrame[1], sbcFrame[2] = sbcSyncWord, b1, 32
	rtp := make([]byte, 13+len(sbcFrame))
	rtp[0] = 0x80
	rtp[1] = 96
	rtp[12] = 0x01 // 1 SBC frame
	copy(rtp[13:], sbcFrame)
	stack.HandlePacket(makeACLStartPkt(handle, mediaDCID, rtp))

	select {
	case <-pcmReady:
	case <-time.After(time.Second):
		t.Fatalf("timed out waiting for decoded A2DP SBC PCM from media worker")
	}
	mu.Lock()
	gotPCM := pcmBytes
	gotStates := append([]bool(nil), streamStates...)
	mu.Unlock()
	if gotPCM != 512 || len(gotStates) != 1 || !gotStates[0] {
		t.Fatalf("unexpected A2DP playback state: pcmBytes=%d states=%v", gotPCM, gotStates)
	}

	// 6. Disconnect -> verify stream ended cleanly; reconnect -> uses saved key; auth fail -> evicts stale key.
	stack.HandlePacket([]byte{0x04, evtDisconnectionComplete, 4, 0x00, 0x01, 0x00, 0x13})
	drainAndAck()
	mu.Lock()
	gotStates = append([]bool(nil), streamStates...)
	mu.Unlock()
	if len(gotStates) != 2 || gotStates[1] {
		t.Fatalf("expected stream stop on disconnect, states=%v", gotStates)
	}

	// Reconnect on handle 2.
	stack.HandlePacket(connectionRequest(peer))
	stack.HandlePacket(connectionComplete(peer, 2, 0))
	drainAndAck()
	stack.HandlePacket(append([]byte{0x04, evtLinkKeyRequest, 6}, peer[:]...))
	lkReplies := drainAndAck()
	if len(lkReplies) != 1 || binary.LittleEndian.Uint16(lkReplies[0][1:3]) != opcodeLinkKeyRequestReply ||
		!bytes.Equal(lkReplies[0][10:26], scKey[:]) {
		t.Fatalf("expected stored Link_Key_Request_Reply, got %v", lkReplies)
	}

	// Simulate Authentication Failure (reason=0x05) before encryption -> stale key evicted!
	stack.HandlePacket([]byte{0x04, evtDisconnectionComplete, 4, 0x00, 0x02, 0x00, 0x05})
	drainAndAck()
	if _, ok := store.Get(peer); ok {
		t.Fatalf("expected stale link key to be evicted after auth failure disconnect")
	}
}

func TestUserStackSoftEnableDisableToggle(t *testing.T) {
	tx := &recordingTransport{}
	stack := NewUserStack(tx, UserStackConfig{
		Name:         "Living Room 01",
		Discoverable: true,
	})
	defer stack.Shutdown()

	peer := [6]byte{0x65, 0x2A, 0x9C, 0x04, 0x3B, 0xD4}
	stack.HandlePacket(connectionRequest(peer))
	stack.HandlePacket(connectionComplete(peer, 1, 0))
	tx.drain()

	// Disable -> Write_Scan_Enable(0x00) + Disconnect(1, 0x13) and conns cleared.
	if err := stack.SetEnabled(false); err != nil {
		t.Fatalf("SetEnabled(false) failed: %v", err)
	}
	pkts := tx.drain()
	var sawScanOff, sawDisc bool
	for _, p := range pkts {
		if len(p) >= 5 && binary.LittleEndian.Uint16(p[1:3]) == opcodeWriteScanEnable && p[4] == 0x00 {
			sawScanOff = true
		}
		if len(p) >= 7 && binary.LittleEndian.Uint16(p[1:3]) == opcodeDisconnect && binary.LittleEndian.Uint16(p[4:6]) == 1 && p[6] == 0x13 {
			sawDisc = true
		}
	}
	if !sawScanOff || !sawDisc || len(stack.conns) != 0 {
		t.Fatalf("unexpected disable behavior: scanOff=%t disc=%t conns=%d", sawScanOff, sawDisc, len(stack.conns))
	}

	// Incoming Connection_Request while disabled -> Reject_Connection_Request(0x040A).
	connReqEvt := append([]byte{0x04, evtConnectionRequest, 10}, peer[:]...)
	connReqEvt = append(connReqEvt, 0x0C, 0x02, 0x00, 0x01)
	stack.HandlePacket(connReqEvt)
	rej := tx.drain()
	if len(rej) != 1 || binary.LittleEndian.Uint16(rej[0][1:3]) != opcodeRejectConnectionRequest {
		t.Fatalf("expected Reject_Connection_Request while disabled, got %v", rej)
	}

	// Toggling discoverability while disabled must NOT send Write_Scan_Enable.
	if err := stack.SetDiscoverable(false); err != nil {
		t.Fatalf("SetDiscoverable(false) failed: %v", err)
	}
	if got := tx.drain(); len(got) != 0 {
		t.Fatalf("expected no HCI scan command while disabled, got %v", got)
	}

	// Re-enable discoverability and enable stack -> Write_Scan_Enable(0x03) and Connection_Request accepted.
	if err := stack.SetDiscoverable(true); err != nil {
		t.Fatalf("SetDiscoverable(true) failed: %v", err)
	}
	if err := stack.SetEnabled(true); err != nil {
		t.Fatalf("SetEnabled(true) failed: %v", err)
	}
	enPkts := tx.drain()
	if len(enPkts) != 1 || binary.LittleEndian.Uint16(enPkts[0][1:3]) != opcodeWriteScanEnable || enPkts[0][4] != 0x03 {
		t.Fatalf("expected Write_Scan_Enable(0x03), got %v", enPkts)
	}
	stack.HandlePacket(connReqEvt)
	acc := tx.drain()
	if len(acc) != 1 || binary.LittleEndian.Uint16(acc[0][1:3]) != opcodeAcceptConnectionRequest {
		t.Fatalf("expected Accept_Connection_Request after re-enable, got %v", acc)
	}
}

func TestUserStackAVRCPBidirectionalVolumeSync(t *testing.T) {
	tx := &recordingTransport{}
	var gotVols []int
	stack := NewUserStack(tx, UserStackConfig{
		Name:          "Living Room 01",
		InitialVolume: 50,
		Discoverable:  true,
		OnVolume: func(pct int) {
			gotVols = append(gotVols, pct)
		},
	})
	defer stack.Shutdown()

	peer := [6]byte{0x65, 0x2A, 0x9C, 0x04, 0x3B, 0xD4}
	const handle uint16 = 0x0001
	stack.HandlePacket(connectionRequest(peer))
	stack.HandlePacket(connectionComplete(peer, 1, 0))
	tx.drain()

	// Connect AVCTP (0x0017) with remote CID 0x0042.
	stack.HandlePacket(makeACLStartPkt(handle, l2capCIDSignaling, buildL2CAPSignaling(l2capCodeConnReq, 1, []byte{0x17, 0x00, 0x42, 0x00})))
	avctpConn := reassembleACLPackets(tx.drain(), l2capCIDSignaling)
	avctpDCID := binary.LittleEndian.Uint16(avctpConn[0][4:6])

	// 1. RegisterNotification(0x0D) -> expects INTERIM with initial 50% (0x40).
	regNotif := []byte{0x30, 0x11, 0x0E, 0x03, 0x48, 0x00, 0x00, 0x19, 0x58, 0x31, 0x00, 0x00, 0x05, 0x0D, 0x00, 0x00, 0x00, 0x00}
	stack.HandlePacket(makeACLStartPkt(handle, avctpDCID, regNotif))
	regRsp := reassembleACLPackets(tx.drain(), 0x0042)
	if len(regRsp) != 1 || len(regRsp[0]) < 15 || regRsp[0][3] != avcRespInterim || regRsp[0][13] != 0x0D || regRsp[0][14] != PercentToAVRCPVolume(50) {
		t.Fatalf("unexpected RegisterNotification INTERIM: %x", regRsp)
	}

	// 2. Peer SetAbsoluteVolume(0x5A -> 71%) invokes OnVolume AND suppresses duplicate NotifyVolume feedback.
	setVol := []byte{0x40, 0x11, 0x0E, 0x00, 0x48, 0x00, 0x00, 0x19, 0x58, 0x50, 0x00, 0x00, 0x01, 0x5A}
	stack.HandlePacket(makeACLStartPkt(handle, avctpDCID, setVol))
	setRsp := reassembleACLPackets(tx.drain(), 0x0042)
	if len(setRsp) != 1 || len(setRsp[0]) < 14 || setRsp[0][3] != avcRespAccepted || setRsp[0][13] != 0x5A {
		t.Fatalf("unexpected SetAbsoluteVolume reply: %x", setRsp)
	}
	wantPct := AVRCPVolumeToPercent(0x5A)
	if len(gotVols) != 1 || gotVols[0] != wantPct {
		t.Fatalf("expected OnVolume(%d), got %v", wantPct, gotVols)
	}
	stack.SetVolume(wantPct)
	if pdus := tx.drain(); len(pdus) != 0 {
		t.Fatalf("expected feedback loop suppression when speaker echoes %d%%, got %d packets", wantPct, len(pdus))
	}

	// 3. External speaker volume change (25%) pushes CHANGED(0x0D) using pending RegisterNotification txLabel=3.
	stack.SetVolume(25)
	changed := reassembleACLPackets(tx.drain(), 0x0042)
	if len(changed) != 1 || len(changed[0]) < 15 || (changed[0][0]>>4) != 0x03 || changed[0][3] != avcRespChanged || changed[0][13] != 0x0D || changed[0][14] != PercentToAVRCPVolume(25) {
		t.Fatalf("expected CHANGED notification with txLabel=3 and 25%% volume, got %x", changed)
	}

	// 4. PASS_THROUGH VolumeUp (0x41) increments from 25% -> 30%.
	passVolUp := []byte{0x50, 0x11, 0x0E, 0x00, 0x48, 0x7C, avrcpPassVolUp, 0x00}
	stack.HandlePacket(makeACLStartPkt(handle, avctpDCID, passVolUp))
	ptRsp := reassembleACLPackets(tx.drain(), 0x0042)
	if len(ptRsp) != 1 || ptRsp[0][3] != avcRespAccepted || len(gotVols) != 2 || gotVols[1] != 30 {
		t.Fatalf("unexpected PASS_THROUGH VolUp response/callback: rsp=%x vols=%v", ptRsp, gotVols)
	}
}

func TestUserStackPairingModeEnforcementAndCustomPIN(t *testing.T) {
	store := NewLinkKeyStore(t.TempDir() + "/bt-keys.json")
	knownPeer := [6]byte{0x11, 0x22, 0x33, 0x44, 0x55, 0x66}
	var knownKey [16]byte
	knownKey[0] = 0x99
	if err := store.PutWithMeta(knownPeer, knownKey, 0x07, 0); err != nil {
		t.Fatal(err)
	}
	unknownPeer := [6]byte{0xAA, 0xBB, 0xCC, 0xDD, 0xEE, 0xFF}

	tx := &recordingTransport{}
	stack := NewUserStack(tx, UserStackConfig{
		Name:         "Living Room 01",
		KeyStore:     store,
		Discoverable: false,
	})
	defer stack.Shutdown()

	// When Pairing Mode is OFF: unknown peer IO_Capability_Request / Pin_Code_Request rejected; known peer reconnects!
	stack.HandlePacket(append([]byte{0x04, evtIOCapabilityRequest, 6}, unknownPeer[:]...))
	rej := tx.drain()
	if len(rej) != 1 || binary.LittleEndian.Uint16(rej[0][1:3]) != opcodeIOCapabilityNegReply || rej[0][10] != 0x18 {
		t.Fatalf("expected IO_Capability_Request_Negative_Reply(0x18), got %x", rej)
	}
	stack.HandlePacket(append([]byte{0x04, evtPinCodeRequest, 6}, unknownPeer[:]...))
	pinRej := tx.drain()
	if len(pinRej) != 1 || binary.LittleEndian.Uint16(pinRej[0][1:3]) != opcodePinCodeRequestNegReply {
		t.Fatalf("expected PIN_Code_Request_Negative_Reply, got %x", pinRej)
	}
	stack.HandlePacket(append([]byte{0x04, evtLinkKeyRequest, 6}, knownPeer[:]...))
	lkReply := tx.drain()
	if len(lkReply) != 1 || binary.LittleEndian.Uint16(lkReply[0][1:3]) != opcodeLinkKeyRequestReply {
		t.Fatalf("expected Link_Key_Request_Reply for already-bonded peer, got %x", lkReply)
	}

	// Enable Pairing Mode + switch to custom static PIN "4829".
	if err := stack.SetDiscoverable(true); err != nil {
		t.Fatal(err)
	}
	tx.drain()
	responder := func(_ time.Duration) ([]byte, error) {
		sent := tx.drain()
		if len(sent) == 0 {
			return nil, nil
		}
		last := sent[len(sent)-1]
		if binary.LittleEndian.Uint16(last[1:3]) == opcodeReset {
			t.Fatal("changing the live pairing mode reset the controller")
		}
		return []byte{0x04, 0x0E, 4, 1, last[1], last[2], 0x00}, nil
	}
	if err := stack.ReconfigurePinMode(responder, true, "4829"); err != nil {
		t.Fatalf("ReconfigurePinMode(true) failed: %v", err)
	}

	// Verify legacy InitSteps uses Write_Simple_Pairing_Mode(0), omits 0x0C7A, and includes EIR + Scan(0x03).
	var sawSSP0, sawSC, sawEIR bool
	for _, st := range stack.InitSteps() {
		op := binary.LittleEndian.Uint16(st.Packet[1:3])
		if op == opcodeWriteSimplePair && st.Packet[4] == 0x00 {
			sawSSP0 = true
		}
		if op == opcodeWriteSecureConnHostSupport {
			sawSC = true
		}
		if op == opcodeWriteEIR {
			sawEIR = true
		}
	}
	if !sawSSP0 || sawSC || !sawEIR {
		t.Fatalf("unexpected legacy PIN init steps: ssp0=%t sc=%t eir=%t", sawSSP0, sawSC, sawEIR)
	}

	// Pin_Code_Request now replies with "4829".
	stack.HandlePacket(append([]byte{0x04, evtPinCodeRequest, 6}, unknownPeer[:]...))
	pinAns := tx.drain()
	if len(pinAns) != 1 || binary.LittleEndian.Uint16(pinAns[0][1:3]) != opcodePinCodeRequestReply ||
		pinAns[0][10] != 4 || string(pinAns[0][11:15]) != "4829" {
		t.Fatalf("expected PIN_Code_Request_Reply '4829', got %x", pinAns)
	}

	// Disabling PIN switches back to SSP+SC (0x0C7A=1).
	if err := stack.ReconfigurePinMode(responder, false, "4829"); err != nil {
		t.Fatalf("ReconfigurePinMode(false) failed: %v", err)
	}
	var restoredSC bool
	for _, st := range stack.InitSteps() {
		if binary.LittleEndian.Uint16(st.Packet[1:3]) == opcodeWriteSecureConnHostSupport && st.Packet[4] == 0x01 {
			restoredSC = true
		}
	}
	if !restoredSC {
		t.Fatal("expected Secure Connections (0x0C7A=1) restored when disabling BT PIN")
	}
}

func TestUserStackPeerNameReadBDAddrAndSuspend(t *testing.T) {
	tx := &recordingTransport{}
	ks := NewLinkKeyStore(filepath.Join(t.TempDir(), "keys.json"))
	type peerEv struct {
		connected bool
		name      string
		addr      string
		local     string
	}
	var peerMu sync.Mutex
	var peerEvents []peerEv
	var stateEvents []bool
	stack := NewUserStack(tx, UserStackConfig{
		Name:     "Living Room 01",
		KeyStore: ks,
		Codecs:   A2DPCodecRegistry{},
		OnState: func(streaming bool, _ CodecType) {
			stateEvents = append(stateEvents, streaming)
		},
		OnPeerChange: func(connected bool, peerName, peerAddr, localAddr string) {
			peerMu.Lock()
			peerEvents = append(peerEvents, peerEv{connected: connected, name: peerName, addr: peerAddr, local: localAddr})
			peerMu.Unlock()
		},
	})
	drainAndAck := func() [][]byte {
		var all [][]byte
		for pass := 0; pass < 4; pass++ {
			pkts := tx.drain()
			if len(pkts) == 0 {
				break
			}
			aclCount := map[uint16]int{}
			for _, p := range pkts {
				all = append(all, p)
				if p[0] == hciPacketACL && len(p) >= 5 {
					h := binary.LittleEndian.Uint16(p[1:3]) & 0x0FFF
					aclCount[h]++
				}
			}
			if len(aclCount) > 0 {
				var handles, counts []byte
				for h, c := range aclCount {
					handles = append(handles, byte(h), byte(h>>8))
					counts = append(counts, byte(c), byte(c>>8))
				}
				params := append([]byte{byte(len(aclCount))}, handles...)
				params = append(params, counts...)
				stack.HandlePacket(append([]byte{hciPacketEvent, evtNumberOfCompletedPackets, byte(len(params))}, params...))
			}
		}
		return all
	}

	responder := func(_ time.Duration) ([]byte, error) {
		pkts := tx.drain()
		if len(pkts) == 0 {
			return nil, nil
		}
		last := pkts[len(pkts)-1]
		op := binary.LittleEndian.Uint16(last[1:3])
		if op == opcodeReadBDAddr {
			// Local address AA:BB:CC:DD:EE:FF -> wire LE FF EE DD CC BB AA
			return []byte{0x04, 0x0E, 10, 1, last[1], last[2], 0x00, 0xFF, 0xEE, 0xDD, 0xCC, 0xBB, 0xAA}, nil
		}
		return []byte{0x04, 0x0E, 4, 1, last[1], last[2], 0x00}, nil
	}
	if err := stack.RunInit(responder); err != nil {
		t.Fatalf("RunInit failed: %v", err)
	}
	if len(peerEvents) == 0 || peerEvents[len(peerEvents)-1].local != "AA:BB:CC:DD:EE:FF" {
		t.Fatalf("expected localAddr AA:BB:CC:DD:EE:FF from Read_BD_ADDR, got %+v", peerEvents)
	}

	peer := [6]byte{0x65, 0x2A, 0x9C, 0x04, 0x3B, 0xD4}
	const handle uint16 = 0x0001
	stack.HandlePacket(connectionRequest(peer))
	drainAndAck()
	stack.HandlePacket(connectionComplete(peer, byte(handle), 0))
	setupCmds := drainAndAck()
	if len(setupCmds) != 4 || binary.LittleEndian.Uint16(setupCmds[3][1:3]) != opcodeRemoteNameRequest {
		t.Fatalf("expected 4th setup cmd Remote_Name_Request, got %x", setupCmds)
	}
	last := peerEvents[len(peerEvents)-1]
	if !last.connected || last.addr != "D4:3B:04:9C:2A:65" || last.local != "AA:BB:CC:DD:EE:FF" {
		t.Fatalf("expected connected peer event on ConnectionComplete, got %+v", last)
	}

	var nameParams [255]byte
	nameParams[0] = 0x00
	copy(nameParams[1:7], peer[:])
	copy(nameParams[7:], "Galaxy S20 FE")
	nameEvt := append([]byte{0x04, evtRemoteNameRequestComplete, 255}, nameParams[:]...)
	stack.HandlePacket(nameEvt)
	last = peerEvents[len(peerEvents)-1]
	if !last.connected || last.name != "Galaxy S20 FE" || ks.GetName(peer) != "Galaxy S20 FE" {
		t.Fatalf("expected persisted peer name 'Galaxy S20 FE', got event=%+v ks=%q", last, ks.GetName(peer))
	}

	// Open & configure AVDTP signaling with remote INT SEID = 3, open & start stream.
	stack.HandlePacket(makeACLStartPkt(handle, l2capCIDSignaling, buildL2CAPSignaling(l2capCodeConnReq, 1, []byte{0x19, 0x00, 0x41, 0x00})))
	sigPDUs := reassembleACLPackets(drainAndAck(), l2capCIDSignaling)
	if len(sigPDUs) < 1 || sigPDUs[0][0] != l2capCodeConnRsp {
		t.Fatalf("expected AVDTP ConnRsp, got %v", sigPDUs)
	}
	sigLocalCID := binary.LittleEndian.Uint16(sigPDUs[0][4:6])
	stack.HandlePacket(makeACLStartPkt(handle, l2capCIDSignaling, buildL2CAPSignaling(l2capCodeConfigReq, 2, []byte{
		byte(sigLocalCID), byte(sigLocalCID >> 8), 0x00, 0x00, 0x01, 0x02, 0x00, 0x04,
	})))
	drainAndAck()

	// SetConfiguration: acpSEID=1 (1<<2=0x04), intSEID=3 (3<<2=0x0C)
	stack.HandlePacket(makeACLStartPkt(handle, sigLocalCID, []byte{0x10, avdtpSigSetConfiguration, 0x04, 0x0C, 0x01, 0x00, 0x07, 0x06, 0x00, 0x00, 0x21, 0x15, 0x02, 0x35}))
	stack.HandlePacket(makeACLStartPkt(handle, sigLocalCID, []byte{0x20, avdtpSigOpen, 0x04}))
	stack.HandlePacket(makeACLStartPkt(handle, sigLocalCID, []byte{0x30, avdtpSigStart, 0x04}))
	drainAndAck()
	if len(stateEvents) != 1 || !stateEvents[0] {
		t.Fatalf("expected OnState(true) on AVDTP Start, got %v", stateEvents)
	}

	// AirPlay takeover calls SuspendActiveStream -> queues AVDTP SUSPEND command to remoteSEID 3.
	if got := stack.SuspendActiveStream(); got != 1 {
		t.Fatalf("expected SuspendActiveStream() == 1, got %d", got)
	}
	suspPDUs := reassembleACLPackets(drainAndAck(), 0x0041)
	if len(suspPDUs) != 1 || (suspPDUs[0][0]&0x03) != avdtpMsgCommand || suspPDUs[0][1] != avdtpSigSuspend || (suspPDUs[0][2]>>2) != 3 {
		t.Fatalf("expected AVDTP SUSPEND command targeting SEID 3, got %x", suspPDUs)
	}

	// Subsequent peer AVDTP START resumes A2DP streaming again.
	stack.HandlePacket(makeACLStartPkt(handle, sigLocalCID, []byte{0x40, avdtpSigStart, 0x04}))
	drainAndAck()
	if len(stateEvents) != 2 || !stateEvents[1] {
		t.Fatalf("expected subsequent OnState(true) after SUSPEND, got %v", stateEvents)
	}

	// Disconnect clears peer state.
	stack.HandlePacket([]byte{0x04, evtDisconnectionComplete, 4, 0x00, 0x01, 0x00, 0x13})
	last = peerEvents[len(peerEvents)-1]
	if last.connected || last.name != "" || last.addr != "" {
		t.Fatalf("expected cleared peer state on disconnect, got %+v", last)
	}
}

func TestUserStackSetLocalNameUpdatesNameAndEIR(t *testing.T) {
	tx := &recordingTransport{}
	stack := NewUserStack(tx, UserStackConfig{Name: "Old Name"})
	defer stack.Shutdown()
	tx.drain()

	if err := stack.SetLocalName("Kitchen Ceiling"); err != nil {
		t.Fatalf("SetLocalName failed: %v", err)
	}
	if stack.cfg.Name != "Kitchen Ceiling" {
		t.Fatalf("cfg.Name = %q, want %q", stack.cfg.Name, "Kitchen Ceiling")
	}
	sent := tx.drain()
	if len(sent) != 2 {
		t.Fatalf("expected 2 HCI commands (WriteLocalName + WriteEIR), got %d", len(sent))
	}
	op0 := binary.LittleEndian.Uint16(sent[0][1:3])
	op1 := binary.LittleEndian.Uint16(sent[1][1:3])
	if op0 != opcodeWriteLocalName {
		t.Fatalf("first opcode = 0x%04x, want opcodeWriteLocalName (0x%04x)", op0, opcodeWriteLocalName)
	}
	if op1 != opcodeWriteEIR {
		t.Fatalf("second opcode = 0x%04x, want opcodeWriteEIR (0x%04x)", op1, opcodeWriteEIR)
	}
	if !bytes.Contains(sent[0], []byte("Kitchen Ceiling")) {
		t.Fatalf("WriteLocalName payload missing new name: %x", sent[0])
	}
	if !bytes.Contains(sent[1], []byte("Kitchen Ceiling")) {
		t.Fatalf("WriteEIR payload missing new name: %x", sent[1])
	}
}
