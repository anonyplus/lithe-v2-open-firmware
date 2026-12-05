// alsakernelprobe exercises an ALSA hardware adapter in the disposable ARM guest.
package main

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"speakerplatform/internal/pcm"
)

type adapter struct {
	engine *pcm.Engine
	cmd    *exec.Cmd
	log    bytes.Buffer
}

func launch(ctx context.Context, timed bool) (*adapter, error) {
	mode := ""
	if timed {
		mode = "timed"
	}
	return launchMode(ctx, mode)
}

func launchMode(ctx context.Context, mode string) (*adapter, error) {
	dir, err := os.MkdirTemp("/tmp", "pcm-")
	if err != nil {
		return nil, err
	}
	defer os.RemoveAll(dir)
	socket := filepath.Join(dir, "control")
	listener, err := net.ListenUnix("unix", &net.UnixAddr{Name: socket, Net: "unix"})
	if err != nil {
		return nil, err
	}
	defer listener.Close()
	_ = listener.SetDeadline(time.Now().Add(3 * time.Second))
	args := []string{socket, "hw:0,0"}
	if mode != "" {
		args = append(args, mode)
	}
	a := &adapter{cmd: exec.CommandContext(ctx, "/bin/pcm-alsa-hw", args...)}
	a.cmd.Stderr = &a.log
	if err = a.cmd.Start(); err != nil {
		return nil, err
	}
	conn, err := listener.AcceptUnix()
	if err != nil {
		_ = a.cmd.Process.Kill()
		_ = a.cmd.Wait()
		return nil, err
	}
	driverForMode := pcm.NewStreamDriver
	if mode != "" {
		driverForMode = pcm.NewScheduledStreamDriver
	}
	driver, err := driverForMode(conn)
	if err == nil {
		a.engine, err = pcm.New(driver, pcm.Limits{OperationTimeout: 2 * time.Second})
	}
	if err != nil {
		_ = conn.Close()
		_ = a.cmd.Process.Kill()
		_ = a.cmd.Wait()
		return nil, err
	}
	return a, nil
}

func (a *adapter) close() error {
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	_ = a.engine.Close(ctx)
	return a.cmd.Wait()
}

func startCapture(ctx context.Context) (*exec.Cmd, *bytes.Buffer, error) {
	capture := exec.CommandContext(ctx, "/bin/alsa-capture")
	captured := &bytes.Buffer{}
	capture.Stdout = captured
	stderr, err := capture.StderrPipe()
	if err != nil {
		return nil, nil, err
	}
	if err = capture.Start(); err != nil {
		return nil, nil, err
	}
	ready, err := bufio.NewReader(stderr).ReadString('\n')
	if err != nil || ready != "CAPTURE_READY\n" {
		stopCapture(capture)
		return nil, nil, fmt.Errorf("capture startup: %q %v", ready, err)
	}
	return capture, captured, nil
}

func stopCapture(capture *exec.Cmd) {
	if capture.ProcessState == nil {
		_ = capture.Process.Kill()
		_ = capture.Wait()
	}
}

func statusDelay() (int, error) {
	raw, err := os.ReadFile("/proc/asound/card0/pcm0p/sub0/status")
	if err != nil {
		return 0, err
	}
	if !strings.Contains(string(raw), "RUNNING") {
		return 0, fmt.Errorf("PCM not running: %s", raw)
	}
	for _, line := range strings.Split(string(raw), "\n") {
		if key, value, ok := strings.Cut(line, ":"); ok && strings.TrimSpace(key) == "delay" {
			return strconv.Atoi(strings.TrimSpace(value))
		}
	}
	return 0, fmt.Errorf("kernel delay absent: %s", raw)
}

type report struct {
	BusyOwnerRefused   bool              `json:"busy_owner_refused"`
	PrematureRelease   bool              `json:"premature_release_refused"`
	TaggedFrames       int               `json:"tagged_frames"`
	GuardFrames        int               `json:"silent_guard_frames"`
	AcceptedFrames     uint64            `json:"accepted_frames"`
	CaptureFrames      int               `json:"capture_frames"`
	ExactPayload       bool              `json:"exact_payload"`
	PayloadSHA256      string            `json:"payload_sha256"`
	KernelDelayFrames  int               `json:"kernel_delay_frames"`
	DrainElapsedNS     int64             `json:"drain_elapsed_ns"`
	ReleaseReceipt     bool              `json:"release_receipt"`
	EndpointReacquired bool              `json:"endpoint_reacquired"`
	EndpointAfterFault bool              `json:"endpoint_available_after_fault"`
	ClockFaults        *clockFaultReport `json:"clock_faults,omitempty"`
	Scheduled          *timedReport      `json:"scheduled,omitempty"`
	XRUNFenced         bool              `json:"xrun_fenced"`
}

func run(ctx context.Context, r *report) error {
	format := pcm.Format{Rate: 44100, Channels: 2, Encoding: pcm.S16LE}
	out, err := launch(ctx, false)
	if err != nil {
		return err
	}
	defer func() {
		if out.cmd.ProcessState == nil {
			_ = out.close()
		}
	}()
	e := out.engine
	if s, err := e.VerifyIdle(ctx); err != nil || s.Phase != "idle" {
		return fmt.Errorf("verify kernel idle: %+v %v", s, err)
	}
	opened, err := e.Open(ctx, format)
	if err != nil {
		return fmt.Errorf("open kernel PCM: %w", err)
	}

	contender, err := launch(ctx, false)
	if err != nil {
		return err
	}
	busy, err := contender.engine.VerifyIdle(ctx)
	if closeErr := contender.close(); closeErr != nil {
		return closeErr
	}
	r.BusyOwnerRefused = errors.Is(err, pcm.ErrEvidence) && busy.Phase == "unknown"
	if !r.BusyOwnerRefused {
		return fmt.Errorf("busy kernel endpoint did not refuse: %+v %v", busy, err)
	}
	_, err = e.Release(ctx, opened.Token)
	r.PrematureRelease = errors.Is(err, pcm.ErrState)
	if !r.PrematureRelease {
		return fmt.Errorf("release ignored producer fence: %v", err)
	}

	capture, captured, err := startCapture(ctx)
	if err != nil {
		return err
	}
	defer stopCapture(capture)
	const frames = 4096
	samples := make([]byte, frames*4)
	for i := 0; i < frames; i++ {
		binary.LittleEndian.PutUint32(samples[i*4:], 0x11340000+uint32(i))
	}
	accepted, err := e.Write(ctx, opened.Token, samples)
	if err != nil || accepted.AcceptedFrames != frames {
		return fmt.Errorf("kernel write: %+v %v", accepted, err)
	}
	// The loopback driver can clear part of its final capture interval when
	// padding a drain to a timer tick. Keep the tagged payload before that tail.
	const guard = 2048
	accepted, err = e.Write(ctx, opened.Token, make([]byte, guard*4))
	if err != nil || accepted.AcceptedFrames != frames+guard {
		return fmt.Errorf("kernel guard write: %+v %v", accepted, err)
	}
	r.TaggedFrames, r.GuardFrames = frames, guard
	r.AcceptedFrames = accepted.AcceptedFrames
	r.KernelDelayFrames, err = statusDelay()
	if err != nil || r.KernelDelayFrames <= 0 || r.KernelDelayFrames > frames+guard {
		return fmt.Errorf("kernel delay: %d %v", r.KernelDelayFrames, err)
	}
	if _, err = e.EndProducer(ctx, opened.Token); err != nil {
		return err
	}
	start := time.Now()
	released, err := e.Release(ctx, opened.Token)
	r.DrainElapsedNS = time.Since(start).Nanoseconds()
	r.ReleaseReceipt = err == nil && released.OutputReleased && released.Phase == "idle"
	if !r.ReleaseReceipt {
		return fmt.Errorf("kernel drain: %+v %v", released, err)
	}
	if err = capture.Wait(); err != nil {
		return fmt.Errorf("capture: %w", err)
	}
	r.CaptureFrames = captured.Len() / 4
	r.ExactPayload = bytes.Contains(captured.Bytes(), samples)
	digest := sha256.Sum256(samples)
	r.PayloadSHA256 = hex.EncodeToString(digest[:])
	if !r.ExactPayload || r.CaptureFrames < frames {
		first, last, seen := frames, 0, 0
		captureBytes := captured.Bytes()
		for i := 0; i+4 <= len(captureBytes); i += 4 {
			frame := binary.LittleEndian.Uint32(captureBytes[i:]) - 0x11340000
			if frame < frames {
				first = min(first, int(frame))
				last = max(last, int(frame))
				seen++
			}
		}
		return fmt.Errorf("capture contained %d of %d tagged frames (%d to %d); delay=%d drain=%dns",
			seen, frames, first, last, r.KernelDelayFrames, r.DrainElapsedNS)
	}

	reopened, err := e.Open(ctx, format)
	r.EndpointReacquired = err == nil && reopened.Token.Generation > opened.Token.Generation
	if !r.EndpointReacquired {
		return fmt.Errorf("kernel reacquire: %+v %v", reopened, err)
	}
	if _, err = e.Write(ctx, reopened.Token, samples[:512*4]); err != nil {
		return fmt.Errorf("prime xrun case: %w", err)
	}
	// 512 frames last about 12 ms. Poll the actual kernel state before testing
	// that the next write returns unknown and the process drops the handle.
	until := time.Now().Add(time.Second)
	for {
		raw, err := os.ReadFile("/proc/asound/card0/pcm0p/sub0/status")
		if err != nil {
			return err
		}
		if strings.Contains(string(raw), "XRUN") {
			break
		}
		if time.Now().After(until) {
			return errors.New("playback underrun was not observed")
		}
		time.Sleep(5 * time.Millisecond)
	}
	failed, err := e.Write(ctx, reopened.Token, samples[:512*4])
	r.XRUNFenced = err != nil && failed.Phase == "unknown" && !failed.OutputReleased
	if !r.XRUNFenced {
		return fmt.Errorf("underrun incorrectly acknowledged: %+v %v", failed, err)
	}
	var exited *exec.ExitError
	if err := out.close(); !errors.As(err, &exited) || exited.ExitCode() != 10 {
		return fmt.Errorf("underrun did not retire the adapter: %v", err)
	}
	fresh, err := launch(ctx, false)
	if err != nil {
		return err
	}
	defer fresh.close()
	idle, err := fresh.engine.VerifyIdle(ctx)
	r.EndpointAfterFault = err == nil && idle.Phase == "idle"
	if !r.EndpointAfterFault {
		return fmt.Errorf("kernel endpoint still unavailable after failed owner exit: %+v %v", idle, err)
	}
	return nil
}

func main() {
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()
	var result report
	if err := run(ctx, &result); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	timed, err := runTimed(ctx)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	result.Scheduled = &timed
	faults, err := testClockFaults(ctx)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	result.ClockFaults = &faults
	fmt.Print("ALSA_KERNEL_RESULT ")
	_ = json.NewEncoder(os.Stdout).Encode(result)
}

// The clock helper runs on the same guest kernel as the ALSA endpoint.
func startDeadline(ctx context.Context) (pcm.Timing, error) {
	raw, err := exec.CommandContext(ctx, "/bin/alsa-capture", "--clock").Output()
	if err != nil {
		return pcm.Timing{}, err
	}
	now, err := strconv.ParseUint(strings.TrimSpace(string(raw)), 10, 64)
	if err != nil || now == 0 {
		return pcm.Timing{}, errors.New("raw clock unavailable")
	}
	return pcm.Timing{Clock: pcm.ClockMonotonicRaw, PlayTimeNS: now + 80_000_000}, nil
}

type timedReport struct {
	StartLateNS          uint64 `json:"start_late_ns"`
	Observations         uint64 `json:"observations"`
	BoundaryErrorNS      uint64 `json:"max_boundary_error_ns"`
	LastDelayFrames      uint64 `json:"last_delay_frames"`
	ExactCapture         bool   `json:"exact_capture"`
	OutputReleased       bool   `json:"output_released"`
	GapRejected          bool   `json:"gap_rejected"`
	PrefillFrames        uint64 `json:"prefill_frames"`
	ShortPrefillRejected bool   `json:"short_prefill_rejected"`
}

func timedAdapter(ctx context.Context) (*adapter, pcm.Token, error) {
	return timedAdapterMode(ctx, "timed")
}

func timedAdapterMode(ctx context.Context, mode string) (*adapter, pcm.Token, error) {
	a, err := launchMode(ctx, mode)
	if err != nil {
		return nil, pcm.Token{}, err
	}
	if _, err = a.engine.VerifyIdle(ctx); err == nil {
		var state pcm.Snapshot
		state, err = a.engine.Open(ctx, pcm.Format{Rate: 44100, Channels: 2, Encoding: pcm.S16LE})
		if err == nil {
			return a, state.Token, nil
		}
	}
	_ = a.close()
	return nil, pcm.Token{}, fmt.Errorf("timed adapter open: %w (%s)", err, a.log.String())
}

func stopAdapter(a *adapter) {
	if a.cmd.ProcessState == nil {
		_ = a.close()
	}
}

func runTimed(ctx context.Context) (timedReport, error) {
	var r timedReport
	const frames, guard, rate = 4096, 2048, 44100
	data := make([]byte, frames*4)
	for i := 0; i < frames; i++ {
		binary.LittleEndian.PutUint32(data[i*4:], 0x22340000+uint32(i))
	}
	a, token, err := timedAdapter(ctx)
	if err != nil {
		return r, err
	}
	defer stopAdapter(a)
	capture, captured, err := startCapture(ctx)
	if err != nil {
		return r, err
	}
	defer stopCapture(capture)
	start, err := startDeadline(ctx)
	if err != nil {
		return r, err
	}
	const receiverPacket = 352
	if _, err := a.engine.WriteTimed(ctx, token, data[:receiverPacket*4], start); err != nil {
		_ = a.close()
		return r, fmt.Errorf("timed first packet: %w (%s)", err, a.log.String())
	}
	state, err := os.ReadFile("/proc/asound/card0/pcm0p/sub0/status")
	if err != nil || !strings.Contains(string(state), "PREPARED") {
		return r, fmt.Errorf("timed first packet triggered before prefill: %s (%v)", state, err)
	}
	next := start
	next.PlayTimeNS += receiverPacket * 1_000_000_000 / rate
	if _, err := a.engine.WriteTimed(ctx, token, data[receiverPacket*4:], next); err != nil {
		_ = a.close()
		return r, fmt.Errorf("timed prefill packet: %w (%s)", err, a.log.String())
	}
	deadline := time.Now().Add(150 * time.Millisecond)
	for {
		if delay, err := statusDelay(); err == nil && delay > 0 {
			break
		}
		if time.Now().After(deadline) {
			return r, errors.New("prefilled stream did not trigger")
		}
		time.Sleep(time.Millisecond)
	}
	tail := start
	tail.PlayTimeNS += frames * 1_000_000_000 / rate
	if _, err := a.engine.WriteTimed(ctx, token, make([]byte, guard*4), tail); err != nil {
		_ = a.close()
		return r, fmt.Errorf("timed contiguous packet: %w (%s)", err, a.log.String())
	}
	if _, err := a.engine.EndProducer(ctx, token); err != nil {
		return r, err
	}
	released, err := a.engine.Release(ctx, token)
	if err != nil || !released.OutputReleased || released.AcceptedFrames != frames+guard {
		return r, fmt.Errorf("timed drain: %+v %v", released, err)
	}
	r.OutputReleased = true
	if err := capture.Wait(); err != nil {
		return r, err
	}
	r.ExactCapture = bytes.Contains(captured.Bytes(), data)
	if !r.ExactCapture {
		return r, errors.New("timed kernel capture differs from tagged payload")
	}
	if err := a.close(); err != nil {
		return r, err
	}
	var observed bool
	for _, line := range strings.Split(a.log.String(), "\n") {
		n, err := fmt.Sscanf(line, "PCM_ALSA_TIMING start_late_ns=%d observations=%d max_boundary_error_ns=%d last_delay_frames=%d primed_frames=%d",
			&r.StartLateNS, &r.Observations, &r.BoundaryErrorNS, &r.LastDelayFrames, &r.PrefillFrames)
		if err == nil && n == 5 {
			observed = true
			break
		}
	}
	if !observed || r.PrefillFrames != frames || r.Observations < 2 || r.LastDelayFrames == 0 {
		return r, fmt.Errorf("timed kernel status missing: %s", a.log.String())
	}

	gap, token, err := timedAdapter(ctx)
	if err != nil {
		return r, err
	}
	defer stopAdapter(gap)
	start, err = startDeadline(ctx)
	if err != nil {
		return r, err
	}
	if _, err = gap.engine.WriteTimed(ctx, token, data, start); err != nil {
		_ = gap.close()
		return r, fmt.Errorf("gap test first packet: %w (%s)", err, gap.log.String())
	}
	start.PlayTimeNS += frames*1_000_000_000/rate + 100_000_000
	failed, err := gap.engine.WriteTimed(ctx, token, data, start)
	var exit *exec.ExitError
	closeErr := gap.close()
	r.GapRejected = err != nil && failed.Phase == "unknown" && !failed.OutputReleased &&
		errors.As(closeErr, &exit) && exit.ExitCode() == 10 &&
		strings.Contains(gap.log.String(), "PCM_ALSA_BOUNDARY ") && !strings.Contains(gap.log.String(), "released=1")
	if !r.GapRejected {
		return r, fmt.Errorf("timeline gap incorrectly acknowledged: %+v %v (%s)", failed, err, gap.log.String())
	}
	short, token, err := timedAdapter(ctx)
	if err != nil {
		return r, err
	}
	defer stopAdapter(short)
	start, err = startDeadline(ctx)
	if err != nil {
		return r, err
	}
	if _, err = short.engine.WriteTimed(ctx, token, data[:receiverPacket*4], start); err != nil {
		return r, err
	}
	time.Sleep(110 * time.Millisecond)
	start.PlayTimeNS += receiverPacket * 1_000_000_000 / rate
	failed, err = short.engine.WriteTimed(ctx, token, data, start)
	closeErr = short.close()
	r.ShortPrefillRejected = err != nil && failed.Phase == "unknown" && !failed.OutputReleased &&
		errors.As(closeErr, &exit) && exit.ExitCode() == 10 &&
		strings.Contains(short.log.String(), "PCM_ALSA_PREFILL ") && !strings.Contains(short.log.String(), "released=1")
	if !r.ShortPrefillRejected {
		return r, fmt.Errorf("short prefill incorrectly acknowledged: %+v %v (%s)", failed, err, short.log.String())
	}

	return r, nil
}
