// Kernel helpers are used only by the explicit, isolated ARM guest probe.
package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"hash/fnv"
	"net"
	"os"
	"os/exec"
	"strings"
	"sync"
	"time"

	"speakerplatform/internal/airplay"
	"speakerplatform/internal/pcm"
)

const guestSMI = "/dev/shm/nqptp-native-media"
const guestPCMCapacity = 32 * 44100 * 4

func verifyGuest(ctx context.Context) error {
	machine, err := os.ReadFile("/proc/device-tree/compatible")
	if err != nil || !bytes.Contains(machine, []byte("linux,dummy-virt\x00")) {
		return errors.New("ALSA lab requires the QEMU virt guest")
	}
	cards, err := os.ReadFile("/proc/asound/cards")
	if err != nil || !strings.Contains(string(cards), "0 [Loopback") || strings.Count(string(cards), "[") != 1 {
		return errors.New("ALSA lab requires only card 0 snd-aloop")
	}
	control, err := net.Dial("udp4", "127.0.0.1:9000")
	if err != nil {
		return err
	}
	defer control.Close()
	deadline := time.NewTimer(5 * time.Second)
	defer deadline.Stop()
	tick := time.NewTicker(25 * time.Millisecond)
	defer tick.Stop()
	for {
		data, err := os.ReadFile(guestSMI)
		if err == nil && len(data) == 88 && binary.LittleEndian.Uint16(data) == 11 {
			return nil
		}
		if len(data) == 0 {
			_, _ = control.Write([]byte("/nqptp-native-media T\x00"))
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-deadline.C:
			return errors.New("guest NQPTP SMI 11 not ready")
		case <-tick.C:
		}
	}
}

func reportGuestClock(ctx context.Context) {
	tick := time.NewTicker(25 * time.Millisecond)
	defer tick.Stop()
	var clock, stamp uint64
	var count int
	for {
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		}
		next, now, _, ok := guestClockSample()
		if !ok {
			continue
		}
		if next != clock {
			clock, stamp, count = next, 0, 0
		}
		if now > stamp {
			stamp = now
			count++
			if count == 3 {
				fmt.Fprintf(os.Stderr, "AP2_GUEST_CLOCK %016x\n", clock)
			}
		}
	}
}

func guestClockSample() (clock, raw, offset uint64, ok bool) {
	data, err := os.ReadFile(guestSMI)
	if err != nil || len(data) != 88 || binary.LittleEndian.Uint16(data) != 11 || !bytes.Equal(data[8:48], data[48:88]) {
		return 0, 0, 0, false
	}
	clock, raw, offset = binary.LittleEndian.Uint64(data[8:]), binary.LittleEndian.Uint64(data[16:]), binary.LittleEndian.Uint64(data[24:])
	return clock, raw, offset, clock != 0 && raw != 0
}

type kernelMarker struct {
	ID                    uint32 `json:"id"`
	CaptureFrame          uint64 `json:"capture_frame"`
	RawNS                 uint64 `json:"raw_ns"`
	PTPNS                 uint64 `json:"ptp_ns"`
	Clock                 string `json:"clock"`
	TimestampAgeNS        uint64 `json:"timestamp_age_ns"`
	ClockSampleDistanceNS uint64 `json:"clock_sample_distance_ns"`
}

func readCaptureMarkers(reader *bufio.Reader, markers chan<- kernelMarker) {
	defer close(markers)
	scanner := bufio.NewScanner(reader)
	for scanner.Scan() {
		var m kernelMarker
		n, err := fmt.Sscanf(scanner.Text(), "CAPTURE_MARKER id=%d frame=%d raw=%d timestamp_age_ns=%d",
			&m.ID, &m.CaptureFrame, &m.RawNS, &m.TimestampAgeNS)
		if n != 4 || err != nil || m.RawNS == 0 || m.TimestampAgeNS > 30_000_000 {
			continue
		}
		var clock, raw, offset uint64
		var ok bool
		for attempt := 0; attempt < 5 && !ok; attempt++ {
			clock, raw, offset, ok = guestClockSample()
		}
		distance := max(m.RawNS, raw) - min(m.RawNS, raw)
		if !ok || offset == 0 || distance > 1_500_000_000 {
			continue
		}
		m.Clock = fmt.Sprintf("%016x", clock)
		m.PTPNS = m.RawNS + offset // NQPTP encodes the offset modulo 2^64.
		m.ClockSampleDistanceNS = distance
		select {
		case markers <- m:
		default:
			return
		}
	}
}

type guestCapture struct {
	cmd     *exec.Cmd
	file    *os.File
	markers chan kernelMarker
}

func startGuestCapture(ctx context.Context, trace bool) (*guestCapture, error) {
	f, err := os.CreateTemp("/tmp", "alsa-capture-")
	if err != nil {
		return nil, err
	}
	mode := "--stream"
	if trace {
		mode = "--markers"
	}
	c := &guestCapture{cmd: exec.CommandContext(ctx, "/bin/alsa-capture", mode), file: f}
	c.cmd.Stdout = f
	stderr, err := c.cmd.StderrPipe()
	if err == nil {
		err = c.cmd.Start()
	}
	if err != nil {
		c.close()
		return nil, err
	}
	reader := bufio.NewReader(stderr)
	ready, err := reader.ReadString('\n')
	if err != nil || ready != "CAPTURE_READY\n" {
		c.close()
		return nil, fmt.Errorf("kernel capture failed readiness: %q (%v)", ready, err)
	}
	if trace {
		c.markers = make(chan kernelMarker, 3)
		go readCaptureMarkers(reader, c.markers)
	}
	return c, nil
}

func (c *guestCapture) groupMarkers() ([]kernelMarker, error) {
	deadline := time.NewTimer(time.Second)
	defer deadline.Stop()
	var markers []kernelMarker
	for len(markers) < 3 {
		select {
		case marker, ok := <-c.markers:
			if !ok || marker.ID != uint32(len(markers)) ||
				(len(markers) > 0 && (marker.Clock != markers[0].Clock || marker.PTPNS <= markers[len(markers)-1].PTPNS)) {
				return markers, errors.New("missing, unordered or mismatched ALSA group marker")
			}
			markers = append(markers, marker)
		case <-deadline.C:
			return markers, errors.New("timed out waiting for ALSA group markers")
		}
	}
	return markers, nil
}

func (c *guestCapture) close() {
	if c.cmd.Process != nil && c.cmd.ProcessState == nil {
		_ = c.cmd.Process.Kill()
		_ = c.cmd.Wait()
	}
	_ = c.file.Close()
	_ = os.Remove(c.file.Name())
}

// guestPCM retains bounded accepted bytes for comparison with independent capture.
type guestPCM struct {
	pcm.Driver
	mu   sync.Mutex
	data []byte
}

func (g *guestPCM) Exchange(ctx context.Context, req pcm.Request) (pcm.Reply, error) {
	reply, err := g.Driver.Exchange(ctx, req)
	if err == nil && req.Operation == pcm.Write && reply.Effect == pcm.Accepted {
		g.mu.Lock()
		if len(req.Data) <= cap(g.data)-len(g.data) {
			g.data = append(g.data, req.Data...)
		}
		g.mu.Unlock()
	}
	return reply, err
}

func (g *guestPCM) samples() []byte {
	g.mu.Lock()
	defer g.mu.Unlock()
	return append([]byte(nil), g.data...)
}

type kernelReceipt struct {
	Markers           []kernelMarker `json:"markers,omitempty"`
	StartLateNS       uint64         `json:"start_late_ns"`
	Observations      uint64         `json:"observations"`
	MaxBoundaryNS     uint64         `json:"max_boundary_error_ns"`
	LastDelay         uint64         `json:"last_delay_frames"`
	PrimedFrames      uint64         `json:"primed_frames"`
	CaptureFrames     int            `json:"capture_frames"`
	ExactPrefix       bool           `json:"exact_prefix"`
	FullHashMatched   bool           `json:"full_hash_matched"`
	ExactFrames       uint64         `json:"exact_frames"`
	ClearedTailFrames uint64         `json:"cleared_tail_frames,omitempty"`
}

func (c *guestCapture) verify(timing string, frames, digest uint64, expected []byte, interrupted bool) (*kernelReceipt, error) {
	r := &kernelReceipt{}
	n, err := fmt.Sscanf(timing, "PCM_ALSA_TIMING start_late_ns=%d observations=%d max_boundary_error_ns=%d last_delay_frames=%d primed_frames=%d",
		&r.StartLateNS, &r.Observations, &r.MaxBoundaryNS, &r.LastDelay, &r.PrimedFrames)
	if err != nil || n != 5 || r.Observations == 0 || len(expected) < 65536 || uint64(len(expected)/4) != frames {
		return r, errors.New("timed ALSA receipt or bounded PCM reference absent")
	}
	hash := fnv.New64a()
	_, _ = hash.Write(expected)
	if hash.Sum64() != digest {
		return r, errors.New("PCM reference and ALSA receipt disagree")
	}
	deadline := time.Now().Add(150 * time.Millisecond)
	for {
		data, err := os.ReadFile(c.file.Name())
		if err != nil {
			return r, err
		}
		r.CaptureFrames = len(data) / 4
		compareCapture(r, data, expected)
		if r.FullHashMatched {
			return r, nil
		}
		if time.Now().After(deadline) {
			// snd-aloop can zero its last capture interval on a non-silent
			// drain. Keep this tolerance specific to an interrupted guest run.
			if interrupted && r.ClearedTailFrames > 0 && r.ClearedTailFrames <= 512 {
				return r, nil
			}
			return r, errors.New("independent ALSA capture did not match timed PCM")
		}
		time.Sleep(15 * time.Millisecond)
	}
}

func compareCapture(r *kernelReceipt, data, expected []byte) {
	const prefixBytes = 65536
	var zero [4]byte
	for start := 0; start+len(expected) <= len(data); {
		match := bytes.Index(data[start:], expected[:prefixBytes])
		if match < 0 {
			break
		}
		offset := start + match
		start = offset + 1
		if offset%4 != 0 || len(data)-offset < len(expected) {
			continue
		}
		r.ExactPrefix = true
		observed := data[offset : offset+len(expected)]
		if bytes.Equal(observed, expected) {
			r.ExactFrames = uint64(len(expected) / 4)
			r.ClearedTailFrames = 0
			r.FullHashMatched = true
			return
		}
		i := prefixBytes
		for i < len(expected) && bytes.Equal(observed[i:i+4], expected[i:i+4]) {
			i += 4
		}
		if exact := uint64(i / 4); exact > r.ExactFrames {
			r.ExactFrames = exact
			r.ClearedTailFrames = 0
			// The last interval can contain matching frames after the
			// cleared region. Count only frames actually replaced by zero.
			if len(expected)-i > 512*4 {
				continue
			}
			var cleared uint64
			for ; i < len(expected); i += 4 {
				if bytes.Equal(observed[i:i+4], expected[i:i+4]) {
					continue
				}
				if !bytes.Equal(observed[i:i+4], zero[:]) {
					cleared = 0
					break
				}
				cleared++
			}
			r.ClearedTailFrames = cleared
		}
	}
}

type audioTraceLog struct {
	mu     sync.Mutex
	recent [48]airplay.AudioTrace
	count  int
}

func (log *audioTraceLog) observe(t airplay.AudioTrace) {
	if t.AfterAckNS < t.BeforeAckNS || t.BeforeAckNS < t.AfterWriteNS || t.AfterWriteNS < t.BeforeWriteNS {
		return
	}
	log.mu.Lock()
	log.recent[log.count%len(log.recent)] = t
	log.count++
	log.mu.Unlock()
}

func (log *audioTraceLog) write() {
	log.mu.Lock()
	defer log.mu.Unlock()
	for i := max(0, log.count-len(log.recent)); i < log.count; i++ {
		t := log.recent[i%len(log.recent)]
		fmt.Fprintf(os.Stderr, "AP2_GO_TIMING due_ns=%d before_write_ns=%d after_write_ns=%d before_ack_ns=%d after_ack_ns=%d\n",
			t.DueNS, t.BeforeWriteNS, t.AfterWriteNS, t.BeforeAckNS, t.AfterAckNS)
	}
}
