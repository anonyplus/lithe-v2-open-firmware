//go:build linux

package bluetooth

import (
	"context"
	"errors"
	"fmt"
	"net"
	"os"
	"sync"
	"sync/atomic"
	"syscall"
	"time"
	"unsafe"
)

const (
	hciChannelUser  = 1
	ioctlHCIDevDown = 0x400448ca
)

// UserChannelConfig configures a Linux HCI_CHANNEL_USER A2DP Sink instance.
type UserChannelConfig struct {
	DevID           uint16
	ProxySocketPath string
	Name            string
	KeyStorePath    string
	Codecs          A2DPCodecRegistry
	OnPCM           func([]byte, int)
	OnState         func(bool, CodecType)
	OnVolume        func(pct int)
	OnPeerChange    func(connected bool, peerName, peerAddr, localAddr string)
	InitialVolume   int
	Discoverable    bool
	PinEnabled      bool
	Pin             string
}

type btPinPolicy struct {
	enabled bool
	pin     string
}

// UserChannelSink owns hci<DevID> exclusively via HCI_CHANNEL_USER, running
// BT 4.1 Secure Connections + SSP pairing and BR/EDR L2CAP/SDP/AVCTP/AVDTP.
type UserChannelSink struct {
	cfg        UserChannelConfig
	discovReq  chan bool
	enableReq  chan bool
	pinReq     chan btPinPolicy
	volReq     chan int
	nameReq    chan string
	suspendReq chan chan struct{}

	peerMu        sync.RWMutex
	peerConnected bool
	peerName      string
	peerAddr      string
	localAddr     string
	streaming     atomic.Bool
}

// IsStreaming reports whether the Bluetooth A2DP sink is currently streaming audio.
func (s *UserChannelSink) IsStreaming() bool {
	if s == nil {
		return false
	}
	return s.streaming.Load()
}

// NewUserChannelSink constructs a UserChannelSink for hci<cfg.DevID>.
func NewUserChannelSink(cfg UserChannelConfig) *UserChannelSink {
	return &UserChannelSink{
		cfg:        cfg,
		discovReq:  make(chan bool, 1),
		enableReq:  make(chan bool, 1),
		pinReq:     make(chan btPinPolicy, 1),
		volReq:     make(chan int, 1),
		nameReq:    make(chan string, 1),
		suspendReq: make(chan chan struct{}, 1),
	}
}

// PeerState returns the latest snapshot of any active Bluetooth Classic ACL peer and the local BD_ADDR.
func (s *UserChannelSink) PeerState() (connected bool, peerName, peerAddr, localAddr string) {
	if s == nil {
		return false, "", "", ""
	}
	s.peerMu.RLock()
	defer s.peerMu.RUnlock()
	return s.peerConnected, s.peerName, s.peerAddr, s.localAddr
}

// SuspendActiveStream sends AVDTP SUSPEND to any streaming A2DP peer on the Serve loop.
func (s *UserChannelSink) SuspendActiveStream() {
	if s == nil {
		return
	}
	done := make(chan struct{})
	select {
	case s.suspendReq <- done:
	case <-time.After(150 * time.Millisecond):
		return
	}
	select {
	case <-done:
	case <-time.After(250 * time.Millisecond):
	}
}

func sendLatest[T any](ch chan T, v T) error {
	for {
		select {
		case <-ch:
		default:
			select {
			case ch <- v:
				return nil
			default:
			}
		}
	}
}

// SetDiscoverable requests a live inquiry-scan update (thread-safe).
func (s *UserChannelSink) SetDiscoverable(discoverable bool) error {
	if s == nil {
		return nil
	}
	return sendLatest(s.discovReq, discoverable)
}

// SetEnabled requests a live HCI soft enable/disable toggle without closing HCI_CHANNEL_USER (thread-safe).
func (s *UserChannelSink) SetEnabled(enabled bool) error {
	if s == nil {
		return nil
	}
	return sendLatest(s.enableReq, enabled)
}

// SetPinPolicy updates the Bluetooth pairing PIN policy on the live controller (thread-safe).
func (s *UserChannelSink) SetPinPolicy(enabled bool, pin string) error {
	if s == nil {
		return nil
	}
	return sendLatest(s.pinReq, btPinPolicy{enabled: enabled, pin: pin})
}

// SetVolume updates the speaker volume advertised to connected AVRCP peers (thread-safe).
func (s *UserChannelSink) SetVolume(pct int) error {
	if s == nil {
		return nil
	}
	return sendLatest(s.volReq, clampPercent(pct))
}

// SetLocalName updates the Bluetooth Classic local name and EIR on the live controller (thread-safe).
func (s *UserChannelSink) SetLocalName(name string) error {
	if s == nil {
		return nil
	}
	return sendLatest(s.nameReq, name)
}

type fdHCITransport struct {
	fd int
}

func (t *fdHCITransport) WritePacket(pkt []byte) error {
	for attempts := 0; attempts < 5; attempts++ {
		n, err := syscall.Write(t.fd, pkt)
		if err == syscall.EINTR || err == syscall.EAGAIN {
			time.Sleep(5 * time.Millisecond)
			continue
		}
		if err != nil {
			return err
		}
		if n != len(pkt) {
			return fmt.Errorf("short HCI write %d/%d", n, len(pkt))
		}
		return nil
	}
	return errors.New("HCI write interrupted/timed out")
}

func bringHCIDevDown(devID uint16) error {
	if !hciDevIsUp(devID) {
		return nil
	}
	rfd, err := syscall.Socket(afBluetooth, syscall.SOCK_RAW, btProtoHCI)
	if err != nil {
		return fmt.Errorf("open AF_BLUETOOTH socket: %w", err)
	}
	defer syscall.Close(rfd)

	var lastErrno syscall.Errno
	for deadline := time.Now().Add(1500 * time.Millisecond); time.Now().Before(deadline); {
		if !hciDevIsUp(devID) {
			return nil
		}
		_, _, errno := syscall.Syscall(syscall.SYS_IOCTL, uintptr(rfd), uintptr(ioctlHCIDevDown), uintptr(devID))
		if errno == 0 || errno == syscall.EALREADY {
			break
		}
		lastErrno = errno
		if errno != syscall.EBUSY && errno != syscall.EAGAIN {
			return fmt.Errorf("HCIDEVDOWN hci%d: %w", devID, errno)
		}
		time.Sleep(50 * time.Millisecond)
	}
	for deadline := time.Now().Add(500 * time.Millisecond); time.Now().Before(deadline); {
		if !hciDevIsUp(devID) {
			return nil
		}
		time.Sleep(20 * time.Millisecond)
	}
	if hciDevIsUp(devID) && lastErrno != 0 {
		return fmt.Errorf("HCIDEVDOWN hci%d: %w", devID, lastErrno)
	}
	return nil
}

type proxyHCITransport struct {
	mu   sync.Mutex
	conn net.Conn
}

func (p *proxyHCITransport) WritePacket(pkt []byte) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	_ = p.conn.SetWriteDeadline(time.Now().Add(500 * time.Millisecond))
	return WriteFramedPacket(p.conn, pkt)
}

func openHCITransport(ctx context.Context, devID uint16, proxySocketPath string) (hciTransport, func(time.Duration) ([]byte, error), func(), bool, error) {
	if proxySocketPath != "" {
		var conn net.Conn
		var dialErr error
		for deadline := time.Now().Add(2 * time.Second); time.Now().Before(deadline) && ctx.Err() == nil; {
			conn, dialErr = net.DialTimeout("unix", proxySocketPath, 500*time.Millisecond)
			if dialErr == nil {
				break
			}
			time.Sleep(100 * time.Millisecond)
		}
		if conn != nil {
			fr := newFramedReader(conn)
			readPkt := func(timeout time.Duration) ([]byte, error) {
				if ctx.Err() != nil {
					return nil, ctx.Err()
				}
				if timeout <= 0 {
					timeout = 100 * time.Millisecond
				}
				_ = conn.SetReadDeadline(time.Now().Add(timeout))
				pkt, err := fr.next()
				if err != nil {
					if ne, ok := err.(net.Error); ok && ne.Timeout() {
						return nil, nil
					}
					return nil, err
				}
				return pkt, nil
			}
			return &proxyHCITransport{conn: conn}, readPkt, func() { _ = conn.Close() }, true, nil
		}
		if err := ctx.Err(); err != nil {
			return nil, nil, nil, false, err
		}
		return nil, nil, nil, false, fmt.Errorf("bt user: connect to HCI proxy %s: %w", proxySocketPath, dialErr)
	}

	if err := bringHCIDevDown(devID); err != nil {
		return nil, nil, nil, false, err
	}
	fd, err := syscall.Socket(afBluetooth, syscall.SOCK_RAW, btProtoHCI)
	if err != nil {
		return nil, nil, nil, false, fmt.Errorf("open HCI_CHANNEL_USER socket: %w", err)
	}
	sa := rawSockaddrHCI{
		Family:  afBluetooth,
		Dev:     devID,
		Channel: hciChannelUser,
	}
	var bindErrno syscall.Errno
	for deadline := time.Now().Add(1500 * time.Millisecond); time.Now().Before(deadline); {
		_, _, errno := syscall.Syscall(
			syscall.SYS_BIND,
			uintptr(fd),
			uintptr(unsafe.Pointer(&sa)),
			unsafe.Sizeof(sa),
		)
		bindErrno = errno
		if errno == 0 || (errno != syscall.EBUSY && errno != syscall.EAGAIN) {
			break
		}
		time.Sleep(50 * time.Millisecond)
	}
	if bindErrno != 0 {
		_ = syscall.Close(fd)
		return nil, nil, nil, false, fmt.Errorf("bind HCI_CHANNEL_USER hci%d: %w", devID, bindErrno)
	}
	rcvTimeout := syscall.NsecToTimeval(100_000_000)
	if err := syscall.SetsockoptTimeval(fd, syscall.SOL_SOCKET, syscall.SO_RCVTIMEO, &rcvTimeout); err != nil {
		_ = syscall.Close(fd)
		return nil, nil, nil, false, fmt.Errorf("set HCI SO_RCVTIMEO: %w", err)
	}
	sndTimeout := syscall.NsecToTimeval(500_000_000)
	_ = syscall.SetsockoptTimeval(fd, syscall.SOL_SOCKET, syscall.SO_SNDTIMEO, &sndTimeout)

	buf := make([]byte, maxFramedHCIPkt)
	readPkt := func(_ time.Duration) ([]byte, error) {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		n, rErr := syscall.Read(fd, buf)
		if rErr == syscall.EAGAIN || rErr == syscall.EINTR {
			return nil, nil
		}
		if rErr != nil {
			return nil, rErr
		}
		if n <= 0 {
			return nil, nil
		}
		return buf[:n], nil
	}
	return &fdHCITransport{fd: fd}, readPkt, func() { _ = syscall.Close(fd) }, false, nil
}

// Serve uses the configured proxy, or owns HCI_CHANNEL_USER when no proxy was
// requested. It calls ready after initialization and processes traffic until
// the transport fails or ctx is cancelled.
func (s *UserChannelSink) Serve(ctx context.Context, ready func()) error {
	tx, readInitPkt, closeTransport, viaProxy, err := openHCITransport(ctx, s.cfg.DevID, s.cfg.ProxySocketPath)
	if err != nil {
		return err
	}
	defer closeTransport()

	store := NewLinkKeyStore(s.cfg.KeyStorePath)
	cfg := s.cfg
	select {
	case discov := <-s.discovReq:
		cfg.Discoverable = discov
	default:
	}
	select {
	case p := <-s.pinReq:
		cfg.PinEnabled = p.enabled
		cfg.Pin = p.pin
	default:
	}
	select {
	case v := <-s.volReq:
		cfg.InitialVolume = v
	default:
	}
	type btStateEv struct {
		streaming bool
		codec     CodecType
	}
	var stateChMu sync.Mutex
	stateClosed := false
	stateCh := make(chan btStateEv, 32)
	stateDone := make(chan struct{})
	go func() {
		defer close(stateDone)
		for ev := range stateCh {
			if cfg.OnState != nil {
				cfg.OnState(ev.streaming, ev.codec)
			}
		}
	}()
	stopStateWorker := func() {
		stateChMu.Lock()
		already := stateClosed
		if !already {
			stateClosed = true
			close(stateCh)
		}
		stateChMu.Unlock()
		<-stateDone
	}

	stack := NewUserStack(tx, UserStackConfig{
		Name:     cfg.Name,
		KeyStore: store,
		Codecs:   cfg.Codecs,
		OnPCM:    cfg.OnPCM,
		OnState: func(streaming bool, codec CodecType) {
			s.streaming.Store(streaming)
			if cfg.OnState == nil {
				return
			}
			stateChMu.Lock()
			closed := stateClosed
			dispatched := false
			if !closed {
				select {
				case stateCh <- btStateEv{streaming: streaming, codec: codec}:
					dispatched = true
				default:
				}
			}
			stateChMu.Unlock()
			if !dispatched && !closed {
				go cfg.OnState(streaming, codec)
			}
		},
		OnVolume: cfg.OnVolume,
		OnPeerChange: func(connected bool, peerName, peerAddr, localAddr string) {
			s.peerMu.Lock()
			s.peerConnected = connected
			s.peerName = peerName
			s.peerAddr = peerAddr
			s.localAddr = localAddr
			s.peerMu.Unlock()
			if cfg.OnPeerChange != nil {
				cfg.OnPeerChange(connected, peerName, peerAddr, localAddr)
			}
		},
		InitialVolume: cfg.InitialVolume,
		Discoverable:  cfg.Discoverable,
		PinEnabled:    cfg.PinEnabled,
		Pin:           cfg.Pin,
	})

	defer func() {
		stack.Shutdown()
		stopStateWorker()
		time.Sleep(50 * time.Millisecond)
	}()
	if viaProxy {
		// The proxy holds the shared radio open across service restarts.
		if err := stack.RunInitWarm(readInitPkt); err != nil {
			return fmt.Errorf("warm HCI initialization for hci%d: %w", cfg.DevID, err)
		}
	} else if err := stack.RunInit(readInitPkt); err != nil {
		return err
	}

	applyPending := func() error {
		select {
		case discov := <-s.discovReq:
			if err := stack.SetDiscoverable(discov); err != nil {
				fmt.Fprintf(os.Stderr, "bt user: SetDiscoverable(%t) err=%v\n", discov, err)
			}
		default:
		}
		select {
		case p := <-s.pinReq:
			if err := stack.ReconfigurePinMode(readInitPkt, p.enabled, p.pin); err != nil {
				return fmt.Errorf("bt user: change pairing mode: %w", err)
			}
		default:
		}
		select {
		case v := <-s.volReq:
			stack.SetVolume(v)
		default:
		}
		select {
		case name := <-s.nameReq:
			if err := stack.SetLocalName(name); err != nil {
				fmt.Fprintf(os.Stderr, "bt user: SetLocalName(%q) err=%v\n", name, err)
			}
		default:
		}
		select {
		case en := <-s.enableReq:
			if err := stack.SetEnabled(en); err != nil {
				fmt.Fprintf(os.Stderr, "bt user: SetEnabled(%t) err=%v\n", en, err)
			}
		default:
		}
		select {
		case done := <-s.suspendReq:
			stack.SuspendActiveStream()
			close(done)
		default:
		}
		return nil
	}

	if err := applyPending(); err != nil {
		return err
	}
	fmt.Fprintf(os.Stderr, "bt user: bound hci%d (proxy=%t, name=%q, keys=%d, discoverable=%t, pin_enabled=%t)\n",
		cfg.DevID, viaProxy, cfg.Name, len(store.Entries()), stack.cfg.Discoverable, stack.legacyPINMode)
	if ready != nil {
		ready()
	}

	for ctx.Err() == nil {
		if err := applyPending(); err != nil {
			return err
		}

		pkt, rErr := readInitPkt(100 * time.Millisecond)
		if rErr != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			return fmt.Errorf("read HCI_CHANNEL_USER hci%d: %w", s.cfg.DevID, rErr)
		}
		if len(pkt) > 0 {
			stack.HandlePacket(pkt)
		}
	}
	return ctx.Err()
}
