//go:build linux

package bluetooth

import (
	"context"
	"errors"
	"fmt"
	"net"
	"os"
	"sync"
	"syscall"
	"time"
	"unsafe"
)

// RunHCIProxy owns HCI_CHANNEL_USER on hci<devID> continuously and exposes it
// over a length-prefixed Unix stream socket. Restarting speakerd only swaps the
// Unix client connection and never calls mbt_close() in bt8xxx.ko.
func RunHCIProxy(ctx context.Context, devID uint16, socketPath string) error {
	if socketPath == "" {
		return errors.New("hci proxy: empty socket path")
	}
	if err := bringHCIDevDown(devID); err != nil {
		return err
	}
	fd, err := syscall.Socket(afBluetooth, syscall.SOCK_RAW, btProtoHCI)
	if err != nil {
		return fmt.Errorf("open HCI_CHANNEL_USER socket: %w", err)
	}
	defer syscall.Close(fd)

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
		return fmt.Errorf("bind HCI_CHANNEL_USER hci%d: %w", devID, bindErrno)
	}
	rcvTimeout := syscall.NsecToTimeval(100_000_000)
	if err := syscall.SetsockoptTimeval(fd, syscall.SOL_SOCKET, syscall.SO_RCVTIMEO, &rcvTimeout); err != nil {
		return fmt.Errorf("set HCI SO_RCVTIMEO: %w", err)
	}
	sndTimeout := syscall.NsecToTimeval(500_000_000)
	_ = syscall.SetsockoptTimeval(fd, syscall.SOL_SOCKET, syscall.SO_SNDTIMEO, &sndTimeout)

	_ = os.Remove(socketPath)
	ln, err := net.Listen("unix", socketPath)
	if err != nil {
		return fmt.Errorf("listen %s: %w", socketPath, err)
	}
	_ = os.Chmod(socketPath, 0600)
	defer func() {
		_ = ln.Close()
		_ = os.Remove(socketPath)
	}()

	var (
		clientMu     sync.Mutex
		activeClient net.Conn
		hciTx        = &fdHCITransport{fd: fd}
	)

	defer func() {
		clientMu.Lock()
		defer clientMu.Unlock()
		if activeClient != nil {
			_ = activeClient.Close()
			activeClient = nil
		}
	}()
	go func() {
		<-ctx.Done()
		_ = ln.Close()
		clientMu.Lock()
		if activeClient != nil {
			_ = activeClient.Close()
			activeClient = nil
		}
		clientMu.Unlock()
	}()

	readerDone := make(chan error, 1)
	go func() {
		var terminalErr error
		defer func() {
			readerDone <- terminalErr
			_ = ln.Close()
		}()
		buf := make([]byte, maxFramedHCIPkt)
		for ctx.Err() == nil {
			n, rErr := syscall.Read(fd, buf)
			if rErr == syscall.EAGAIN || rErr == syscall.EINTR {
				continue
			}
			if rErr != nil {
				if ctx.Err() == nil {
					terminalErr = fmt.Errorf("bt-hci-proxy: hci%d read: %w", devID, rErr)
				}
				return
			}
			if n <= 0 {
				continue
			}
			clientMu.Lock()
			c := activeClient
			clientMu.Unlock()
			if c != nil {
				_ = c.SetWriteDeadline(time.Now().Add(500 * time.Millisecond))
				if err := WriteFramedPacket(c, buf[:n]); err != nil {
					_ = c.Close()
				}
			}
		}
	}()

	fmt.Fprintf(os.Stderr, "bt-hci-proxy: holding HCI_CHANNEL_USER on hci%d -> %s\n", devID, socketPath)

	for ctx.Err() == nil {
		conn, err := ln.Accept()
		if err != nil {
			if ctx.Err() != nil || errors.Is(err, net.ErrClosed) {
				break
			}
			return fmt.Errorf("bt-hci-proxy accept: %w", err)
		}

		clientMu.Lock()
		prev := activeClient
		activeClient = conn
		clientMu.Unlock()
		if prev != nil {
			_ = prev.Close()
		}

		go func(c net.Conn) {
			defer func() {
				_ = c.Close()
				clientMu.Lock()
				if activeClient == c {
					activeClient = nil
				}
				clientMu.Unlock()
			}()
			rxBuf := make([]byte, maxFramedHCIPkt)
			for ctx.Err() == nil {
				pkt, err := ReadFramedPacket(c, rxBuf)
				if err != nil {
					return
				}
				clientMu.Lock()
				if activeClient != c {
					clientMu.Unlock()
					return
				}
				wErr := hciTx.WritePacket(pkt)
				clientMu.Unlock()
				if wErr != nil {
					fmt.Fprintf(os.Stderr, "bt-hci-proxy: hci%d write error: %v\n", devID, wErr)
					return
				}
			}
		}(conn)
	}

	if err := <-readerDone; err != nil {
		return err
	}
	return ctx.Err()
}
