// Package pcm provides audio buffering, rate control, pipeline DSP, and output driver abstraction.
package pcm

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"time"
)

var (
	ErrALSAConfig = errors.New("invalid ALSA driver configuration")
	ErrALSAStart  = errors.New("ALSA adapter process failed to start or connect")
)

// hwDevicePattern matches a literal ALSA hardware device "hw:C,D" where C and D
// are card and device numbers (0..31), or the lab test targets "lab-file" / "lab-full".
var hwDevicePattern = regexp.MustCompile(`^(hw:([0-9]|[12][0-9]|3[01]),([0-9]|[12][0-9]|3[01])|lab-file|lab-full)$`)

// ALSAConfig configures an ALSA-backed PCM output driver.
// It launches and supervises the dedicated C ALSA adapter binary (compiled from
// adapters/pcm/fixture.c + adapters/pcm/device_alsa.c) over a private local socket
// and exchanges framed PCM v1 or timed PCM v2 messages through StreamDriver.
type ALSAConfig struct {
	// Device is the target ALSA PCM identifier, e.g. "hw:0,0" (or "lab-file" in lab builds).
	Device string

	// AdapterBinary is the path to the compiled pcm-alsa-hw (or pcm-alsa-file) executable.
	// Defaults to "/bin/pcm-alsa-hw" when empty.
	AdapterBinary string

	// AdapterArgs are optional leading arguments passed to AdapterBinary before the
	// standard [socketPath, device, mode] arguments (used by test harnesses).
	AdapterArgs []string

	// AdapterEnv are optional environment variables appended to os.Environ() when
	// spawning AdapterBinary (used by test harnesses).
	AdapterEnv []string

	// Timed selects private PCM protocol v2 with CLOCK_MONOTONIC_RAW deadlines
	// and bounded rate correction ("timed") or strict boundary checking ("timed_uncorrected").
	// When false, uses untimed PCM protocol v1.
	Timed bool

	// Uncorrected disables bounded rate correction when Timed is true ("timed_uncorrected").
	Uncorrected bool

	// StartupTimeout bounds how long NewALSADriver waits for the adapter child
	// process to connect to the private IPC socket. Defaults to 3 seconds.
	StartupTimeout time.Duration
}

// ValidateALSADevice checks that device is a valid literal ALSA hw:C,D or lab target.
func ValidateALSADevice(device string) error {
	if !hwDevicePattern.MatchString(device) {
		return fmt.Errorf("%w: device %q must match hw:<card>,<device> (0..31)", ErrALSAConfig, device)
	}
	return nil
}

// ALSADriver implements Driver by supervising an isolated C ALSA output process
// connected over a private local socket and delegating wire framing to StreamDriver.
type ALSADriver struct {
	mu       sync.Mutex
	cfg      ALSAConfig
	stream   *StreamDriver
	cmd      *exec.Cmd
	listener net.Listener
	tempDir  string
	stderr   bytes.Buffer
	waitDone chan struct{}
	waitErr  error
	closed   bool
}

// NewALSADriver starts the ALSA adapter process and establishes the private PCM stream.
func NewALSADriver(ctx context.Context, cfg ALSAConfig) (*ALSADriver, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	cfg.Device = strings.TrimSpace(cfg.Device)
	if err := ValidateALSADevice(cfg.Device); err != nil {
		return nil, err
	}
	if cfg.AdapterBinary == "" {
		cfg.AdapterBinary = "/bin/pcm-alsa-hw"
	}
	if cfg.StartupTimeout <= 0 {
		cfg.StartupTimeout = 3 * time.Second
	}

	d := &ALSADriver{
		cfg: cfg,
	}
	if err := d.startLocked(ctx); err != nil {
		return nil, err
	}
	return d, nil
}

func (d *ALSADriver) cleanupProcessLocked() {
	if d.listener != nil {
		_ = d.listener.Close()
		d.listener = nil
	}
	if d.stream != nil {
		_ = d.stream.Close()
		d.stream = nil
	}
	if d.cmd != nil && d.cmd.Process != nil && d.waitDone != nil {
		select {
		case <-d.waitDone:
		case <-time.After(500 * time.Millisecond):
			_ = d.cmd.Process.Kill()
			<-d.waitDone
		}
	}
	d.cmd = nil
	d.waitDone = nil
	if d.tempDir != "" {
		_ = os.RemoveAll(d.tempDir)
		d.tempDir = ""
	}
}

func (d *ALSADriver) needsRespawnLocked() bool {
	if d.stream == nil || d.stream.Retired() {
		return true
	}
	if d.waitDone == nil {
		return true
	}
	select {
	case <-d.waitDone:
		return true
	default:
		return false
	}
}

func (d *ALSADriver) startLocked(ctx context.Context) error {
	d.cleanupProcessLocked()

	tempDir, err := os.MkdirTemp("", "sps-alsa-*")
	if err != nil {
		return fmt.Errorf("%w: mkdir temp: %v", ErrALSAStart, err)
	}
	cleanupDir := func() {
		_ = os.RemoveAll(tempDir)
	}

	sockPath := filepath.Join(tempDir, "pcm.sock")
	ln, err := net.Listen("unix", sockPath)
	if err != nil {
		cleanupDir()
		return fmt.Errorf("%w: listen unix %s: %v", ErrALSAStart, sockPath, err)
	}
	_ = os.Chmod(sockPath, 0600)

	args := append([]string(nil), d.cfg.AdapterArgs...)
	args = append(args, sockPath, d.cfg.Device)
	if d.cfg.Timed {
		if d.cfg.Uncorrected {
			args = append(args, "timed_uncorrected")
		} else {
			args = append(args, "timed")
		}
	}

	// Do not bind cmd lifetime to startup ctx; the process must live until Close()/respawn.
	cmd := exec.Command(d.cfg.AdapterBinary, args...)
	if len(d.cfg.AdapterEnv) > 0 {
		cmd.Env = append(os.Environ(), d.cfg.AdapterEnv...)
	}
	cmd.Stderr = io.MultiWriter(os.Stderr, &d.stderr)
	if err := cmd.Start(); err != nil {
		_ = ln.Close()
		cleanupDir()
		return fmt.Errorf("%w: exec %s: %v", ErrALSAStart, d.cfg.AdapterBinary, err)
	}

	waitDone := make(chan struct{})
	d.listener = ln
	d.tempDir = tempDir
	d.cmd = cmd
	d.waitDone = waitDone
	go func() {
		d.waitErr = cmd.Wait()
		close(waitDone)
	}()

	acceptCtx, cancel := context.WithTimeout(ctx, d.cfg.StartupTimeout)
	defer cancel()
	if unixLn, ok := ln.(*net.UnixListener); ok {
		deadline, _ := acceptCtx.Deadline()
		_ = unixLn.SetDeadline(deadline)
	}
	stopAccept := context.AfterFunc(acceptCtx, func() { _ = ln.Close() })
	conn, acceptErr := ln.Accept()
	stopAccept()
	_ = ln.Close()
	d.listener = nil

	if acceptErr != nil {
		errLog := strings.TrimSpace(d.stderr.String())
		d.cleanupProcessLocked()
		return fmt.Errorf("%w: adapter did not connect within %s: %v (stderr: %s)",
			ErrALSAStart, d.cfg.StartupTimeout, acceptErr, errLog)
	}

	var stream *StreamDriver
	if d.cfg.Timed {
		stream, err = NewScheduledStreamDriver(conn)
	} else {
		stream, err = NewStreamDriver(conn)
	}
	if err != nil {
		_ = conn.Close()
		d.cleanupProcessLocked()
		return err
	}
	d.stream = stream
	return nil
}

// Exchange forwards a PCM request to the ALSA adapter over the connected StreamDriver.
// On VerifyIdle, if the isolated adapter child exited or its stream was retired,
// it respawns a fresh adapter process before checking idle status.
func (d *ALSADriver) Exchange(ctx context.Context, r Request) (Reply, error) {
	d.mu.Lock()
	if d.closed {
		d.mu.Unlock()
		return Reply{}, ErrClosed
	}
	if r.Operation == VerifyIdle && d.needsRespawnLocked() {
		if err := d.startLocked(ctx); err != nil {
			d.mu.Unlock()
			return Reply{}, err
		}
	}
	stream := d.stream
	closed := d.closed
	d.mu.Unlock()
	if closed || stream == nil {
		return Reply{}, ErrClosed
	}
	return stream.Exchange(ctx, r)
}

// Close closes the PCM stream, terminates the ALSA adapter process if still
// running, and removes the temporary socket directory.
func (d *ALSADriver) Close() error {
	d.mu.Lock()
	if d.closed {
		d.mu.Unlock()
		return nil
	}
	d.closed = true
	stream := d.stream
	ln := d.listener
	cmd := d.cmd
	tempDir := d.tempDir
	waitDone := d.waitDone
	d.mu.Unlock()

	if ln != nil {
		_ = ln.Close()
	}
	var streamErr error
	if stream != nil {
		streamErr = stream.Close()
	}
	if cmd != nil && cmd.Process != nil {
		select {
		case <-waitDone:
		case <-time.After(500 * time.Millisecond):
			_ = cmd.Process.Kill()
			<-waitDone
		}
	}
	if tempDir != "" {
		_ = os.RemoveAll(tempDir)
	}
	return streamErr
}

// Log returns the captured stderr output from the ALSA adapter process.
func (d *ALSADriver) Log() string {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.stderr.String()
}

// Device returns the configured ALSA device string.
func (d *ALSADriver) Device() string {
	return d.cfg.Device
}

// Timed reports whether the driver is running in scheduled v2 mode.
func (d *ALSADriver) Timed() bool {
	return d.cfg.Timed
}
