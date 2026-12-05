package bluetooth

import (
	"bytes"
	"context"
	"encoding/binary"
	"testing"
	"time"

	"speakerplatform/internal/pcm"
	"speakerplatform/internal/playback"
	"speakerplatform/internal/source"
)

func TestSDPA2DPSinkResponse(t *testing.T) {
	// ServiceSearchAttributeRequest (0x06), txID=0x1234
	req := []byte{0x06, 0x12, 0x34, 0x00, 0x0F, 0x35, 0x03, 0x19, 0x11, 0x0B,
		0x00, 0xFF, 0x35, 0x05, 0x0A, 0x00, 0x00, 0xFF, 0xFF, 0x00}
	resp := HandleSDPPDU(req)
	if len(resp) < 10 {
		t.Fatalf("expected non-empty SDP response, got %d bytes", len(resp))
	}
	if resp[0] != sdpServiceSearchAttributeResp {
		t.Fatalf("expected PDU 0x07, got 0x%02x", resp[0])
	}
	if binary.BigEndian.Uint16(resp[1:3]) != 0x1234 {
		t.Fatalf("txID mismatch")
	}
	// Verify A2DP AudioSink UUID (0x110B) and AVDTP PSM (0x0019) appear in record.
	if !bytes.Contains(resp, []byte{0x19, 0x11, 0x0B}) {
		t.Fatalf("SDP response missing AudioSink UUID 0x110B")
	}
	if !bytes.Contains(resp, []byte{0x09, 0x00, 0x19}) {
		t.Fatalf("SDP response missing AVDTP PSM 0x0019")
	}
}

func TestSDPRespectsUUIDAttributeAndContinuation(t *testing.T) {
	query := func(uuid uint16, maximum uint16, attrs, state []byte) []byte {
		params := []byte{0x35, 3, 0x19, byte(uuid >> 8), byte(uuid)}
		params = binary.BigEndian.AppendUint16(params, maximum)
		params = append(append(params, attrs...), state...)
		req := binary.BigEndian.AppendUint16([]byte{0x06, 0x12, 0x34}, uint16(len(params)))
		return HandleSDPPDU(append(req, params...))
	}
	all := []byte{0x35, 5, 0x0A, 0, 0, 0xFF, 0xFF}
	if got := query(0x111E, 255, all, []byte{0}); !bytes.Equal(got[5:], []byte{0, 2, 0x35, 0, 0}) {
		t.Fatalf("unrelated profile matched a service record: %x", got)
	}
	classOnly := []byte{0x35, 3, 0x09, 0, 1}
	if got := query(0x110B, 255, classOnly, []byte{0}); !bytes.Equal(got[5:], []byte{
		0, 12, 0x35, 10, 0x35, 8, 0x09, 0, 1, 0x35, 3, 0x19, 0x11, 0x0B, 0,
	}) {
		t.Fatalf("class-only query returned incorrect attributes: %x", got)
	}
	var combined []byte
	state := []byte{0}
	for attempt := 0; attempt < 20; attempt++ {
		resp := query(0x110B, 9, all, state)
		if resp[0] != sdpServiceSearchAttributeResp || len(resp) < 8 {
			t.Fatalf("missing SDP fragment: %x", resp)
		}
		size := int(binary.BigEndian.Uint16(resp[5:7]))
		if size == 0 || size > 9 || len(resp) <= 7+size {
			t.Fatalf("fragment exceeded the requested byte count: %x", resp)
		}
		combined = append(combined, resp[7:7+size]...)
		state = resp[7+size:]
		if bytes.Equal(state, []byte{0}) {
			break
		}
	}
	if !bytes.Equal(state, []byte{0}) || !bytes.Equal(combined, sdpSequence(BuildA2DPSinkServiceRecord())) {
		t.Fatalf("continued response never recovered the complete record: %x", combined)
	}
	if got := query(0x110B, 9, all, []byte{2, 0xFF, 0xFF}); got[0] != sdpErrorResponse || got[6] != 5 {
		t.Fatalf("invalid continuation should be rejected: %x", got)
	}
}

func TestAVDTPSignalingSBC_AAC_LDAC(t *testing.T) {
	aacCalled := false
	ldacCalled := false
	sess := NewAVDTPSession(A2DPCodecRegistry{
		AAC: func(payload []byte) ([]byte, int, error) {
			aacCalled = true
			return []byte{1, 2, 3, 4}, 44100, nil
		},
		LDAC: func(payload []byte) ([]byte, int, error) {
			ldacCalled = true
			return []byte{5, 6, 7, 8}, 96000, nil
		},
	}, nil, nil)

	// 1. DISCOVER should advertise LDAC (SEID 3), AAC (SEID 2), and SBC (SEID 1).
	discResp := sess.HandleSignaling([]byte{0x10, avdtpSigDiscover})
	if len(discResp) != 2+6 {
		t.Fatalf("expected 3 SEID entries (8 bytes), got %d: %x", len(discResp), discResp)
	}
	if discResp[2]>>2 != seidLDAC || discResp[4]>>2 != seidAAC || discResp[6]>>2 != seidSBC {
		t.Fatalf("unexpected SEID order: %x", discResp[2:])
	}

	// 2. GET_ALL_CAPABILITIES for AAC (SEID 2) & LDAC (SEID 3).
	aacCaps := sess.HandleSignaling([]byte{0x20, avdtpSigGetAllCapabilities, seidAAC << 2})
	if len(aacCaps) < 10 || aacCaps[7] != 0x02 {
		t.Fatalf("unexpected AAC capabilities: %x", aacCaps)
	}
	ldacCaps := sess.HandleSignaling([]byte{0x30, avdtpSigGetAllCapabilities, seidLDAC << 2})
	if len(ldacCaps) < 12 || !bytes.Contains(ldacCaps, []byte{0x2D, 0x01, 0x00, 0x00, 0xAA, 0x00}) {
		t.Fatalf("unexpected LDAC capabilities: %x", ldacCaps)
	}

	// 3. Configure & start AAC, then feed an RTP packet.
	if resp := sess.HandleSignaling([]byte{0x40, avdtpSigSetConfiguration, seidAAC << 2, 0x04, 0x01, 0x00}); resp[0]&0x03 != avdtpMsgResponseAccept {
		t.Fatalf("SetConfiguration AAC rejected: %x", resp)
	}
	if resp := sess.HandleSignaling([]byte{0x50, avdtpSigOpen, seidAAC << 2}); resp[0]&0x03 != avdtpMsgResponseAccept {
		t.Fatalf("Open rejected: %x", resp)
	}
	if resp := sess.HandleSignaling([]byte{0x60, avdtpSigStart, seidAAC << 2}); resp[0]&0x03 != avdtpMsgResponseAccept {
		t.Fatalf("Start rejected: %x", resp)
	}
	if sess.ActiveCodec() != CodecAAC || !sess.IsStreaming() {
		t.Fatalf("expected active AAC streaming")
	}
	rtp := make([]byte, 16)
	rtp[0] = 0x80
	if err := sess.HandleMediaPacket(rtp); err != nil || !aacCalled {
		t.Fatalf("expected AAC decoder invocation, err=%v called=%v", err, aacCalled)
	}

	// 4. Reconfigure to LDAC and verify LDAC decoder dispatch.
	sess.HandleSignaling([]byte{0x70, avdtpSigClose, seidAAC << 2})
	sess.HandleSignaling([]byte{0x80, avdtpSigSetConfiguration, seidLDAC << 2, 0x04, 0x01, 0x00})
	sess.HandleSignaling([]byte{0x90, avdtpSigOpen, seidLDAC << 2})
	sess.HandleSignaling([]byte{0xA0, avdtpSigStart, seidLDAC << 2})
	if err := sess.HandleMediaPacket(rtp); err != nil || !ldacCalled {
		t.Fatalf("expected LDAC decoder invocation, err=%v called=%v", err, ldacCalled)
	}
}

func TestSBCDecoderFrame(t *testing.T) {
	// Construct a valid 44.1 kHz, 16 blocks, Joint Stereo, Loudness, 8 subbands, bitpool=32 SBC frame.
	// b1 = sr(2=44.1k)<<6 | blocks(3=16)<<4 | mode(3=JointStereo)<<2 | alloc(0=Loudness)<<1 | subbands(1=8)
	b1 := byte((2 << 6) | (3 << 4) | (3 << 2) | (0 << 1) | 1)
	hdrBytes := []byte{sbcSyncWord, b1, 32, 0x00}
	hdr, err := ParseSBCHeader(hdrBytes)
	if err != nil {
		t.Fatalf("ParseSBCHeader failed: %v", err)
	}
	if hdr.SampleRate != 44100 || hdr.Blocks != 16 || hdr.Subbands != 8 || hdr.Channels != 2 {
		t.Fatalf("unexpected SBC header: %+v", hdr)
	}
	frame := make([]byte, hdr.FrameLen)
	copy(frame, hdrBytes)

	dec := &SBCDecoder{}
	pcm, _, err := dec.DecodeFrame(frame)
	if err != nil {
		t.Fatalf("DecodeFrame failed: %v", err)
	}
	// 16 blocks * 8 subbands = 128 stereo frames = 512 bytes of S16LE PCM.
	if len(pcm) != 128*4 {
		t.Fatalf("expected 512 bytes PCM, got %d", len(pcm))
	}
}

func TestHCIPairingJustWorksAndLinkKeyPersistence(t *testing.T) {
	storePath := t.TempDir() + "/bt-keys.json"
	store := NewLinkKeyStore(storePath)
	addr := [6]byte{0x11, 0x22, 0x33, 0x44, 0x55, 0x66}

	// 1. IO Capability Request -> NoInputNoOutput reply (opcode 0x042B).
	ioReq := append([]byte{hciPacketEvent, evtIOCapabilityRequest, 6}, addr[:]...)
	ioReply := HandlePairingEvent(ioReq, store)
	if len(ioReply) != 13 || ioReply[1] != 0x2B || ioReply[2] != 0x04 || ioReply[10] != 0x03 {
		t.Fatalf("unexpected IO Capability Reply: %x", ioReply)
	}

	// 2. User Confirmation Request -> positive reply (opcode 0x042C).
	ucReq := append([]byte{hciPacketEvent, evtUserConfirmationRequest, 10}, addr[:]...)
	ucReq = append(ucReq, 0, 0, 0, 0)
	ucReply := HandlePairingEvent(ucReq, store)
	if len(ucReply) != 10 || ucReply[1] != 0x2C || ucReply[2] != 0x04 {
		t.Fatalf("unexpected User Confirmation Reply: %x", ucReply)
	}

	// 3. Link Key Request before bonding -> negative reply (opcode 0x040C).
	lkReq := append([]byte{hciPacketEvent, evtLinkKeyRequest, 6}, addr[:]...)
	lkNeg := HandlePairingEvent(lkReq, store)
	if len(lkNeg) != 10 || lkNeg[1] != 0x0C || lkNeg[2] != 0x04 {
		t.Fatalf("expected Link Key Negative Reply, got %x", lkNeg)
	}

	// 4. Link Key Notification persists key, reloaded store serves positive Link Key Reply (opcode 0x040B).
	var key [16]byte
	for i := range key {
		key[i] = byte(i + 1)
	}
	lkNotif := append([]byte{hciPacketEvent, evtLinkKeyNotification, 23}, addr[:]...)
	lkNotif = append(lkNotif, key[:]...)
	lkNotif = append(lkNotif, 0x04) // key type
	_ = HandlePairingEvent(lkNotif, store)

	reloaded := NewLinkKeyStore(storePath)
	lkPos := HandlePairingEvent(lkReq, reloaded)
	if len(lkPos) != 26 || lkPos[1] != 0x0B || lkPos[2] != 0x04 || !bytes.Equal(lkPos[10:26], key[:]) {
		t.Fatalf("expected persisted Link Key Reply, got %x", lkPos)
	}
}

func TestAVDTPDisconnectReleasesStreamOnce(t *testing.T) {
	var transitions []bool
	sess := NewAVDTPSession(A2DPCodecRegistry{}, nil, func(active bool, _ CodecType) {
		transitions = append(transitions, active)
	})
	sess.HandleSignaling([]byte{0, avdtpSigSetConfiguration, seidSBC << 2, 4})
	sess.HandleSignaling([]byte{0, avdtpSigOpen})
	sess.HandleSignaling([]byte{0, avdtpSigStart})
	sess.HandleSignaling([]byte{0, avdtpSigStart})
	sess.endStream()
	sess.endStream()
	if len(transitions) != 2 || !transitions[0] || transitions[1] || sess.IsStreaming() {
		t.Fatalf("unexpected stream transitions: %v", transitions)
	}
}

func TestA2DPProducerSelectsAndWritesPCMThroughPlaybackController(t *testing.T) {
	eng, err := pcm.New(pcm.NewNullDriver(), pcm.Limits{OperationTimeout: time.Second})
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		ctx, cancel := context.WithTimeout(context.Background(), time.Second)
		defer cancel()
		_ = eng.Close(ctx)
	}()

	var activeCount int
	prod, err := NewA2DPProducer(func(active bool, _ CodecType) {
		if active {
			activeCount++
		}
	})
	if err != nil {
		t.Fatal(err)
	}
	format := pcm.Format{Rate: 44100, Channels: 2, Encoding: pcm.S16LE}
	ctrl, err := playback.New("boot_bt_test", eng, []playback.Registration{
		{Source: source.Bluetooth, Format: format, Producer: prod, Scope: "lab_candidate"},
	})
	if err != nil {
		t.Fatal(err)
	}
	prod.SetController(ctrl)

	prod.OnStreamState(true, CodecSBC)
	if idle, _ := prod.Idle(context.Background()); idle || activeCount != 1 {
		t.Fatalf("expected active A2DP producer after OnStreamState(true), idle=%v activeCount=%d", idle, activeCount)
	}
	prod.OnPCM(make([]byte, 512), 44100)
	prod.OnStreamState(false, CodecSBC)
	if idle, _ := prod.Idle(context.Background()); !idle {
		t.Fatalf("expected idle A2DP producer after OnStreamState(false)")
	}
}

func TestA2DPProducerKeepalivePreventsGapAndReleasesCleanly(t *testing.T) {
	eng, err := pcm.New(pcm.NewNullDriver(), pcm.Limits{OperationTimeout: time.Second})
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		ctx, cancel := context.WithTimeout(context.Background(), time.Second)
		defer cancel()
		_ = eng.Close(ctx)
	}()

	prod, err := NewA2DPProducer(nil)
	if err != nil {
		t.Fatal(err)
	}
	format := pcm.Format{Rate: 44100, Channels: 2, Encoding: pcm.S16LE}
	ctrl, err := playback.New("boot_bt_keepalive", eng, []playback.Registration{
		{Source: source.Bluetooth, Format: format, Producer: prod, Scope: "lab_candidate"},
	})
	if err != nil {
		t.Fatal(err)
	}
	prod.SetController(ctrl)

	recCtx, recCancel := context.WithTimeout(context.Background(), time.Second)
	defer recCancel()
	if _, err := ctrl.Reconcile(recCtx, time.Now().Add(time.Second)); err != nil {
		t.Fatal(err)
	}

	prod.OnStreamState(true, CodecSBC)
	prod.OnPCM(make([]byte, 512), 44100)
	time.Sleep(150 * time.Millisecond)

	during := eng.Snapshot()
	if during.Phase != "streaming" || during.AcceptedFrames < 2048 {
		t.Fatalf("expected keepalive PCM streaming (>=2048 frames), got phase=%s frames=%d", during.Phase, during.AcceptedFrames)
	}

	prod.OnStreamState(false, CodecSBC)
	snap := ctrl.Snapshot()
	if snap.Policy.Phase != "idle" || !snap.Policy.OutputKnown {
		t.Fatalf("expected clean release back to idle/known, got phase=%s known=%t", snap.Policy.Phase, snap.Policy.OutputKnown)
	}
}

func TestA2DPProducerForceStopPreemptsWithoutRestartingAirPlay(t *testing.T) {
	eng, err := pcm.New(pcm.NewNullDriver(), pcm.Limits{OperationTimeout: time.Second})
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		ctx, cancel := context.WithTimeout(context.Background(), time.Second)
		defer cancel()
		_ = eng.Close(ctx)
	}()

	var onActiveCalls []bool
	prod, err := NewA2DPProducer(func(active bool, _ CodecType) {
		onActiveCalls = append(onActiveCalls, active)
	})
	if err != nil {
		t.Fatal(err)
	}
	format := pcm.Format{Rate: 44100, Channels: 2, Encoding: pcm.S16LE}
	ctrl, err := playback.New("boot_bt_preempt", eng, []playback.Registration{
		{Source: source.Bluetooth, Format: format, Producer: prod, Scope: "lab_candidate"},
	})
	if err != nil {
		t.Fatal(err)
	}
	prod.SetController(ctrl)

	recCtx, recCancel := context.WithTimeout(context.Background(), time.Second)
	defer recCancel()
	if _, err := ctrl.Reconcile(recCtx, time.Now().Add(time.Second)); err != nil {
		t.Fatal(err)
	}

	prod.OnStreamState(true, CodecSBC)
	prod.OnPCM(make([]byte, 512), 44100)
	prod.ForceStop()

	snap := ctrl.Snapshot()
	if snap.Policy.Phase != "idle" || !snap.Policy.OutputKnown {
		t.Fatalf("expected ForceStop to release controller back to idle/known, got phase=%s known=%t", snap.Policy.Phase, snap.Policy.OutputKnown)
	}
	if len(onActiveCalls) != 1 || !onActiveCalls[0] {
		t.Fatalf("expected ForceStop NOT to invoke onActive(false), got calls=%v", onActiveCalls)
	}
	// Late PCM frames arriving while preempted must be ignored cleanly.
	prod.OnPCM(make([]byte, 512), 44100)
	if idle, _ := prod.Idle(context.Background()); !idle {
		t.Fatal("expected producer to stay idle after ForceStop")
	}

	// Next OnStreamState(true) clears preempted and resumes cleanly.
	prod.OnStreamState(true, CodecSBC)
	if len(onActiveCalls) != 2 || !onActiveCalls[1] {
		t.Fatalf("expected subsequent OnStreamState(true) to re-activate, got %v", onActiveCalls)
	}
	prod.OnStreamState(false, CodecSBC)
}
