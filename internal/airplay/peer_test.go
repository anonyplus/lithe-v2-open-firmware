package airplay

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"io"
	"net"
	"strings"
	"sync"
	"testing"
	"time"

	"speakerplatform/internal/pcm"
	"speakerplatform/internal/playback"
	"speakerplatform/internal/receiver"
	"speakerplatform/internal/source"
)

type nullDriver struct {
	mu         sync.Mutex
	active     bool
	bytes      []byte
	timing     pcm.Timing
	firstFrame uint64
}

func (d *nullDriver) Exchange(_ context.Context, r pcm.Request) (pcm.Reply, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	effect := pcm.Accepted
	switch r.Operation {
	case pcm.VerifyIdle:
		if d.active {
			effect = pcm.Unknown
		} else {
			effect = pcm.Idle
		}
	case pcm.Open:
		d.active = true
	case pcm.Write:
		d.bytes = append(d.bytes, r.Data...)
		d.timing = r.Timing
		d.firstFrame = r.FirstFrame
	case pcm.Release:
		d.active = false
		effect = pcm.Released
	}
	return pcm.Reply{Operation: r.Operation, Sequence: r.Sequence, Token: r.Token, Format: r.Format, FirstFrame: r.FirstFrame, Frames: r.Frames, Timing: r.Timing, Effect: effect}, nil
}
func (d *nullDriver) Close() error { return nil }

type wireClient struct {
	conn       net.Conn
	nonce      [16]byte
	sequence   uint64
	session    uint64
	connection uint32
	format     pcm.Format
	frames     uint64
}

func (c *wireClient) request(t *testing.T, op Operation, data []byte) Effect {
	t.Helper()
	return c.requestSample(t, op, data, 1)
}
func (c *wireClient) requestSample(t *testing.T, op Operation, data []byte, sampleType uint16) Effect {
	t.Helper()
	c.sequence++
	h := Header{Operation: op, Sequence: c.sequence, Session: c.session, Nonce: c.nonce, Format: c.format, FirstFrame: c.frames, Connection: c.connection, Clock: 1}
	if op == Hello {
		h.Session = 0
		h.Connection = 0
		h.Format = pcm.Format{}
		h.FirstFrame = 0
	}
	if op == Open || op == Ready {
		h.FirstFrame = 0
	}
	if op == Audio {
		h.Frames = uint32(len(data) / c.format.FrameBytes())
		h.PayloadBytes = uint32(len(data))
		h.SampleType = sampleType
		if sampleType == 1 {
			h.RTP = 12345 + uint32(c.frames)
			h.PlayTimeNS = 1000000000 + c.frames*1000000000/uint64(c.format.Rate)
		}
	}
	_ = c.conn.SetDeadline(time.Now().Add(3 * time.Second))
	packet := append(encode(h, "SPSN", 0), data...)
	if _, err := c.conn.Write(packet); err != nil {
		t.Fatal(err)
	}
	var ack [HeaderBytes]byte
	if _, err := io.ReadFull(c.conn, ack[:]); err != nil {
		t.Fatal(err)
	}
	if string(ack[:4]) != "SPSA" {
		t.Fatal("wrong acknowledgement magic")
	}
	effect := Effect(binary.LittleEndian.Uint16(ack[84:86]))
	expected := encode(h, "SPSA", effect)
	if !bytes.Equal(ack[:], expected) {
		t.Fatal("ack correlation failed")
	}
	if op == Audio && effect == Accepted {
		c.frames += uint64(h.Frames)
	}
	return effect
}
func setup(t *testing.T) (*Peer, *playback.Controller, *wireClient, *nullDriver) {
	t.Helper()
	return setupPeer(t, false)
}

func setupPeer(t *testing.T, priming bool) (*Peer, *playback.Controller, *wireClient, *nullDriver) {
	t.Helper()
	server, client := net.Pipe()
	out := &nullDriver{}
	engine, err := pcm.New(out, pcm.Limits{})
	if err != nil {
		t.Fatal(err)
	}
	config := Config{Process: receiver.Token{ID: "shairport", Instance: strings.Repeat("a", 32), Generation: 1}, Nonce: strings.Repeat("b", 32), Format: pcm.Format{Rate: 44100, Channels: 2, Encoding: pcm.S16LE}, LabNullOutput: true, Scheduled: priming, StartupSilence: priming, CaptureBytes: 64}
	p, err := New(server, config)
	if err != nil {
		t.Fatal(err)
	}
	controller, err := playback.New("airplay_test", engine, []playback.Registration{{Source: source.AirPlay, Producer: p, Format: config.Format, Scope: "lab_candidate"}})
	if err != nil {
		t.Fatal(err)
	}
	if err = p.Attach(controller); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	done := make(chan error, 1)
	go func() { done <- p.Serve(ctx) }()
	t.Cleanup(func() {
		cancel()
		_ = client.Close()
		_ = p.Close()
		select {
		case <-done:
		case <-time.After(time.Second):
			t.Error("native reader survived close")
		}
		stop, finish := context.WithTimeout(context.Background(), time.Second)
		defer finish()
		_ = engine.Close(stop)
	})
	c := &wireClient{conn: client, session: 1, connection: 7, format: config.Format}
	for i := range c.nonce {
		c.nonce[i] = 0xbb
	}
	return p, controller, c, out
}
func start(t *testing.T, c *wireClient) {
	t.Helper()
	if c.request(t, Hello, nil) != Accepted || c.request(t, Open, nil) != Accepted || c.request(t, Ready, nil) != Accepted {
		t.Fatal("native negotiation refused")
	}
}
func TestNativeFormatReadySamplesTimingAndStop(t *testing.T) {
	p, controller, c, out := setup(t)
	start(t, c)
	payload := []byte{1, 2, 3, 4, 5, 6, 7, 8}
	if c.request(t, Audio, payload) != Accepted || c.request(t, Flush, nil) != Accepted {
		t.Fatal("native media rejected")
	}
	if !controller.Snapshot().Policy.OutputKnown || p.Snapshot().TimedFrames != 2 || p.Snapshot().LastRTP != 12345 || p.Snapshot().LastPlayTimeNS != 1000000000 || !bytes.Equal(p.Capture(), payload) {
		t.Fatal("native timing/sample evidence changed")
	}
	if c.request(t, Stop, nil) != Accepted || controller.Snapshot().Policy.Phase != "idle" || !controller.Snapshot().PCM.OutputReleased {
		t.Fatal("native stop did not drain")
	}
	out.mu.Lock()
	defer out.mu.Unlock()
	if !bytes.Equal(out.bytes, payload) {
		t.Fatal("PCM bytes changed")
	}
}
func TestUntimedAudioIsSeparatedFromTimedEvidence(t *testing.T) {
	p, _, c, out := setup(t)
	start(t, c)
	payload := []byte{9, 8, 7, 6, 5, 4, 3, 2}
	if c.requestSample(t, Audio, payload, 0) != Accepted {
		t.Fatal("untimed native audio rejected")
	}
	s := p.Snapshot()
	if s.UntimedFrames != 2 || s.TimedFrames != 0 || s.LastRTP != 0 || s.LastPlayTimeNS != 0 {
		t.Fatal("untimed audio claimed timed evidence")
	}
	if len(p.Capture()) != 0 {
		t.Fatal("untimed audio became timing evidence")
	}
	out.mu.Lock()
	defer out.mu.Unlock()
	if !bytes.Equal(out.bytes, payload) {
		t.Fatal("untimed audio was not delivered to PCM")
	}
}
func TestTimedPCMStartupSilenceKeepsWireAndOutputPositionsSeparate(t *testing.T) {
	p, controller, c, out := setupPeer(t, true)
	start(t, c)
	quiet := []byte{0, 0, 1, 0, 255, 255, 0, 0}
	if c.requestSample(t, Audio, quiet, 0) != Accepted {
		t.Fatal("quiet startup prefix rejected")
	}
	if s := p.Snapshot(); s.SessionPrimingFrames != 2 || s.SessionFrames != 0 || len(p.Capture()) != 0 {
		t.Fatalf("startup prefix entered output evidence: %+v", s)
	}
	media := []byte{2, 0, 3, 0}
	if c.request(t, Audio, media) != Accepted || c.request(t, Stop, nil) != Accepted {
		t.Fatal("timed media or verified release rejected")
	}
	if s := p.Snapshot(); s.SessionFrames != 1 || s.SessionPrimingFrames != 2 || s.TimedFrames != 1 || !controller.Snapshot().PCM.OutputReleased {
		t.Fatalf("timed output proof incorrect: %+v", s)
	}
	out.mu.Lock()
	defer out.mu.Unlock()
	if !bytes.Equal(out.bytes, media) || out.firstFrame != 0 || out.timing.Clock != pcm.ClockMonotonicRaw || out.timing.PlayTimeNS != 1000000000+uint64(2)*1000000000/44100 {
		t.Fatalf("unexpected PCM output: %v frame=%d timing=%+v", out.bytes, out.firstFrame, out.timing)
	}
}

func TestTimedPCMRejectsUnverifiedUntimedData(t *testing.T) {
	for _, mode := range []string{"audible", "after_timed", "excess_prefix"} {
		t.Run(mode, func(t *testing.T) {
			p, controller, c, out := setupPeer(t, true)
			start(t, c)
			data := make([]byte, 4)
			switch mode {
			case "audible":
				data[0] = 2
			case "after_timed":
				if c.request(t, Audio, data) != Accepted {
					t.Fatal("timed block rejected")
				}
			case "excess_prefix":
				remaining := uint64(c.format.Rate) * maxPrimingSeconds
				for remaining > 0 {
					frames := min(remaining, 4096)
					if c.requestSample(t, Audio, make([]byte, frames*4), 0) != Accepted {
						t.Fatal("in-bounds prefix rejected")
					}
					remaining -= frames
				}
			}
			h := Header{Operation: Audio, Sequence: c.sequence + 1, Session: c.session, Connection: c.connection, Nonce: c.nonce, Format: c.format, Clock: 1, FirstFrame: c.frames, Frames: 1, PayloadBytes: 4}
			_ = c.conn.SetDeadline(time.Now().Add(time.Second))
			if _, err := c.conn.Write(append(encode(h, "SPSN", 0), data...)); err != nil {
				t.Fatal(err)
			}
			var ack [HeaderBytes]byte
			if _, err := io.ReadFull(c.conn, ack[:]); !errors.Is(err, io.EOF) {
				t.Fatalf("unsafe untimed block did not close stream: %v", err)
			}
			deadline := time.Now().Add(time.Second)
			for controller.Snapshot().Policy.OutputKnown && time.Now().Before(deadline) {
				time.Sleep(time.Millisecond)
			}
			if p.Snapshot().Reason != "stream_closed" || controller.Snapshot().Policy.OutputKnown || controller.Snapshot().PCM.OutputReleased {
				t.Fatal("unverified output became released")
			}
			out.mu.Lock()
			defer out.mu.Unlock()
			want := 0
			if mode == "after_timed" {
				want = len(data)
			}
			if len(out.bytes) != want {
				t.Fatal("unsafe untimed block reached PCM")
			}
		})
	}
}

func TestAudioBeforeReadyFailsClosed(t *testing.T) {
	p, controller, c, _ := setup(t)
	if c.request(t, Hello, nil) != Accepted || c.request(t, Open, nil) != Accepted {
		t.Fatal("native negotiation refused")
	}
	h := Header{Operation: Audio, Sequence: c.sequence + 1, Session: c.session, Connection: c.connection, Nonce: c.nonce, Format: c.format, Clock: 1, Frames: 2, PayloadBytes: 8, SampleType: 1, RTP: 1, PlayTimeNS: 1}
	_ = c.conn.SetDeadline(time.Now().Add(2 * time.Second))
	if _, err := c.conn.Write(append(encode(h, "SPSN", 0), make([]byte, 8)...)); err != nil {
		t.Fatal(err)
	}
	var b [1]byte
	if _, err := c.conn.Read(b[:]); err == nil {
		t.Fatal("pre-Ready audio left the peer usable")
	}
	if p.Snapshot().TimedFrames != 0 || controller.Snapshot().PCM.OutputReleased {
		t.Fatal("pre-Ready audio produced evidence")
	}
}
func TestReconnectUsesNewSessionAndResetsEvidence(t *testing.T) {
	p, controller, c, _ := setup(t)
	start(t, c)
	if c.request(t, Audio, []byte{1, 2, 3, 4}) != Accepted || c.request(t, Stop, nil) != Accepted {
		t.Fatal("first native session failed")
	}
	if !controller.Snapshot().PCM.OutputReleased || p.Snapshot().Sessions != 1 {
		t.Fatal("first session did not close cleanly")
	}
	c.session, c.frames = 2, 0
	if c.request(t, Open, nil) != Accepted || c.request(t, Ready, nil) != Accepted {
		t.Fatal("second native session refused")
	}
	if len(p.Capture()) != 0 || p.Snapshot().SessionFrames != 0 {
		t.Fatal("second session inherited first session evidence")
	}
	// Four bytes is exactly one S16LE stereo frame.
	if c.request(t, Audio, []byte{5, 6, 7, 8}) != Accepted {
		t.Fatal("second native session rejected audio")
	}
	if s := p.Snapshot(); s.Sessions != 2 || s.SessionFrames != 1 {
		t.Fatalf("second session evidence is wrong: sessions=%d frames=%d", s.Sessions, s.SessionFrames)
	}
}
func TestStaleSessionReopenFailsClosed(t *testing.T) {
	p, _, c, _ := setup(t)
	start(t, c)
	if c.request(t, Stop, nil) != Accepted {
		t.Fatal("native stop refused")
	}
	h := Header{Operation: Open, Sequence: c.sequence + 1, Session: c.session, Connection: c.connection, Nonce: c.nonce, Format: c.format, Clock: 1}
	_ = c.conn.SetDeadline(time.Now().Add(2 * time.Second))
	if _, err := c.conn.Write(encode(h, "SPSN", 0)); err != nil {
		t.Fatal(err)
	}
	var b [1]byte
	if _, err := c.conn.Read(b[:]); err == nil {
		t.Fatal("stale session number reopened")
	}
	if p.Snapshot().Sessions != 1 {
		t.Fatal("stale session counted")
	}
}
func TestSecondOpenIsRefusedWhileASessionIsActive(t *testing.T) {
	p, _, c, _ := setup(t)
	start(t, c)
	h := Header{Operation: Open, Sequence: c.sequence + 1, Session: 2, Connection: c.connection, Nonce: c.nonce, Format: c.format, Clock: 1}
	_ = c.conn.SetDeadline(time.Now().Add(2 * time.Second))
	if _, err := c.conn.Write(encode(h, "SPSN", 0)); err != nil {
		t.Fatal(err)
	}
	var b [1]byte
	if _, err := c.conn.Read(b[:]); err == nil {
		t.Fatal("concurrent second session was admitted")
	}
	if p.Snapshot().Sessions != 1 {
		t.Fatal("refused session counted")
	}
}
func TestFlushAndPollNeverReleaseOutput(t *testing.T) {
	p, controller, c, _ := setup(t)
	start(t, c)
	if c.request(t, Audio, []byte{1, 2, 3, 4}) != Accepted {
		t.Fatal("native audio rejected")
	}
	before := p.Snapshot()
	for i := 0; i < 3; i++ {
		if c.request(t, Flush, nil) != Accepted || c.request(t, Poll, nil) != Accepted {
			t.Fatal("idle flush/poll refused")
		}
	}
	after := p.Snapshot()
	if after.Packets != before.Packets || after.TimedFrames != before.TimedFrames {
		t.Fatal("flush or poll invented frame evidence")
	}
	if after.Flushes != before.Flushes+3 || after.Polls != before.Polls+3 || after.SessionFrames != before.SessionFrames {
		t.Fatal("flush/poll counters are wrong")
	}
	if !controller.Snapshot().Policy.OutputKnown || controller.Snapshot().PCM.OutputReleased {
		t.Fatal("flush or poll released the output")
	}
}
func TestCaptureStaysBounded(t *testing.T) {
	p, _, c, _ := setup(t)
	start(t, c)
	if c.request(t, Audio, make([]byte, 128)) != Accepted {
		t.Fatal("bounded native audio rejected")
	}
	if got := len(p.Capture()); got != 64 {
		t.Fatalf("capture bound is %d, want 64", got)
	}
	if p.Snapshot().CaptureBytes != 64 || p.Snapshot().SessionFrames != 32 {
		t.Fatal("bounded evidence counters are wrong")
	}
}
func TestManagedStopWorksThroughPollWithoutMoreAudio(t *testing.T) {
	p, controller, c, _ := setup(t)
	start(t, c)
	state := controller.Snapshot()
	finished := make(chan error, 1)
	go func() {
		_, err := controller.Release(context.Background(), state.Policy.Active.Ticket, time.Now().Add(2*time.Second))
		finished <- err
	}()
	deadline := time.Now().Add(time.Second)
	for p.Snapshot().StopRequests == 0 {
		if time.Now().After(deadline) {
			t.Fatal("managed stop not requested")
		}
		time.Sleep(time.Millisecond)
	}
	if c.request(t, Poll, nil) != StopRequested || c.request(t, Stop, nil) != Accepted {
		t.Fatal("quiescent native stop failed")
	}
	if err := <-finished; err != nil {
		t.Fatal(err)
	}
	if !controller.Snapshot().Policy.OutputKnown || controller.Snapshot().Policy.Phase != "idle" {
		t.Fatal("managed native stop not verified")
	}
}
func TestNativeDisconnectDoesNotReleaseOutput(t *testing.T) {
	p, controller, c, _ := setup(t)
	start(t, c)
	_ = c.conn.Close()
	deadline := time.Now().Add(time.Second)
	for controller.Snapshot().Policy.OutputKnown {
		if time.Now().After(deadline) {
			t.Fatal("disconnect not observed")
		}
		time.Sleep(time.Millisecond)
	}
	if controller.Snapshot().PCM.OutputReleased || p.Ready(context.Background()) == nil {
		t.Fatal("disconnect became healthy idle")
	}
}
func TestWireRejectsNonceReplayMalformedAndAmbiguousTiming(t *testing.T) {
	valid := Header{Operation: Audio, Sequence: 1, Session: 1, Connection: 1, Format: pcm.Format{Rate: 44100, Channels: 2, Encoding: pcm.S16LE}, Frames: 2, PayloadBytes: 8, SampleType: 1, Clock: 1, PlayTimeNS: 1000}
	for _, mode := range []string{"short", "effect", "reserved", "clock", "alignment", "untimed", "oversize", "zero_connection"} {
		t.Run(mode, func(t *testing.T) {
			b := encode(valid, "SPSN", 0)
			switch mode {
			case "short":
				b = b[:31]
			case "effect":
				b[84] = 1
			case "reserved":
				b[88] = 1
			case "clock":
				b[70] = 99
			case "alignment":
				b[60] = 7
			case "untimed":
				b[68] = 0
			case "oversize":
				binary.LittleEndian.PutUint32(b[60:64], MaxPayload+1)
			case "zero_connection":
				binary.LittleEndian.PutUint32(b[80:84], 0)
			}
			if _, err := decode(b); !errors.Is(err, ErrProtocol) {
				t.Fatal("invalid native frame accepted")
			}
		})
	}
	for _, mode := range []string{"nonce", "replay"} {
		t.Run(mode, func(t *testing.T) {
			p, _, c, _ := setup(t)
			_ = c.request(t, Hello, nil)
			h := Header{Operation: Open, Sequence: 2, Session: 1, Connection: 7, Nonce: c.nonce, Format: c.format, Clock: 1}
			if mode == "nonce" {
				h.Nonce[0]++
			} else {
				h.Sequence = 1
			}
			_, _ = c.conn.Write(encode(h, "SPSN", 0))
			_ = c.conn.SetReadDeadline(time.Now().Add(time.Second))
			var b [1]byte
			if _, err := c.conn.Read(b[:]); err == nil {
				t.Fatal("bad native peer remained usable")
			}
			if p.Snapshot().Sessions != 0 {
				t.Fatal("bad native peer started session")
			}
		})
	}
}
func TestNativeRequiresExplicitLabScopeAndBoundedCapture(t *testing.T) {
	server, client := net.Pipe()
	defer server.Close()
	defer client.Close()
	config := Config{Process: receiver.Token{ID: "sps", Instance: strings.Repeat("a", 32), Generation: 1}, Nonce: strings.Repeat("b", 32), Format: pcm.Format{Rate: 44100, Channels: 2, Encoding: pcm.S16LE}}
	if _, err := New(server, config); err == nil {
		t.Fatal("unscheduled output silently enabled")
	}
	config.LabNullOutput = true
	config.CaptureBytes = 65537
	if _, err := New(server, config); err == nil {
		t.Fatal("unbounded capture")
	}
}

type mockGate struct {
	allow bool
	err   error
}

func (m *mockGate) CheckAdmission(src source.Source) error {
	if !m.allow {
		if m.err != nil {
			return m.err
		}
		return errors.New("source_disabled: airplay")
	}
	return nil
}

func TestNativeAirPlayGatedByAdmissionPolicy(t *testing.T) {
	p, controller, c, _ := setup(t)
	gate := &mockGate{allow: false, err: errors.New("source_disabled: airplay receiver is disabled")}
	controller.SetAdmissionChecker(gate)

	if c.request(t, Hello, nil) != Accepted {
		t.Fatal("expected Hello accepted")
	}

	// Attempt Open operation - must be strictly rejected
	status := c.request(t, Open, nil)
	if status != Rejected {
		t.Fatalf("expected Open operation to be Rejected by admission policy, got %v", status)
	}

	// Verify peer current session was cleaned up
	p.mu.Lock()
	cur := p.current
	p.mu.Unlock()
	if cur != nil {
		t.Fatal("expected current session to be reset to nil after rejection")
	}

	// Permit AirPlay and verify connection succeeds
	gate.allow = true
	c.session++
	if c.request(t, Open, nil) != Accepted {
		t.Fatal("expected Open operation to be Accepted once permitted by admission policy")
	}
}
func FuzzNativeHeader(f *testing.F) {
	f.Add(encode(Header{Operation: Hello, Sequence: 1, Clock: 1}, "SPSN", 0))
	f.Add([]byte("SPSN"))
	f.Add(encode(Header{Operation: Audio, Sequence: 2, Session: 1, Connection: 1, Format: pcm.Format{Rate: 44100, Channels: 2, Encoding: pcm.S16LE}, Clock: 1, Frames: 1, PayloadBytes: 4, SampleType: 1, PlayTimeNS: 1}, "SPSN", 0))
	f.Fuzz(func(t *testing.T, b []byte) {
		h, err := decode(b)
		if err != nil {
			return
		}
		if len(b) != 96 || h.PayloadBytes > MaxPayload || h.Frames > 4096 {
			t.Fatal("unbounded native header")
		}
		if !bytes.Equal(encode(h, "SPSN", 0), b) {
			t.Fatal("unvalidated reserved data")
		}
	})
}
