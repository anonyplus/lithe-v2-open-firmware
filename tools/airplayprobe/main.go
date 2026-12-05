// airplayprobe runs only the private receiver media lab with a private PCM sink.
package main

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"hash/fnv"
	"io"
	"net"
	"os"
	"strings"
	"sync"
	"time"

	"speakerplatform/internal/airplay"
	"speakerplatform/internal/pcm"
	"speakerplatform/internal/playback"
	"speakerplatform/internal/receiver"
	"speakerplatform/internal/source"
)

func digest(path string) (string, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return "", err
	}
	h := sha256.Sum256(b)
	return hex.EncodeToString(h[:]), nil
}

type sink struct {
	engine          *pcm.Engine
	recorded        *guestPCM
	supervisor      *receiver.Supervisor
	listener        *net.UnixListener
	directory, path string
}

func (s *sink) close() {
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	if s.engine != nil {
		_ = s.engine.Close(ctx)
	}
	if s.supervisor != nil {
		state := s.supervisor.Snapshot()
		if state.Token.Generation > 0 {
			_, _ = s.supervisor.Stop(ctx, state.Token)
		}
	}
	if s.listener != nil {
		_ = s.listener.Close()
	}
	_ = os.Remove(s.path)
	_ = os.Remove(s.directory)
}
func startSink(scheduled, trace, alsaFile, alsaKernel bool) (out *sink, err error) {
	out = &sink{}
	owned := out
	defer func() {
		if err != nil {
			owned.close()
		}
	}()
	out.directory, err = os.MkdirTemp("/tmp", "airplay-output-")
	if err != nil {
		return nil, err
	}
	out.path = out.directory + "/output.sock"
	out.listener, err = net.ListenUnix("unix", &net.UnixAddr{Name: out.path, Net: "unix"})
	if err != nil {
		return nil, err
	}
	if err = os.Chmod(out.path, 0600); err != nil {
		return nil, err
	}
	exe, target := "/usr/bin/qemu-arm", "/adapters/pcm-fixture"
	if alsaFile {
		target = "/adapters/pcm-alsa-file"
	} else if alsaKernel {
		exe, target = "/bin/pcm-alsa-hw", "/bin/pcm-alsa-hw"
	}
	exeHash, err := digest(exe)
	if err != nil {
		return nil, err
	}
	targetHash, err := digest(target)
	if err != nil {
		return nil, err
	}
	accepted := make(chan net.Conn, 1)
	listener := out.listener
	args := []string{"-cpu", "cortex-a9"}
	assets := []receiver.PinnedFile{{Path: target, SHA256: targetHash}}
	if alsaFile {
		const root = "/tmp/nqptp-abi/sysroot/usr"
		const lib = root + "/arm-linux-gnueabihf/lib"
		loader := lib + "/ld-2.27.so"
		loaderHash, err := digest(loader)
		if err != nil {
			return nil, err
		}
		assets = append(assets, receiver.PinnedFile{Path: loader, SHA256: loaderHash})
		args = append(args, loader, "--inhibit-cache", "--library-path", lib+":"+root+"/lib/arm-linux-gnueabihf")
	}
	if alsaKernel {
		mode := "timed"
		if trace {
			// Shared-clock marker trials compare every captured frame against
			// the original PCM. Exercise rate correction in the drift probe.
			mode = "timed_uncorrected"
		}
		args = []string{out.path, "hw:0,0", mode}
		assets = nil
	} else {
		args = append(args, target, out.path)
	}
	if alsaFile {
		args = append(args, "lab-file")
	} else if trace && !alsaKernel {
		args = append(args, "group_trace")
	} else if scheduled && !alsaKernel {
		args = append(args, "scheduled")
	}
	spec := receiver.Spec{ID: "pcm-null", Executable: exe, SHA256: exeHash, Args: args, Assets: assets, StartupTimeout: 5 * time.Second, StopGrace: time.Second, LogBytes: 4096, Ready: func(ctx context.Context) error {
		deadline, _ := ctx.Deadline()
		_ = listener.SetDeadline(deadline)
		conn, err := listener.AcceptUnix()
		if err != nil {
			return err
		}
		if ctx.Err() != nil {
			_ = conn.Close()
			return ctx.Err()
		}
		accepted <- conn
		return nil
	}}
	out.supervisor, err = receiver.New(spec, nil)
	if err != nil {
		return nil, err
	}
	if _, err = out.supervisor.Start(context.Background()); err != nil {
		return nil, err
	}
	conn := <-accepted
	newDriver := pcm.NewStreamDriver
	if scheduled {
		newDriver = pcm.NewScheduledStreamDriver
	}
	driver, err := newDriver(conn)
	if err != nil {
		_ = conn.Close()
		return nil, err
	}
	var engineDriver pcm.Driver = driver
	if alsaKernel {
		// Reserve the bounded capture reference before any audio callback.
		out.recorded = &guestPCM{Driver: driver, data: make([]byte, 0, guestPCMCapacity)}
		engineDriver = out.recorded
	}
	out.engine, err = pcm.New(engineDriver, pcm.Limits{OperationTimeout: 2 * time.Second})
	if err != nil {
		_ = driver.Close()
		return nil, err
	}
	return out, nil
}

type holder struct {
	mu         sync.Mutex
	peer       *airplay.Peer
	controller *playback.Controller
	closed     bool
}

func (h *holder) close() {
	h.mu.Lock()
	h.closed = true
	p := h.peer
	h.mu.Unlock()
	if p != nil {
		_ = p.Close()
	}
}
func (h *holder) get() (*airplay.Peer, *playback.Controller) {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.peer, h.controller
}
func options(ctx context.Context, address string) bool {
	conn, err := (&net.Dialer{Timeout: 200 * time.Millisecond}).DialContext(ctx, "tcp", address)
	if err != nil {
		return false
	}
	defer conn.Close()
	_ = conn.SetDeadline(time.Now().Add(300 * time.Millisecond))
	_, err = conn.Write([]byte("OPTIONS * RTSP/1.0\r\nCSeq: 1\r\n\r\n"))
	if err != nil {
		return false
	}
	var b [4096]byte
	n, err := conn.Read(b[:])
	return err == nil && strings.Contains(string(b[:n]), "RTSP/1.0 200")
}
func patternFound(capture []byte) bool {
	for phase := 0; phase < 251; phase++ {
		var expected []byte
		for i := 0; i < 32; i++ {
			frame := phase + i
			var b [4]byte
			binary.LittleEndian.PutUint16(b[:2], uint16(int16((frame%251-125)*128)))
			binary.LittleEndian.PutUint16(b[2:], uint16(int16(((frame*7)%251-125)*64)))
			expected = append(expected, b[:]...)
		}
		if bytes.Contains(capture, expected) {
			return true
		}
	}
	return false
}

type scheduledReceipt struct {
	Clock       uint16 `json:"clock"`
	Packets     uint64 `json:"packets"`
	Frames      uint64 `json:"frames"`
	Waited      uint64 `json:"waited_packets"`
	MaxWaitNS   uint64 `json:"max_wait_ns"`
	MaxLateNS   uint64 `json:"max_late_ns"`
	LateOver1MS uint64 `json:"late_over_1ms"`
	TailWaitNS  uint64 `json:"tail_wait_ns"`
}

type sampleMarker struct {
	ID       uint16 `json:"id"`
	Due      uint64 `json:"due_ns"`
	Observed uint64 `json:"observed_ns"`
}

type report struct {
	Scope                 string             `json:"scope"`
	Peer                  airplay.Snapshot   `json:"peer"`
	Playback              playback.Snapshot  `json:"playback"`
	ExactSyntheticPattern bool               `json:"exact_synthetic_pattern"`
	CFrames               uint64             `json:"c_frames"`
	ALSAFileBytes         int64              `json:"alsa_file_bytes,omitempty"`
	CFrameHash            uint64             `json:"c_frame_hash"`
	ReceiverStillResponds bool               `json:"receiver_still_responds"`
	ManagedStop           bool               `json:"managed_stop"`
	ReceiverCrash         bool               `json:"receiver_crash"`
	Markers               []sampleMarker     `json:"markers,omitempty"`
	Scheduled             *scheduledReceipt  `json:"scheduled,omitempty"`
	ForeignLeaseRefused   bool               `json:"foreign_lease_refused,omitempty"`
	OwnedRecovery         *playback.Snapshot `json:"owned_recovery,omitempty"`
	Kernel                *kernelReceipt     `json:"kernel_loopback,omitempty"`
	Error                 string             `json:"error,omitempty"`
}

func run(r *report, stopFrames, crashFrames uint64, glibc227, ptpLab, scheduled, trace, alsaFile, startupSilence, alsaKernel bool) error {
	interfaces, err := net.Interfaces()
	if err != nil {
		return err
	}
	address := "127.0.0.1:5000"
	secondary := false
	if ptpLab {
		if len(interfaces) != 2 {
			return errors.New("private PTP lab requires loopback and one test interface")
		}
		ethernet, err := net.InterfaceByName("eth0")
		if err != nil {
			return err
		}
		addresses, err := ethernet.Addrs()
		if err != nil || len(addresses) != 1 {
			return errors.New("unexpected private PTP lab address")
		}
		switch addresses[0].String() {
		case "192.168.50.2/29":
			address = "192.168.50.2:5000"
		case "192.168.50.4/29":
			if !trace {
				return errors.New("secondary receiver requires the group lab")
			}
			address = "192.168.50.4:5000"
			secondary = true
		default:
			return errors.New("unexpected private PTP lab address")
		}
	} else if len(interfaces) != 1 || interfaces[0].Name != "lo" {
		return errors.New("network-none lab required")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 65*time.Second)
	defer cancel()
	if scheduled {
		r.Scope = "isolated receiver media with clocked PCM batches and null output"
	}
	if alsaFile {
		r.Scope = "isolated receiver media through the ALSA file PCM with a null slave"
	}
	if alsaKernel {
		r.Scope = "live AirPlay 2 through timed ALSA in the ARM kernel loopback guest"
		if err := verifyGuest(ctx); err != nil {
			return err
		}
	}
	output, err := startSink(scheduled, trace, alsaFile, alsaKernel)
	if err != nil {
		return err
	}
	defer output.close()
	if alsaKernel {
		defer func() {
			fmt.Fprintf(os.Stderr, "AP2_GUEST_PCM_LOG %s\n", output.supervisor.LogTail())
		}()
	}
	directory := "/tmp/sps-native"
	if err = os.MkdirAll(directory, 0700); err != nil {
		return err
	}
	path := directory + "/control.sock"
	listener, err := net.ListenUnix("unix", &net.UnixAddr{Name: path, Net: "unix"})
	if err != nil {
		return err
	}
	defer listener.Close()
	defer os.Remove(path)
	if err = os.Chmod(path, 0600); err != nil {
		return err
	}
	identity := make([]byte, 16)
	if _, err = rand.Read(identity); err != nil {
		return err
	}
	nonce := hex.EncodeToString(identity)
	exe, target, config := "/usr/bin/qemu-arm", "/opt/native/bin/shairport-sync", "/opt/lab/shairport-native.conf"
	if secondary {
		config = "/inputs/shairport-ptp-peer.conf"
	} else if ptpLab {
		config = "/inputs/shairport-ptp.conf"
	}
	args := []string{"-cpu", "cortex-a9"}
	var assets []receiver.PinnedFile
	if glibc227 {
		const root = "/tmp/shairport-abi/sysroot"
		const lib = root + "/usr/arm-linux-gnueabihf/lib"
		// Pin the loader's regular file. Its SONAME symlink lives in the
		// same private sysroot, audited before this probe starts.
		loader := lib + "/ld-2.27.so"
		loaderHash, err := digest(loader)
		if err != nil {
			return err
		}
		assets = append(assets, receiver.PinnedFile{Path: loader, SHA256: loaderHash})
		search := lib + ":" + root + "/lib/arm-linux-gnueabihf:" +
			root + "/usr/lib/arm-linux-gnueabihf:" + root + "/opt/receiver-ffmpeg/lib"
		args = append(args, loader, "--inhibit-cache", "--library-path", search)
		target = "/tmp/shairport-abi/shairport-sync"
	}
	if alsaKernel {
		exe, target = "/bin/shairport-sync", "/bin/shairport-sync"
		args = nil
	} else {
		args = append(args, target)
	}
	args = append(args, "-c", config, "-v")
	exeHash, err := digest(exe)
	if err != nil {
		return err
	}
	targetHash, err := digest(target)
	if err != nil {
		return err
	}
	configHash, err := digest(config)
	if err != nil {
		return err
	}
	state := &holder{}
	defer state.close()
	var supervisor *receiver.Supervisor
	assets = append(assets, receiver.PinnedFile{Path: target, SHA256: targetHash}, receiver.PinnedFile{Path: config, SHA256: configHash})
	environment := []string{"SPEAKER_NATIVE_NONCE=" + nonce}
	var goTrace *audioTraceLog
	if alsaKernel && trace {
		goTrace = &audioTraceLog{}
		defer goTrace.write()
		environment = append(environment, "SPEAKER_NATIVE_TRACE_TIMING=1")
	}
	spec := receiver.Spec{ID: "shairport-native", Executable: exe, SHA256: exeHash, Args: args, Environment: environment, Assets: assets, StartupTimeout: 30 * time.Second, StopGrace: 5 * time.Second, LogBytes: 16384,
		Ready: func(readyCtx context.Context) error {
			deadline, _ := readyCtx.Deadline()
			_ = listener.SetDeadline(deadline)
			stop := context.AfterFunc(readyCtx, func() { _ = listener.Close() })
			defer stop()
			conn, err := listener.AcceptUnix()
			if err != nil {
				return err
			}
			config := airplay.Config{Process: supervisor.Snapshot().Token, Nonce: nonce, Format: pcm.Format{Rate: 44100, Channels: 2, Encoding: pcm.S16LE}, LabNullOutput: true, Scheduled: scheduled, StartupSilence: startupSilence, CaptureBytes: 65536, ProcessExited: func(token receiver.Token) bool {
				s := supervisor.Snapshot()
				return s.Token == token && s.ExitedAt != nil
			}}
			if goTrace != nil {
				config.TraceClock = rawTraceClock
				config.TraceAudio = goTrace.observe
			}
			peer, err := airplay.New(conn, config)
			if err != nil {
				_ = conn.Close()
				return err
			}
			controller, err := playback.New("native_"+nonce, output.engine, []playback.Registration{{Source: source.AirPlay, Producer: peer, Format: pcm.Format{Rate: 44100, Channels: 2, Encoding: pcm.S16LE}, Scope: "lab_candidate"}})
			if err != nil {
				_ = peer.Close()
				return err
			}
			if err = peer.Attach(controller); err != nil {
				_ = peer.Close()
				return err
			}
			state.mu.Lock()
			if state.closed {
				state.mu.Unlock()
				_ = peer.Close()
				return errors.New("probe closed")
			}
			state.peer = peer
			state.controller = controller
			state.mu.Unlock()
			go func() { _ = peer.Serve(ctx) }()
			if err = peer.Ready(readyCtx); err != nil {
				return err
			}
			for !options(readyCtx, address) {
				select {
				case <-readyCtx.Done():
					return readyCtx.Err()
				case <-time.After(50 * time.Millisecond):
				}
			}
			return nil
		}}
	supervisor, err = receiver.New(spec, nil)
	if err != nil {
		return err
	}
	defer func() {
		cleanup, finish := context.WithTimeout(context.Background(), 7*time.Second)
		defer finish()
		snap := supervisor.Snapshot()
		if snap.Token.Generation > 0 {
			_, _ = supervisor.Stop(cleanup, snap.Token)
		}
		_ = os.WriteFile(directory+"/private-receiver.log", supervisor.LogTail(), 0600)
	}()
	if _, err = supervisor.Start(ctx); err != nil {
		return err
	}
	if err = os.WriteFile(directory+"/ready.json", []byte("{\"ready\":true}"), 0600); err != nil {
		return err
	}
	defer os.Remove(directory + "/ready.json")
	peer, controller := state.get()
	var capture *guestCapture
	if alsaKernel {
		capture, err = startGuestCapture(ctx, trace)
		if err != nil {
			return err
		}
		defer capture.close()
		fmt.Fprintln(os.Stderr, "AP2_GUEST_READY")
		go reportGuestClock(ctx)
	}
	managed, crashed := false, false
loop:
	for {
		snapshot := peer.Snapshot()
		policy := controller.Snapshot()
		if crashFrames > 0 && !crashed && snapshot.TimedFrames >= crashFrames && policy.Policy.Active != nil {
			crashed = true
			if alsaKernel {
				fmt.Fprintln(os.Stderr, "AP2_GUEST_CUT crash")
			}
			if _, err = supervisor.Kill(ctx, supervisor.Snapshot().Token); err != nil {
				return err
			}
		}
		if !crashed && stopFrames > 0 && !managed && snapshot.TimedFrames >= stopFrames && policy.Policy.Active != nil {
			managed = true
			if alsaKernel {
				fmt.Fprintln(os.Stderr, "AP2_GUEST_CUT managed")
			}
			if _, err = controller.Release(ctx, policy.Policy.Active.Ticket, time.Now().Add(5*time.Second)); err != nil {
				return err
			}
		}
		switch {
		case crashed:
			// A killed receiver must leave ownership unknown, never idle.
			if !policy.Policy.OutputKnown {
				break loop
			}
			if policy.Policy.Phase == "idle" && policy.PCM.OutputReleased {
				return errors.New("receiver death released output without an owner stop")
			}
		case snapshot.Stops > 0 && policy.Policy.Phase == "idle" && policy.Policy.OutputKnown && policy.PCM.OutputReleased:
			break loop
		}
		if !crashed && !policy.Policy.OutputKnown && snapshot.Reason == "stream_closed" {
			r.Peer, r.Playback = snapshot, policy
			return errors.New("native PCM ownership became unknown")
		}
		if !crashed && supervisor.Snapshot().ExitedAt != nil {
			return errors.New("receiver exited during media")
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(25 * time.Millisecond):
		}
	}
	r.Peer = peer.Snapshot()
	r.Playback = controller.Snapshot()
	r.ReceiverCrash = crashed
	if crashed {
		r.ReceiverStillResponds = options(ctx, address)
		if r.ReceiverStillResponds {
			return errors.New("killed receiver still answered")
		}
		if r.Playback.Policy.OutputKnown || r.Playback.PCM.OutputReleased {
			return errors.New("receiver crash released or confirmed output")
		}
		if r.Peer.Reason != "stream_closed" {
			return errors.New("receiver death was not observed as a stream close")
		}
		if !alsaKernel {
			return nil
		}
		if r.Playback.Binding == nil || !r.Playback.Binding.HandleVerified {
			return errors.New("receiver death did not retain the verified owner")
		}
		lease := r.Playback.Binding.Lease
		foreign := lease
		foreign.Sequence++
		_, err = controller.RecoverOwned(ctx, foreign, time.Now().Add(5*time.Second))
		unchanged := controller.Snapshot()
		r.ForeignLeaseRefused = errors.Is(err, playback.ErrEvidence) && unchanged.PCM == r.Playback.PCM &&
			!unchanged.Policy.OutputKnown && unchanged.Binding != nil && unchanged.Binding.Lease == lease
		if !r.ForeignLeaseRefused {
			return errors.New("foreign recovery lease changed the retained owner")
		}
		_, err = controller.RecoverOwned(ctx, lease, time.Now().Add(5*time.Second))
		recovered := controller.Snapshot()
		r.OwnedRecovery = &recovered
		if err != nil {
			return fmt.Errorf("owned kernel recovery: %w", err)
		}
		if recovered.Binding != nil || !recovered.Policy.OutputKnown || recovered.Policy.Phase != "idle" ||
			!recovered.PCM.OutputReleased || recovered.PCM.Reason != "idle_verified" || recovered.PCM.Token != r.Playback.PCM.Token {
			return errors.New("owned kernel recovery did not reconcile the same PCM generation")
		}
	}
	r.ManagedStop = managed
	r.ExactSyntheticPattern = patternFound(peer.Capture())
	r.ReceiverStillResponds = options(ctx, address)
	deadline := time.Now().Add(time.Second)
	receipt := "PCM_FIXTURE"
	if alsaFile || alsaKernel {
		receipt = "PCM_DEVICE"
	}
	for {
		log := string(output.supervisor.LogTail())
		timing, release, found := strings.Cut(log, "\n")
		if !scheduled {
			release = log
		}
		_, err = fmt.Sscanf(release, receipt+" frames=%d hash=%x released=1", &r.CFrames, &r.CFrameHash)
		if err == nil && (!scheduled || found) {
			if alsaKernel {
				r.Kernel, err = capture.verify(timing, r.CFrames, r.CFrameHash, output.recorded.samples(), managed || crashed)
				if err != nil {
					return err
				}
				if trace {
					r.Kernel.Markers, err = capture.groupMarkers()
					if err != nil {
						return err
					}
				}
			} else if scheduled {
				s := &scheduledReceipt{}
				n, err := fmt.Sscanf(timing, "PCM_TIMING clock=%d packets=%d frames=%d waited=%d max_wait_ns=%d max_late_ns=%d late_over_1ms=%d tail_wait_ns=%d",
					&s.Clock, &s.Packets, &s.Frames, &s.Waited, &s.MaxWaitNS, &s.MaxLateNS, &s.LateOver1MS, &s.TailWaitNS)
				if err != nil || n != 8 || s.Clock != r.Peer.Clock || s.Frames != r.Peer.TimedFrames || s.Waited == 0 {
					return errors.New("clocked sink receipt missing or inconsistent")
				}
				r.Scheduled = s
			}
			if !trace || alsaKernel {
				break
			}
			var markers []sampleMarker
			for _, line := range strings.Split(release, "\n") {
				var m sampleMarker
				if n, err := fmt.Sscanf(line, "PCM_MARKER id=%d due=%d observed=%d", &m.ID, &m.Due, &m.Observed); err == nil && n == 3 {
					if int(m.ID) != len(markers) || m.Due == 0 || m.Observed < m.Due {
						return errors.New("invalid scheduled sample marker")
					}
					markers = append(markers, m)
				}
			}
			if len(markers) == 3 {
				r.Markers = markers
				break
			}
		}
		if time.Now().After(deadline) {
			return errors.New("C null drain or marker receipt absent")
		}
		time.Sleep(10 * time.Millisecond)
	}
	if r.Peer.TimedFrames == 0 || r.Peer.LastPlayTimeNS == 0 || !r.ExactSyntheticPattern || r.CFrames != r.Peer.SessionFrames || r.CFrameHash != r.Peer.SessionHash || (!crashed && !r.ReceiverStillResponds) {
		return errors.New("native media proof incomplete")
	}
	if alsaFile {
		file, err := os.Open("/tmp/sps-alsa-capture.raw")
		if err != nil {
			return err
		}
		defer file.Close()
		hash := fnv.New64a()
		want := int64(r.CFrames) * 4
		n, err := io.Copy(hash, io.LimitReader(file, want+1))
		if err != nil || n != want || hash.Sum64() != r.CFrameHash {
			return errors.New("ALSA output file did not match the accepted PCM")
		}
		r.ALSAFileBytes = n
	}
	return nil
}
func main() {
	stop := flag.Uint64("stop-after-frames", 0, "owned lab stop after this many timed frames")
	crash := flag.Uint64("crash-after-frames", 0, "stop the receiver after this many timed frames to prove unknown ownership")
	glibc227 := flag.Bool("glibc227-receiver", false, "run the private ARM glibc 2.27 Shairport candidate")
	ptpLab := flag.Bool("ptp-lab", false, "use the isolated two-container PTP lab receiver endpoint")
	scheduled := flag.Bool("scheduled-output", false, "measure timed PCM batches in the private null sink")
	trace := flag.Bool("group-trace", false, "measure the three content markers in the private PTP lab")
	startupSilence := flag.Bool("startup-silence", false, "validate and omit untimed startup silence before sending only RAW-clock PCM")
	alsaKernel := flag.Bool("alsa-kernel", false, "use the disposable ARM guest snd-aloop device")
	alsaFile := flag.Bool("alsa-file", false, "use the private ALSA file fixture")
	flag.Parse()
	if *alsaKernel && (!*scheduled || !*ptpLab || !*startupSilence || *glibc227 || *alsaFile) {
		_, _ = io.WriteString(os.Stderr, "-alsa-kernel requires scheduled PTP with startup silence\n")
		os.Exit(2)
	}
	if *startupSilence && (!*scheduled || !*ptpLab) {
		_, _ = io.WriteString(os.Stderr, "-startup-silence requires the scheduled PTP lab\n")
		os.Exit(2)
	}
	if *alsaFile && (*scheduled || *stop > 0 || *crash > 0) {
		_, _ = io.WriteString(os.Stderr, "-alsa-file requires untimed natural stop\n")
		os.Exit(2)
	}
	if *trace && (!*ptpLab || !*scheduled || (*alsaKernel && (*stop > 0 || *crash > 0))) {
		_, _ = io.WriteString(os.Stderr, "-group-trace requires scheduled PTP and a natural stop with ALSA\n")
		os.Exit(2)
	}
	if *stop > 0 && *crash > 0 {
		_, _ = io.WriteString(os.Stderr, "-stop-after-frames and -crash-after-frames are exclusive\n")
		os.Exit(2)
	}
	r := report{Scope: "isolated upstream receiver media; native timing observed, output unscheduled/null; no speaker or acoustics"}
	if err := run(&r, *stop, *crash, *glibc227, *ptpLab, *scheduled, *trace, *alsaFile, *startupSilence, *alsaKernel); err != nil {
		r.Error = err.Error()
	}
	if err := json.NewEncoder(os.Stdout).Encode(r); err != nil {
		_, _ = io.WriteString(os.Stderr, "report failed\n")
	}
	if r.Error != "" {
		os.Exit(1)
	}
}
