//go:build linux

package bridge

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"os"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"
	"unsafe"
)

const (
	ioctlTCGETS  = 0x5401
	ioctlTCSETS  = 0x5402
	ioctlTIOCEXCL = 0x540c
	baud115200   = 0x1002
	cbaudMask    = 0x100f
	cflagCRTSCTS = 0x80000000

	// uartRXReopenThreshold forces a clean close+reopen of /dev/ttyS0 well
	// before Marvell's 3.8.13-mrvl kernel hits its 4096-byte console UART RX
	// freeze bug.
	uartRXReopenThreshold = 2048

	// uartRXCounterPath persists cumulative UART RX bytes in tmpfs so the
	// preventive idle reboot budget survives speakerd restarts and OTAs while
	// resetting automatically to 0 on Linux kernel reboot.
	uartRXCounterPath = "/tmp/uart_rx_bytes"
)

// UARTPort is a sole-owner non-blocking Linux serial port wrapper configured
// for 115200 8N1 raw I/O against the V2 MCU (/dev/ttyS0).
type UARTPort struct {
	mu              sync.Mutex
	path            string
	file            *os.File
	fd              int
	rxBytes         atomic.Int64
	totalRXBytes    atomic.Int64
	lastPersistedRX atomic.Int64
	closed          atomic.Bool
}

func openRawUARTFile(path string) (*os.File, int, error) {
	f, err := os.OpenFile(path, os.O_RDWR|syscall.O_NOCTTY|syscall.O_NONBLOCK, 0)
	if err != nil {
		return nil, -1, err
	}
	fd := int(f.Fd())
	if err := syscall.Flock(fd, syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		_ = f.Close()
		return nil, -1, err
	}
	_, _, errno := syscall.Syscall(syscall.SYS_IOCTL, uintptr(fd), uintptr(ioctlTIOCEXCL), 0)
	if errno != 0 && errno != syscall.ENOTTY {
		_ = syscall.Flock(fd, syscall.LOCK_UN)
		_ = f.Close()
		return nil, -1, errno
	}
	var t syscall.Termios
	_, _, errno = syscall.Syscall(syscall.SYS_IOCTL, uintptr(fd), uintptr(ioctlTCGETS), uintptr(unsafe.Pointer(&t)))
	if errno != 0 {
		_ = syscall.Flock(fd, syscall.LOCK_UN)
		_ = f.Close()
		return nil, -1, errno
	}
	t.Iflag &^= syscall.IGNBRK | syscall.BRKINT | syscall.PARMRK | syscall.ISTRIP | syscall.INLCR | syscall.IGNCR | syscall.ICRNL | syscall.IXON | syscall.IXOFF | syscall.IXANY
	t.Oflag &^= syscall.OPOST
	t.Lflag &^= syscall.ECHO | syscall.ECHONL | syscall.ICANON | syscall.ISIG | syscall.IEXTEN
	t.Cflag &^= syscall.CSIZE | syscall.PARENB | syscall.PARODD | syscall.CSTOPB | cbaudMask | cflagCRTSCTS
	t.Cflag |= syscall.CS8 | syscall.CLOCAL | syscall.CREAD | baud115200
	t.Ispeed = 115200
	t.Ospeed = 115200
	t.Cc[syscall.VMIN] = 0
	t.Cc[syscall.VTIME] = 0
	_, _, errno = syscall.Syscall(syscall.SYS_IOCTL, uintptr(fd), uintptr(ioctlTCSETS), uintptr(unsafe.Pointer(&t)))
	if errno != 0 {
		_ = syscall.Flock(fd, syscall.LOCK_UN)
		_ = f.Close()
		return nil, -1, errno
	}
	return f, fd, nil
}

// OpenUART opens path with O_RDWR|O_NOCTTY|O_NONBLOCK, acquires an exclusive
// advisory flock + TIOCEXCL, and configures 115200 8N1 raw termios.
func OpenUART(path string) (*UARTPort, error) {
	if path == "" {
		return nil, errors.New("empty UART device path")
	}
	f, fd, err := openRawUARTFile(path)
	if err != nil {
		return nil, err
	}
	port := &UARTPort{path: path, file: f, fd: fd}
	if raw, err := os.ReadFile(uartRXCounterPath); err == nil {
		if prev, err := strconv.ParseInt(strings.TrimSpace(string(raw)), 10, 64); err == nil && prev > 0 {
			port.totalRXBytes.Store(prev)
			port.lastPersistedRX.Store(prev)
		}
	}
	return port, nil
}

func persistTotalRX(total int64) {
	_ = os.WriteFile(uartRXCounterPath, []byte(strconv.FormatInt(total, 10)), 0644)
}

func (p *UARTPort) recordRX(n int) {
	if p == nil || n <= 0 {
		return
	}
	p.rxBytes.Add(int64(n))
	total := p.totalRXBytes.Add(int64(n))
	last := p.lastPersistedRX.Load()
	if total-last >= 64 && p.lastPersistedRX.CompareAndSwap(last, total) {
		persistTotalRX(total)
	}
}

// TotalRXBytes returns the cumulative UART RX byte count observed since the last
// OS boot across speakerd restarts via tmpfs persistence.
func (p *UARTPort) TotalRXBytes() int64 {
	if p == nil {
		return 0
	}
	return p.totalRXBytes.Load()
}

// reopenIfNeeded transparently recycles the serial fd before cumulative RX
// bytes reach the Marvell 3.8.13-mrvl 4 KiB ttyS0 freeze threshold.
func (p *UARTPort) reopenIfNeeded() {
	if p == nil || p.closed.Load() || p.rxBytes.Load() < uartRXReopenThreshold {
		return
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.closed.Load() || p.rxBytes.Load() < uartRXReopenThreshold {
		return
	}
	prev := p.rxBytes.Load()
	_ = syscall.Flock(p.fd, syscall.LOCK_UN)
	_ = p.file.Close()
	f, fd, err := openRawUARTFile(p.path)
	if err != nil {
		fmt.Fprintf(os.Stderr, "uart reopen failed after %d rx bytes: %v\n", prev, err)
		return
	}
	p.file = f
	p.fd = fd
	p.rxBytes.Store(0)
	fmt.Fprintf(os.Stderr, "uart reopened %s after %d rx bytes\n", p.path, prev)
}

// Drain discards any buffered unread bytes before a new transaction.
func (p *UARTPort) Drain() {
	if p == nil || p.closed.Load() {
		return
	}
	p.reopenIfNeeded()
	var buf [256]byte
	for range 32 {
		n, err := syscall.Read(p.fd, buf[:])
		if n > 0 {
			p.recordRX(n)
		}
		if n <= 0 || err != nil {
			break
		}
	}
}

// ReadAvailable performs a non-blocking read of any currently buffered bytes
// from the UART port (up to 512 bytes) without waiting.
func (p *UARTPort) ReadAvailable() []byte {
	if p == nil || p.closed.Load() {
		return nil
	}
	p.reopenIfNeeded()
	var out []byte
	var buf [256]byte
	for len(out) < 512 {
		n, err := syscall.Read(p.fd, buf[:])
		if n > 0 {
			p.recordRX(n)
			out = append(out, buf[:n]...)
			continue
		}
		if err == syscall.EINTR {
			continue
		}
		break
	}
	return out
}

// waitAndDrainSetterReply waits up to timeout for the MCU's 16-byte Mailbox 112
// (`0x0070`) setter reply (discarding any preceding unsolicited/BT frames such as
// `0x00D1`) plus a short quiet window before the follow-up getter frame is sent.
func (p *UARTPort) waitAndDrainSetterReply(timeout time.Duration) {
	if p == nil || p.closed.Load() {
		return
	}
	deadline := time.Now().Add(timeout)
	var buf [256]byte
	var drained []byte
	lastRx := time.Time{}
	sawMailbox70 := false
	for time.Now().Before(deadline) {
		n, err := syscall.Read(p.fd, buf[:])
		if n > 0 {
			p.recordRX(n)
			drained = append(drained, buf[:n]...)
			lastRx = time.Now()
			fmt.Fprintf(os.Stderr, "uart setter-ack drain (%d): %x\n", n, buf[:n])
			if idx := bytes.Index(drained, []byte{0xAA, 0xAA, 0x02, 0x00, 0x70}); idx >= 0 && len(drained) >= idx+16 {
				sawMailbox70 = true
			}
			continue
		}
		if sawMailbox70 && !lastRx.IsZero() && time.Since(lastRx) >= 20*time.Millisecond {
			break
		}
		if err == syscall.EAGAIN || err == syscall.EINTR || n == 0 {
			time.Sleep(2 * time.Millisecond)
			continue
		}
		break
	}
}

// WriteAll writes a complete frame (e.g., startup handshake or LED state)
// within the given timeout.
func (p *UARTPort) WriteAll(data []byte, timeout time.Duration) error {
	if p == nil || p.closed.Load() {
		return os.ErrClosed
	}
	deadline := time.Now().Add(timeout)
	written := 0
	for written < len(data) {
		if time.Now().After(deadline) {
			return os.ErrDeadlineExceeded
		}
		n, err := syscall.Write(p.fd, data[written:])
		if n > 0 {
			written += n
			continue
		}
		if err == syscall.EAGAIN || err == syscall.EINTR {
			time.Sleep(2 * time.Millisecond)
			continue
		}
		if err != nil {
			return err
		}
	}
	return nil
}

// NewExchangeStream returns a single-use Stream wrapper for bridge.Exchange.Run.
// Closing the wrapper ends that exchange without releasing the sole-owner UART fd.
func (p *UARTPort) NewExchangeStream() Stream {
	return &uartExchangeStream{port: p}
}

// Close releases the underlying serial port file descriptor.
func (p *UARTPort) Close() error {
	if p == nil || !p.closed.CompareAndSwap(false, true) {
		return nil
	}
	persistTotalRX(p.totalRXBytes.Load())
	_ = syscall.Flock(p.fd, syscall.LOCK_UN)
	return p.file.Close()
}

type uartExchangeStream struct {
	port     *UARTPort
	mu       sync.Mutex
	deadline time.Time
	closed   atomic.Bool
}

func (s *uartExchangeStream) SetDeadline(t time.Time) error {
	s.mu.Lock()
	s.deadline = t
	s.mu.Unlock()
	return nil
}

func (s *uartExchangeStream) currentDeadline() time.Time {
	s.mu.Lock()
	d := s.deadline
	s.mu.Unlock()
	return d
}

func (s *uartExchangeStream) Read(p []byte) (int, error) {
	if len(p) == 0 {
		return 0, nil
	}
	for {
		if s.closed.Load() || s.port.closed.Load() {
			return 0, io.ErrClosedPipe
		}
		if d := s.currentDeadline(); !d.IsZero() && !time.Now().Before(d) {
			return 0, os.ErrDeadlineExceeded
		}
		n, err := syscall.Read(s.port.fd, p)
		if n > 0 {
			s.port.recordRX(n)
			fmt.Fprintf(os.Stderr, "uart rx (%d): %x\n", n, p[:n])
			return n, nil
		}
		if err == syscall.EAGAIN || err == syscall.EINTR || n == 0 {
			time.Sleep(2 * time.Millisecond)
			continue
		}
		return 0, err
	}
}

func (s *uartExchangeStream) Write(p []byte) (int, error) {
	if len(p) == 0 {
		return 0, nil
	}
	for {
		if s.closed.Load() || s.port.closed.Load() {
			return 0, io.ErrClosedPipe
		}
		if d := s.currentDeadline(); !d.IsZero() && !time.Now().Before(d) {
			return 0, os.ErrDeadlineExceeded
		}
		n, err := syscall.Write(s.port.fd, p)
		if n > 0 {
			if n == len(p) && len(p) == 16 && p[0] == 0xAA && p[1] == 0xAA && p[3] == 0x00 && p[4] == 0x70 && p[10] == 0x00 && p[11] == 0x04 {
				wait := 250 * time.Millisecond
				if p[13] == 0x20 {
					wait = 600 * time.Millisecond
				}
				s.port.waitAndDrainSetterReply(wait)
			}
			return n, nil
		}
		if err == syscall.EAGAIN || err == syscall.EINTR {
			time.Sleep(2 * time.Millisecond)
			continue
		}
		fmt.Fprintf(os.Stderr, "uart write err=%v (n=%d)\n", err, n)
		return 0, err
	}
}

func (s *uartExchangeStream) Close() error {
	s.closed.Store(true)
	return nil
}
