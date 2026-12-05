package bluetooth

import (
	"encoding/binary"
	"errors"
	"fmt"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

const (
	evtConnectionComplete          = 0x03
	evtConnectionRequest           = 0x04
	evtDisconnectionComplete       = 0x05
	evtAuthenticationComplete      = 0x06
	evtRemoteNameRequestComplete   = 0x07
	evtEncryptionChange            = 0x08
	evtReadRemoteSupportedFeatures = 0x0B
	evtNumberOfCompletedPackets    = 0x13
	evtReadRemoteExtendedFeatures  = 0x23
	evtSimplePairingComplete       = 0x36

	defaultACLMaxLen    = 1021
	defaultACLTotalPkts = 7
)

type hciTransport interface {
	WritePacket(pkt []byte) error
}

// UserStackConfig configures the pure-Go HCI_CHANNEL_USER BR/EDR A2DP sink engine.
type UserStackConfig struct {
	Name          string
	KeyStore      *LinkKeyStore
	Codecs        A2DPCodecRegistry
	OnPCM         func([]byte, int)
	OnState       func(bool, CodecType)
	OnVolume      func(pct int)
	OnPeerChange  func(connected bool, peerName, peerAddr, localAddr string)
	InitialVolume int
	Discoverable  bool
	PinEnabled    bool
	Pin           string
}

type queuedACL struct {
	handle uint16
	pkt    []byte
}

type userACLConn struct {
	handle        uint16
	addr          [6]byte
	name          string
	nameRequested bool
	nextCID       uint16
	nextSigID     byte
	inFlight      int
	usedStoredKey bool
	encrypted     bool
	channels      map[uint16]*l2capChannel
	avdtp         *AVDTPSession
	avctp         *AVCTPSession

	rxActive bool
	rxCID    uint16
	rxNeed   int
	rxBuf    []byte

	mediaMu     sync.Mutex
	mediaCh     chan []byte
	mediaClosed bool
	mediaDone   chan struct{}
	mediaPkts   atomic.Uint64
	mediaBytes  atomic.Uint64
}

func newUserACLConn(handle uint16, addr [6]byte, cfg UserStackConfig, volPct int) *userACLConn {
	var onVol func(int)
	if cfg.OnVolume != nil {
		peerStr := formatBDAddr(addr)
		baseCb := cfg.OnVolume
		onVol = func(pct int) {
			fmt.Fprintf(os.Stderr, "bt avrcp: peer=%s set volume=%d%%\n", peerStr, pct)
			baseCb(pct)
		}
	}
	c := &userACLConn{
		handle:    handle,
		addr:      addr,
		nextCID:   l2capMinDynCID,
		nextSigID: 1,
		channels:  make(map[uint16]*l2capChannel),
		avdtp:     NewAVDTPSession(cfg.Codecs, cfg.OnPCM, cfg.OnState),
		avctp:     NewAVCTPSessionWithOptions(volPct, onVol),
		mediaCh:   make(chan []byte, 64),
		mediaDone: make(chan struct{}),
	}
	go c.runMediaWorker()
	return c
}

func (c *userACLConn) runMediaWorker() {
	defer close(c.mediaDone)
	for rtp := range c.mediaCh {
		_ = c.avdtp.HandleMediaPacket(rtp)
		n := c.mediaPkts.Add(1)
		b := c.mediaBytes.Add(uint64(len(rtp)))
		if n == 1 || n%50 == 0 {
			fmt.Fprintf(os.Stderr, "bt a2dp: media rx peer=%s packets=%d bytes=%d\n",
				formatBDAddr(c.addr), n, b)
		}
	}
	if total := c.mediaPkts.Load(); total > 0 {
		fmt.Fprintf(os.Stderr, "bt a2dp: media rx done peer=%s packets=%d bytes=%d\n",
			formatBDAddr(c.addr), total, c.mediaBytes.Load())
	}
}

func (c *userACLConn) enqueueMedia(rtp []byte) {
	pktCopy := append([]byte(nil), rtp...)
	c.mediaMu.Lock()
	if c.mediaClosed || c.mediaCh == nil {
		c.mediaMu.Unlock()
		return
	}
	select {
	case c.mediaCh <- pktCopy:
	default:
		// Drop oldest queued packet under sink backpressure so real-time audio never stalls HCI.
		select {
		case <-c.mediaCh:
		default:
		}
		select {
		case c.mediaCh <- pktCopy:
		default:
		}
	}
	c.mediaMu.Unlock()
}

func (c *userACLConn) closeMediaWorker() {
	c.mediaMu.Lock()
	if !c.mediaClosed && c.mediaCh != nil {
		c.mediaClosed = true
		close(c.mediaCh)
	}
	c.mediaMu.Unlock()
	if c.mediaDone != nil {
		<-c.mediaDone
	}
	c.avdtp.endStream()
}

func (c *userACLConn) allocCID() uint16 {
	cid := c.nextCID
	c.nextCID++
	if c.nextCID < l2capMinDynCID {
		c.nextCID = l2capMinDynCID
	}
	return cid
}

func (c *userACLConn) allocSigID() byte {
	id := c.nextSigID
	if id == 0 {
		id = 1
	}
	c.nextSigID = id + 1
	if c.nextSigID == 0 {
		c.nextSigID = 1
	}
	return id
}

func (c *userACLConn) hasKind(k l2capChannelKind) bool {
	for _, ch := range c.channels {
		if ch.kind == k {
			return true
		}
	}
	return false
}

func (c *userACLConn) classifyPSM(psm uint16) (kind l2capChannelKind, localMTU uint16, rejectReason uint16) {
	switch psm {
	case psmSDP:
		return l2capChanSDP, 672, 0
	case psmAVCTP:
		return l2capChanAVCTP, 672, 0
	case psmAVDTP:
		hasSig := c.hasKind(l2capChanAVDTPSig)
		hasMedia := c.hasKind(l2capChanAVDTPMedia)
		if !hasSig {
			return l2capChanAVDTPSig, 672, 0
		}
		if c.avdtp.isOpen() && !hasMedia {
			return l2capChanAVDTPMedia, 1008, 0
		}
		return 0, 0, 0x0004 // No resources available
	default:
		return 0, 0, 0x0002 // PSM not supported
	}
}

// UserStack drives a BR/EDR Bluetooth controller directly over HCI_CHANNEL_USER
// (bypassing Linux MGMT and kernel L2CAP) with BT 4.1 Secure Connections support.
type UserStack struct {
	tx  hciTransport
	cfg UserStackConfig

	enabled       bool
	legacyPINMode bool
	volumePct     int
	localAddr     string
	aclMTU        int
	aclTotalPkt   int
	txCredits     int
	txQueue       []queuedACL
	conns         map[uint16]*userACLConn
	pendingACL    *[6]byte
}

// NewUserStack constructs a UserStack writing HCI commands and ACL PDUs to tx.
func NewUserStack(tx hciTransport, cfg UserStackConfig) *UserStack {
	vol := cfg.InitialVolume
	if vol < 0 {
		vol = 50
	} else if vol > 100 {
		vol = 100
	}
	return &UserStack{
		tx:            tx,
		cfg:           cfg,
		enabled:       true,
		legacyPINMode: cfg.PinEnabled && cfg.Pin != "",
		volumePct:     vol,
		aclMTU:        defaultACLMaxLen,
		aclTotalPkt:   defaultACLTotalPkts,
		txCredits:     defaultACLTotalPkts,
		conns:         make(map[uint16]*userACLConn),
	}
}

// ACLLimits returns the negotiated controller ACL MTU and total packet buffer count.
func (s *UserStack) ACLLimits() (mtu, totalPkts int) {
	return s.aclMTU, s.aclTotalPkt
}

// InitStep describes one ordered HCI controller initialization command.
type InitStep struct {
	Name     string
	Opcode   uint16
	Packet   []byte
	Required bool
}

// InitSteps returns the ordered SD8887 initialization sequence derived from
// the stock working Bluedroid trace (SSP+SC when PIN is off, or Legacy PIN when enabled).
func (s *UserStack) InitSteps() []InitStep {
	scanEnable := byte(0x00)
	if s.enabled {
		scanEnable = s.activeScanEnable()
	}
	eirUUIDs := []uint16{0x110B, 0x110C, 0x110E, 0x1200}
	steps := []InitStep{
		{"HCI_Reset", opcodeReset, BuildHCIReset(), true},
		{"Read_Buffer_Size", opcodeReadBufferSize, BuildReadBufferSize(), false},
		{"Read_BD_ADDR", opcodeReadBDAddr, BuildReadBDAddr(), false},
		{"Host_Buffer_Size", opcodeHostBufferSize, BuildHostBufferSize(1691, 255, 20, 10), false},
	}
	if s.legacyPINMode {
		steps = append(steps,
			InitStep{"Write_Simple_Pairing_Mode", opcodeWriteSimplePair, BuildWriteSimplePairingMode(false), true},
		)
	} else {
		steps = append(steps,
			InitStep{"Write_Simple_Pairing_Mode", opcodeWriteSimplePair, BuildWriteSimplePairingMode(true), true},
			InitStep{"Write_LE_Host_Support", opcodeWriteLEHostSupport, BuildWriteLEHostSupport(1, 1), false},
			InitStep{"Write_Secure_Connections_Host_Support", opcodeWriteSecureConnHostSupport, BuildWriteSecureConnectionsHostSupport(true), true},
		)
	}
	steps = append(steps,
		InitStep{"Set_Event_Mask", opcodeSetEventMask, BuildSetEventMask(defaultUserEventMask), true},
		InitStep{"Write_Page_Scan_Type", opcodeWritePageScanType, BuildWritePageScanType(1), false},
		InitStep{"Write_Inquiry_Scan_Type", opcodeWriteInquiryScanType, BuildWriteInquiryScanType(1), false},
		InitStep{"Write_Class_of_Device", opcodeWriteClassOfDev, BuildWriteClassOfDevice(ClassOfDeviceLoudspeaker), true},
		InitStep{"Write_Page_Timeout", opcodeWritePageTimeout, BuildWritePageTimeout(0x2000), false},
		InitStep{"Write_Default_Link_Policy", opcodeWriteDefaultLinkPolicy, BuildWriteDefaultLinkPolicy(0x0007), false},
		InitStep{"Write_Local_Name", opcodeWriteLocalName, BuildWriteLocalName(s.cfg.Name), true},
		InitStep{"Write_EIR", opcodeWriteEIR, BuildWriteExtendedInquiryResponse(s.cfg.Name, eirUUIDs), true},
		InitStep{"Write_Current_IAC_LAP", opcodeWriteCurrentIACLAP, BuildWriteCurrentIACLAP(), false},
		InitStep{"Write_Inquiry_Scan_Activity", opcodeWriteInquiryScanActivity, BuildWriteInquiryScanActivity(0x0800, 0x0012), false},
		InitStep{"Write_Scan_Enable", opcodeWriteScanEnable, BuildWriteScanEnable(scanEnable), true},
	)
	return steps
}

// InitStepsWarm configures an open controller without disturbing its baseband
// state. Scanning resumes after all settings have been applied.
func (s *UserStack) InitStepsWarm() []InitStep {
	steps := []InitStep{{"Disable_Scan", opcodeWriteScanEnable, BuildWriteScanEnable(0), true}}
	if s.legacyPINMode {
		steps = append(steps, InitStep{"Disable_Secure_Connections_Host_Support",
			opcodeWriteSecureConnHostSupport, BuildWriteSecureConnectionsHostSupport(false), false})
	}
	return append(steps, s.InitSteps()[1:]...)
}

// RunInit executes the full controller initialization sequence synchronously via readPkt.
func (s *UserStack) RunInit(readPkt func(timeout time.Duration) ([]byte, error)) error {
	return s.runInitSteps(readPkt, s.InitSteps())
}

// RunInitWarm executes controller initialization without a cold HCI_Reset.
func (s *UserStack) RunInitWarm(readPkt func(timeout time.Duration) ([]byte, error)) error {
	return s.runInitSteps(readPkt, s.InitStepsWarm())
}

func (s *UserStack) runInitSteps(readPkt func(timeout time.Duration) ([]byte, error), steps []InitStep) error {
	if s.tx == nil || readPkt == nil {
		return errors.New("bt user: nil transport or reader")
	}
	s.txCredits = s.aclTotalPkt
	for _, step := range steps {
		if err := s.tx.WritePacket(step.Packet); err != nil {
			return fmt.Errorf("bt user: send %s: %w", step.Name, err)
		}
		pkt, status, err := s.awaitCommand(readPkt, step.Opcode, 2*time.Second)
		if err != nil {
			return fmt.Errorf("bt user: await %s: %w", step.Name, err)
		}
		if status != 0 {
			if step.Required {
				return fmt.Errorf("bt user: %s failed status=0x%02x", step.Name, status)
			}
			fmt.Fprintf(os.Stderr, "bt user: optional %s status=0x%02x (continuing)\n", step.Name, status)
			continue
		}
		if step.Opcode == opcodeReadBufferSize && len(pkt) >= 14 {
			aclLen := int(binary.LittleEndian.Uint16(pkt[7:9]))
			aclPkts := int(binary.LittleEndian.Uint16(pkt[10:12]))
			if aclLen >= 64 {
				s.aclMTU = aclLen
			}
			if aclPkts >= 1 {
				s.aclTotalPkt = aclPkts
				s.txCredits = aclPkts
			}
			fmt.Fprintf(os.Stderr, "bt user: Read_Buffer_Size aclMTU=%d aclTotalPkts=%d\n", s.aclMTU, s.aclTotalPkt)
		}
		if step.Opcode == opcodeReadBDAddr && len(pkt) >= 13 {
			var addr [6]byte
			copy(addr[:], pkt[7:13])
			s.localAddr = formatBDAddr(addr)
			s.notifyPeerChange()
		}
		if step.Opcode == opcodeWriteSecureConnHostSupport && step.Packet[4] == 1 {
			fmt.Fprintf(os.Stderr, "bt user: Secure Connections host support enabled (0x0C7A=1)\n")
		}
	}
	if s.legacyPINMode {
		fmt.Fprintf(os.Stderr, "bt user: legacy PIN pairing mode active on hci0 (pin_len=%d)\n", len(s.cfg.Pin))
	}
	return nil
}

func (s *UserStack) awaitCommand(readPkt func(timeout time.Duration) ([]byte, error), opcode uint16, limit time.Duration) ([]byte, byte, error) {
	deadline := time.Now().Add(limit)
	for time.Now().Before(deadline) {
		rem := time.Until(deadline)
		if rem > 200*time.Millisecond {
			rem = 200 * time.Millisecond
		}
		pkt, err := readPkt(rem)
		if err != nil {
			return nil, 0, err
		}
		if len(pkt) == 0 {
			continue
		}
		if st, done := commandResult(pkt, opcode); done {
			return pkt, st, nil
		}
	}
	return nil, 0, fmt.Errorf("timed out after %s for opcode 0x%04x", limit, opcode)
}

func (s *UserStack) activeScanEnable() byte {
	if s.cfg.Discoverable {
		return 0x03
	}
	return 0x02
}

// SetDiscoverable updates Inquiry+Page Scan (0x03) vs Page-Scan-only (0x02) when enabled.
func (s *UserStack) SetDiscoverable(discoverable bool) error {
	s.cfg.Discoverable = discoverable
	if !s.enabled {
		return nil
	}
	return s.sendCmd(BuildWriteScanEnable(s.activeScanEnable()))
}

// SetLocalName updates the Bluetooth Classic friendly name and EIR payload on a running controller.
func (s *UserStack) SetLocalName(name string) error {
	trimmed := strings.TrimSpace(name)
	if trimmed == "" {
		return errors.New("bt user: empty local name")
	}
	s.cfg.Name = trimmed
	if s.tx == nil {
		return nil
	}
	if err := s.sendCmd(BuildWriteLocalName(trimmed)); err != nil {
		return err
	}
	eirUUIDs := []uint16{0x110B, 0x110C, 0x110E, 0x1200}
	return s.sendCmd(BuildWriteExtendedInquiryResponse(trimmed, eirUUIDs))
}

// SetEnabled soft-toggles Bluetooth Classic availability over HCI without closing
// the HCI_CHANNEL_USER socket (keeping the shared SD8887 SDIO bus untouched).
func (s *UserStack) SetEnabled(enabled bool) error {
	s.enabled = enabled
	if !enabled {
		err := s.sendCmd(BuildWriteScanEnable(0x00))
		hadConns := len(s.conns) > 0
		for handle, conn := range s.conns {
			_ = s.sendCmd(BuildDisconnect(handle, 0x13))
			conn.closeMediaWorker()
			s.dropHandleTX(handle, conn.inFlight)
			delete(s.conns, handle)
		}
		s.txQueue = nil
		if hadConns {
			s.notifyPeerChange()
		}
		return err
	}
	return s.sendCmd(BuildWriteScanEnable(s.activeScanEnable()))
}

// SuspendActiveStream sends AVDTP SUSPEND on any currently streaming A2DP peer
// (used when AirPlay takes over the audio output) and returns the count suspended.
func (s *UserStack) SuspendActiveStream() int {
	suspended := 0
	for _, conn := range s.conns {
		if !conn.avdtp.IsStreaming() {
			continue
		}
		pdu := conn.avdtp.BuildSuspendCommand()
		if len(pdu) == 0 {
			continue
		}
		for _, ch := range conn.channels {
			if ch.kind == l2capChanAVDTPSig {
				s.queueL2CAPPDU(conn.handle, ch.remoteCID, pdu)
				fmt.Fprintf(os.Stderr, "bt avdtp: sent SUSPEND to peer=%s (AirPlay takeover)\n", formatBDAddr(conn.addr))
				suspended++
				break
			}
		}
	}
	return suspended
}

func (s *UserStack) notifyPeerChange() {
	if s.cfg.OnPeerChange == nil {
		return
	}
	var chosen *userACLConn
	for _, conn := range s.conns {
		if chosen == nil {
			chosen = conn
			continue
		}
		cStream := conn.avdtp.IsStreaming()
		kStream := chosen.avdtp.IsStreaming()
		if cStream != kStream {
			if cStream {
				chosen = conn
			}
			continue
		}
		if conn.handle < chosen.handle {
			chosen = conn
		}
	}
	if chosen == nil {
		s.cfg.OnPeerChange(false, "", "", s.localAddr)
		return
	}
	s.cfg.OnPeerChange(true, chosen.name, formatBDAddr(chosen.addr), s.localAddr)
}

// SetVolume updates the speaker volume reported to AVRCP peers and sends CHANGED notifications.
func (s *UserStack) SetVolume(pct int) {
	pct = clampPercent(pct)
	s.volumePct = pct
	for _, conn := range s.conns {
		pdu := conn.avctp.NotifyVolume(pct)
		if len(pdu) == 0 {
			continue
		}
		for _, ch := range conn.channels {
			if ch.kind == l2capChanAVCTP {
				s.queueL2CAPPDU(conn.handle, ch.remoteCID, pdu)
				fmt.Fprintf(os.Stderr, "bt avrcp: notify peer=%s volume=%d%%\n", formatBDAddr(conn.addr), pct)
				break
			}
		}
	}
}

// ReconfigurePinMode updates the Bluetooth static PIN policy and re-initializes the controller
// in-place over HCI_CHANNEL_USER if toggling between SSP+SC and Legacy PIN pairing modes.
func (s *UserStack) ReconfigurePinMode(readPkt func(timeout time.Duration) ([]byte, error), pinEnabled bool, pin string) error {
	s.cfg.PinEnabled = pinEnabled
	s.cfg.Pin = pin
	wantLegacy := pinEnabled && pin != ""
	if wantLegacy == s.legacyPINMode {
		return nil
	}
	hadConns := len(s.conns) > 0
	for handle, conn := range s.conns {
		_ = s.sendCmd(BuildDisconnect(handle, 0x13))
		conn.closeMediaWorker()
		s.dropHandleTX(handle, conn.inFlight)
		delete(s.conns, handle)
	}
	s.txQueue = nil
	if hadConns {
		s.notifyPeerChange()
	}
	s.pendingACL = nil
	s.legacyPINMode = wantLegacy
	if err := s.RunInitWarm(readPkt); err != nil {
		return err
	}
	fmt.Fprintf(os.Stderr, "bt user: switched pairing mode to legacy_pin=%t\n", wantLegacy)
	return nil
}

// Shutdown disables scanning, closes active connections and media workers cleanly.
func (s *UserStack) Shutdown() {
	s.pendingACL = nil
	_ = s.sendCmd(BuildWriteScanEnable(0x00))
	hadConns := len(s.conns) > 0
	for handle, conn := range s.conns {
		_ = s.sendCmd(BuildDisconnect(handle, 0x13))
		conn.closeMediaWorker()
		delete(s.conns, handle)
	}
	s.txQueue = nil
	if hadConns {
		s.notifyPeerChange()
	}
}

func (s *UserStack) sendCmd(pkt []byte) error {
	if s.tx == nil {
		return errors.New("bt user: nil transport")
	}
	return s.tx.WritePacket(pkt)
}

func (s *UserStack) queueL2CAPPDU(handle, cid uint16, payload []byte) {
	l2Frame := make([]byte, 4+len(payload))
	binary.LittleEndian.PutUint16(l2Frame[0:2], uint16(len(payload)))
	binary.LittleEndian.PutUint16(l2Frame[2:4], cid)
	copy(l2Frame[4:], payload)

	mtu := s.aclMTU
	if mtu < 16 {
		mtu = defaultACLMaxLen
	}
	pb := uint16(0x02 << 12)
	for off := 0; off < len(l2Frame); {
		end := off + mtu
		if end > len(l2Frame) {
			end = len(l2Frame)
		}
		chunk := l2Frame[off:end]
		pkt := make([]byte, 5+len(chunk))
		pkt[0] = hciPacketACL
		binary.LittleEndian.PutUint16(pkt[1:3], (handle&0x0FFF)|pb)
		binary.LittleEndian.PutUint16(pkt[3:5], uint16(len(chunk)))
		copy(pkt[5:], chunk)
		s.txQueue = append(s.txQueue, queuedACL{handle: handle, pkt: pkt})
		off = end
		pb = uint16(0x01 << 12)
	}
	s.flushTX()
}

func (s *UserStack) flushTX() {
	for s.txCredits > 0 && len(s.txQueue) > 0 {
		item := s.txQueue[0]
		if err := s.sendCmd(item.pkt); err != nil {
			fmt.Fprintf(os.Stderr, "bt user: ACL write error h=0x%04x: %v\n", item.handle, err)
			return
		}
		s.txQueue = s.txQueue[1:]
		s.txCredits--
		if conn := s.conns[item.handle]; conn != nil {
			conn.inFlight++
		}
	}
}

// HandlePacket processes one raw HCI event (0x04) or ACL data (0x02) packet.
func (s *UserStack) HandlePacket(pkt []byte) {
	if len(pkt) < 1 {
		return
	}
	switch pkt[0] {
	case hciPacketEvent:
		s.handleEvent(pkt)
	case hciPacketACL:
		s.handleACL(pkt)
	}
}

func (s *UserStack) handleEvent(pkt []byte) {
	if len(pkt) < 3 {
		return
	}
	ev := pkt[1]
	paramLen := int(pkt[2])
	if len(pkt) < 3+paramLen {
		return
	}
	params := pkt[3 : 3+paramLen]

	policy := PairingPolicy{
		AllowNewPairing: s.enabled && s.cfg.Discoverable,
		PinEnabled:      s.cfg.PinEnabled,
		Pin:             s.cfg.Pin,
	}
	if reply := HandlePairingEventWithPolicy(pkt, s.cfg.KeyStore, policy); len(reply) > 0 {
		if ev == evtLinkKeyRequest && len(params) >= 6 {
			var addr [6]byte
			copy(addr[:], params[:6])
			usedStored := binary.LittleEndian.Uint16(reply[1:3]) == opcodeLinkKeyRequestReply
			for _, conn := range s.conns {
				if conn.addr == addr {
					conn.usedStoredKey = usedStored
				}
			}
		}
		_ = s.sendCmd(reply)
		return
	}

	switch ev {
	case evtConnectionRequest:
		if len(params) < 10 {
			return
		}
		var addr [6]byte
		copy(addr[:], params[0:6])
		linkType := params[9]
		if !s.enabled || linkType != 0x01 || s.pendingACL != nil || len(s.conns) != 0 {
			fmt.Fprintf(os.Stderr, "bt hci: reject ConnectionRequest from %s (enabled=%t type=%d pending=%t active=%t)\n",
				formatBDAddr(addr), s.enabled, linkType, s.pendingACL != nil, len(s.conns) != 0)
			_ = s.sendCmd(BuildRejectConnectionRequest(addr, 0x0D))
			return
		}
		// Requests and controller events are handled on the same receive loop.
		// Reserve the slot until Accept fails or Connection Complete arrives.
		if err := s.sendCmd(BuildAcceptConnectionRequest(addr, 0x01)); err != nil {
			fmt.Fprintf(os.Stderr, "bt hci: accept ConnectionRequest from %s: %v\n", formatBDAddr(addr), err)
			return
		}
		s.pendingACL = &addr

	case evtCommandStatus:
		if status, done := commandResult(pkt, opcodeAcceptConnectionRequest); done && status != 0 {
			s.pendingACL = nil
		}

	case evtConnectionComplete:
		if len(params) < 11 {
			return
		}
		status := params[0]
		handle := binary.LittleEndian.Uint16(params[1:3])
		var addr [6]byte
		copy(addr[:], params[3:9])
		linkType := params[9]
		admitted := linkType == 0x01 && s.pendingACL != nil && *s.pendingACL == addr
		if admitted {
			s.pendingACL = nil
		}
		if status != 0 || linkType != 0x01 {
			fmt.Fprintf(os.Stderr, "bt hci: ConnectionComplete %s status=0x%02x type=%d\n", formatBDAddr(addr), status, linkType)
			return
		}
		if s.conns[handle] != nil {
			return
		}
		if !admitted || !s.enabled || len(s.conns) != 0 {
			_ = s.sendCmd(BuildDisconnect(handle, 0x13))
			return
		}
		conn := newUserACLConn(handle, addr, s.cfg, s.volumePct)
		if s.cfg.KeyStore != nil {
			conn.name = s.cfg.KeyStore.GetName(addr)
		}
		s.conns[handle] = conn
		fmt.Fprintf(os.Stderr, "bt hci: connected %s handle=0x%04x name=%q\n", formatBDAddr(addr), handle, conn.name)
		s.notifyPeerChange()
		_ = s.sendCmd(BuildWriteLinkPolicy(handle, 0x0007))
		_ = s.sendCmd(BuildChangeConnectionPacketType(handle, 0xCC18))
		_ = s.sendCmd(BuildReadRemoteSupportedFeatures(handle))
		if !conn.nameRequested {
			conn.nameRequested = true
			_ = s.sendCmd(BuildRemoteNameRequest(addr))
		}

	case evtRemoteNameRequestComplete:
		if len(params) < 7 {
			return
		}
		status := params[0]
		var addr [6]byte
		copy(addr[:], params[1:7])
		if status != 0 {
			fmt.Fprintf(os.Stderr, "bt hci: Remote_Name_Request %s status=0x%02x\n", formatBDAddr(addr), status)
			return
		}
		name := parseHCIName(params[7:])
		if name == "" {
			return
		}
		fmt.Fprintf(os.Stderr, "bt hci: peer %s name=%q\n", formatBDAddr(addr), name)
		if s.cfg.KeyStore != nil {
			_ = s.cfg.KeyStore.SetName(addr, name)
		}
		updated := false
		for _, conn := range s.conns {
			if conn.addr == addr && conn.name != name {
				conn.name = name
				updated = true
			}
		}
		if updated {
			s.notifyPeerChange()
		}

	case evtReadRemoteSupportedFeatures:
		if len(params) >= 3 && params[0] == 0 {
			handle := binary.LittleEndian.Uint16(params[1:3])
			_ = s.sendCmd(BuildReadRemoteExtendedFeatures(handle, 1))
		}

	case evtReadRemoteExtendedFeatures:
		if len(params) >= 5 && params[0] == 0 {
			handle := binary.LittleEndian.Uint16(params[1:3])
			page, maxPage := params[3], params[4]
			if page == 1 && maxPage >= 2 {
				_ = s.sendCmd(BuildReadRemoteExtendedFeatures(handle, 2))
			}
		}

	case evtSimplePairingComplete:
		if len(params) >= 7 {
			var addr [6]byte
			copy(addr[:], params[1:7])
			fmt.Fprintf(os.Stderr, "bt hci: Simple_Pairing_Complete %s status=%d\n", formatBDAddr(addr), params[0])
		}

	case evtEncryptionChange:
		if len(params) >= 4 {
			status := params[0]
			handle := binary.LittleEndian.Uint16(params[1:3])
			enabled := params[3]
			if conn := s.conns[handle]; conn != nil {
				conn.encrypted = (status == 0 && enabled != 0)
			}
			fmt.Fprintf(os.Stderr, "bt hci: Encryption_Change handle=0x%04x status=%d enabled=%d\n", handle, status, enabled)
		}

	case evtAuthenticationComplete:
		if len(params) >= 3 {
			status := params[0]
			handle := binary.LittleEndian.Uint16(params[1:3])
			fmt.Fprintf(os.Stderr, "bt hci: Authentication_Complete handle=0x%04x status=0x%02x\n", handle, status)
			if conn := s.conns[handle]; conn != nil && (status == 0x05 || status == 0x06) && conn.usedStoredKey && !conn.encrypted {
				s.evictStaleKey(conn)
			}
		}

	case evtDisconnectionComplete:
		if len(params) < 4 {
			return
		}
		status := params[0]
		if status != 0 {
			return
		}
		handle := binary.LittleEndian.Uint16(params[1:3])
		reason := params[3]
		conn := s.conns[handle]
		if conn != nil {
			if (reason == 0x05 || reason == 0x06) && conn.usedStoredKey && !conn.encrypted {
				s.evictStaleKey(conn)
			}
			conn.closeMediaWorker()
			s.dropHandleTX(handle, conn.inFlight)
			delete(s.conns, handle)
			fmt.Fprintf(os.Stderr, "bt hci: disconnected %s handle=0x%04x status=0x%02x reason=0x%02x\n",
				formatBDAddr(conn.addr), handle, status, reason)
			s.notifyPeerChange()
		} else {
			s.dropHandleTX(handle, 0)
			fmt.Fprintf(os.Stderr, "bt hci: disconnected handle=0x%04x status=0x%02x reason=0x%02x\n",
				handle, status, reason)
		}
		s.flushTX()

	case evtNumberOfCompletedPackets:
		if len(params) < 1 {
			return
		}
		numHandles := int(params[0])
		if len(params) < 1+numHandles*4 {
			return
		}
		for i := 0; i < numHandles; i++ {
			handle := binary.LittleEndian.Uint16(params[1+2*i : 3+2*i])
			completed := int(binary.LittleEndian.Uint16(params[1+2*numHandles+2*i : 3+2*numHandles+2*i]))
			s.txCredits += completed
			if s.txCredits > s.aclTotalPkt {
				s.txCredits = s.aclTotalPkt
			}
			if conn := s.conns[handle]; conn != nil {
				conn.inFlight -= completed
				if conn.inFlight < 0 {
					conn.inFlight = 0
				}
			}
		}
		s.flushTX()
	}
}

func (s *UserStack) evictStaleKey(conn *userACLConn) {
	conn.usedStoredKey = false
	if s.cfg.KeyStore != nil {
		if err := s.cfg.KeyStore.Delete(conn.addr); err == nil {
			fmt.Fprintf(os.Stderr, "bt hci: evicted stale link key for %s after auth/key failure\n", formatBDAddr(conn.addr))
		}
	}
}

func (s *UserStack) dropHandleTX(handle uint16, inFlight int) {
	kept := s.txQueue[:0]
	for _, item := range s.txQueue {
		if item.handle != handle {
			kept = append(kept, item)
		}
	}
	s.txQueue = kept
	if inFlight > 0 {
		s.txCredits += inFlight
		if s.txCredits > s.aclTotalPkt {
			s.txCredits = s.aclTotalPkt
		}
	}
}

func (s *UserStack) handleACL(pkt []byte) {
	if len(pkt) < 5 {
		return
	}
	hdr := binary.LittleEndian.Uint16(pkt[1:3])
	handle := hdr & 0x0FFF
	pb := (hdr >> 12) & 0x03
	aclLen := int(binary.LittleEndian.Uint16(pkt[3:5]))
	if len(pkt) < 5+aclLen {
		return
	}
	data := pkt[5 : 5+aclLen]
	conn := s.conns[handle]
	if conn == nil {
		return
	}

	switch pb {
	case 0x02, 0x00:
		if len(data) < 4 {
			return
		}
		l2Len := int(binary.LittleEndian.Uint16(data[0:2]))
		cid := binary.LittleEndian.Uint16(data[2:4])
		conn.rxActive = true
		conn.rxCID = cid
		conn.rxNeed = l2Len
		conn.rxBuf = append(conn.rxBuf[:0], data[4:]...)

	case 0x01:
		if !conn.rxActive {
			return
		}
		conn.rxBuf = append(conn.rxBuf, data...)

	default:
		return
	}

	if conn.rxActive && len(conn.rxBuf) >= conn.rxNeed {
		pdu := append([]byte(nil), conn.rxBuf[:conn.rxNeed]...)
		cid := conn.rxCID
		conn.rxActive = false
		conn.rxBuf = conn.rxBuf[:0]
		s.handleL2CAPPDU(conn, cid, pdu)
	}
}

func parseHCIName(raw []byte) string {
	if idx := strings.IndexByte(string(raw), 0); idx >= 0 {
		raw = raw[:idx]
	}
	return strings.TrimSpace(string(raw))
}
