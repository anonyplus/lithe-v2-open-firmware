//go:build linux

package bluetooth

import (
	"context"
	"fmt"
	"os"
	"sync"
	"syscall"
	"unsafe"
)

// rawSockaddrL2 matches Linux struct sockaddr_l2 (bluetooth/l2cap.h).
type rawSockaddrL2 struct {
	Family   uint16
	PSM      uint16
	BDAddr   [6]byte
	CID      uint16
	AddrType uint8
	_        byte
}

// A2DPSinkServer listens on Linux L2CAP PSM 0x0001 (SDP) and PSM 0x0019 (AVDTP)
// so phones can discover, negotiate (SBC / AAC / LDAC), and stream audio directly
// to speakerd without requiring BlueZ/bluez-alsa.
type A2DPSinkServer struct {
	codecs  A2DPCodecRegistry
	onPCM   func([]byte, int)
	onState func(bool, CodecType)

	mu       sync.Mutex
	sessions map[[6]byte]*AVDTPSession
}

// NewA2DPSinkServer creates a pure-Go Linux L2CAP A2DP Sink server.
func NewA2DPSinkServer(codecs A2DPCodecRegistry, onPCM func([]byte, int), onState func(bool, CodecType)) *A2DPSinkServer {
	return &A2DPSinkServer{
		codecs:   codecs,
		onPCM:    onPCM,
		onState:  onState,
		sessions: make(map[[6]byte]*AVDTPSession),
	}
}

// Serve binds L2CAP SDP and AVDTP sockets and serves connections until ctx is cancelled.
func (s *A2DPSinkServer) Serve(ctx context.Context, ready func()) error {
	sdpFD, err := listenL2CAP(psmSDP, -1)
	if err != nil {
		return fmt.Errorf("listen L2CAP SDP (PSM 0x0001): %w", err)
	}
	avdtpFD, err := listenL2CAP(psmAVDTP, 1)
	if err != nil {
		_ = syscall.Close(sdpFD)
		return fmt.Errorf("listen L2CAP AVDTP (PSM 0x0019): %w", err)
	}

	defer syscall.Close(sdpFD)
	defer syscall.Close(avdtpFD)
	ready()
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	errs := make(chan error, 2)

	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		errs <- s.acceptLoop(ctx, cancel, sdpFD, s.handleSDPConn)
	}()
	go func() {
		defer wg.Done()
		errs <- s.acceptLoop(ctx, cancel, avdtpFD, s.handleAVDTPConn)
	}()
	err = <-errs
	cancel()
	wg.Wait()
	return err
}

func listenL2CAP(psm uint16, secLevel int) (int, error) {
	fd, err := syscall.Socket(afBluetooth, syscall.SOCK_SEQPACKET, btProtoL2CAP)
	if err != nil {
		return -1, err
	}
	_ = syscall.SetsockoptInt(fd, syscall.SOL_SOCKET, syscall.SO_REUSEADDR, 1)
	sa := rawSockaddrL2{
		Family: afBluetooth,
		PSM:    psm,
	}
	_, _, errno := syscall.Syscall(
		syscall.SYS_BIND,
		uintptr(fd),
		uintptr(unsafe.Pointer(&sa)),
		unsafe.Sizeof(sa),
	)
	if errno != 0 {
		_ = syscall.Close(fd)
		return -1, errno
	}
	if secLevel >= 0 {
		if err := syscall.SetsockoptString(fd, solBluetooth, btSecurity, string([]byte{byte(secLevel), 0})); err != nil {
			fmt.Fprintf(os.Stderr, "bt l2cap: setsockopt BT_SECURITY psm=0x%04x level=%d err=%v\n", psm, secLevel, err)
		}
	}
	if err := syscall.Listen(fd, 4); err != nil {
		_ = syscall.Close(fd)
		return -1, err
	}
	if err := setL2CAPTimeouts(fd); err != nil {
		_ = syscall.Close(fd)
		return -1, err
	}
	return fd, nil
}

func setL2CAPTimeouts(fd int) error {
	timeout := syscall.NsecToTimeval(250_000_000)
	if err := syscall.SetsockoptTimeval(fd, syscall.SOL_SOCKET, syscall.SO_RCVTIMEO, &timeout); err != nil {
		return err
	}
	return syscall.SetsockoptTimeval(fd, syscall.SOL_SOCKET, syscall.SO_SNDTIMEO, &timeout)
}

func (s *A2DPSinkServer) acceptLoop(ctx context.Context, cancel context.CancelFunc, listenFD int, handler func(context.Context, int, [6]byte)) error {
	var connections sync.WaitGroup
	defer func() { cancel(); connections.Wait() }()
	for ctx.Err() == nil {
		var sa rawSockaddrL2
		saLen := uint32(unsafe.Sizeof(sa))
		connFD, _, errno := syscall.Syscall(
			syscall.SYS_ACCEPT,
			uintptr(listenFD),
			uintptr(unsafe.Pointer(&sa)),
			uintptr(unsafe.Pointer(&saLen)),
		)
		if errno == syscall.EAGAIN || errno == syscall.EINTR {
			continue
		}
		if errno != 0 {
			// Tell Serve to cancel this listener and its accepted connections.
			// Ownership remains here until each connection has stopped.
			return fmt.Errorf("accept L2CAP: %w", errno)
		}
		fd := int(connFD)
		if err := setL2CAPTimeouts(fd); err != nil {
			_ = syscall.Close(fd)
			continue
		}
		connections.Go(func() { handler(ctx, fd, sa.BDAddr) })
	}
	return ctx.Err()
}

func (s *A2DPSinkServer) handleSDPConn(ctx context.Context, fd int, peer [6]byte) {
	defer syscall.Close(fd)
	fmt.Fprintf(os.Stderr, "bt l2cap: SDP connection from %s\n", formatBDAddr(peer))
	buf := make([]byte, 4096)
	for ctx.Err() == nil {
		n, err := syscall.Read(fd, buf)
		if err == syscall.EAGAIN || err == syscall.EINTR {
			continue
		}
		if err != nil || n <= 0 {
			return
		}
		resp := HandleSDPPDU(buf[:n])
		fmt.Fprintf(os.Stderr, "bt sdp: req pdu=0x%02x len=%d data=%v -> resp=%dB\n", buf[0], n, buf[:min(n, 24)], len(resp))
		if len(resp) > 0 {
			_, _ = syscall.Write(fd, resp)
		}
	}
}

func (s *A2DPSinkServer) handleAVDTPConn(ctx context.Context, fd int, peer [6]byte) {
	defer syscall.Close(fd)
	s.mu.Lock()
	sess, exists := s.sessions[peer]
	isMedia := exists && sess.isOpen()
	if !exists {
		sess = NewAVDTPSession(s.codecs, s.onPCM, s.onState)
		s.sessions[peer] = sess
	}
	s.mu.Unlock()

	buf := make([]byte, 4096)
	if isMedia {
		fmt.Fprintf(os.Stderr, "bt l2cap: AVDTP media channel opened by %s\n", formatBDAddr(peer))
		defer func() {
			fmt.Fprintf(os.Stderr, "bt l2cap: AVDTP media channel closed by %s\n", formatBDAddr(peer))
			sess.endStream()
		}()
		for ctx.Err() == nil {
			n, err := syscall.Read(fd, buf)
			if err == syscall.EAGAIN || err == syscall.EINTR {
				continue
			}
			if err != nil || n <= 0 {
				return
			}
			_ = sess.HandleMediaPacket(buf[:n])
		}
	}

	fmt.Fprintf(os.Stderr, "bt l2cap: AVDTP signaling connection from %s\n", formatBDAddr(peer))
	defer func() {
		fmt.Fprintf(os.Stderr, "bt l2cap: AVDTP signaling closed by %s\n", formatBDAddr(peer))
		sess.endStream()
		s.mu.Lock()
		if s.sessions[peer] == sess {
			delete(s.sessions, peer)
		}
		s.mu.Unlock()
	}()
	for ctx.Err() == nil {
		n, err := syscall.Read(fd, buf)
		if err == syscall.EAGAIN || err == syscall.EINTR {
			continue
		}
		if err != nil || n <= 0 {
			return
		}
		if n >= 2 && (buf[0]&0x03) == avdtpMsgCommand {
			fmt.Fprintf(os.Stderr, "bt avdtp: sig=0x%02x from %s (%dB)\n", buf[1]&0x3F, formatBDAddr(peer), n)
		}
		resp := sess.HandleSignaling(buf[:n])
		if len(resp) > 0 {
			_, _ = syscall.Write(fd, resp)
		}
	}
}
