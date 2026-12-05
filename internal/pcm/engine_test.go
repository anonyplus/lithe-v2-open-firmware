package pcm

import (
	"bytes"
	"context"
	"errors"
	"io"
	"sync"
	"testing"
	"time"
)

type fixtureDriver struct {
	exchange func(context.Context, Request) (Reply, error)
	close    func() error
}

func (d fixtureDriver) Exchange(ctx context.Context, r Request) (Reply, error) {
	return d.exchange(ctx, r)
}
func (d fixtureDriver) Close() error {
	if d.close != nil {
		return d.close()
	}
	return nil
}
func receipt(r Request) Reply {
	p := Reply{Operation: r.Operation, Sequence: r.Sequence, Token: r.Token, Format: r.Format, FirstFrame: r.FirstFrame, Frames: r.Frames, Effect: Accepted}
	if r.Operation == VerifyIdle {
		p.Effect = Idle
	}
	if r.Operation == Release {
		p.Effect = Released
	}
	return p
}

var stereo = Format{Rate: 44100, Channels: 2, Encoding: S16LE}

func testEngine(t *testing.T, d Driver, limits Limits) *Engine {
	t.Helper()
	e, err := New(d, limits)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), time.Second)
		defer cancel()
		if err := e.Close(ctx); err != nil {
			t.Error(err)
		}
	})
	return e
}
func opened(t *testing.T, e *Engine) Snapshot {
	t.Helper()
	if _, err := e.VerifyIdle(context.Background()); err != nil {
		t.Fatal(err)
	}
	s, err := e.Open(context.Background(), stereo)
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func TestPCMFramesAndProducerEndAreSeparateFromRelease(t *testing.T) {
	calls := 0
	e := testEngine(t, fixtureDriver{exchange: func(_ context.Context, r Request) (Reply, error) { calls++; return receipt(r), nil }}, Limits{})
	if _, err := e.Open(context.Background(), stereo); !errors.Is(err, ErrUnknown) || calls != 0 {
		t.Fatal("unobserved output opened")
	}
	s := opened(t, e)
	if _, err := e.Write(context.Background(), s.Token, []byte{1, 2, 3}); !errors.Is(err, ErrInput) {
		t.Fatal("partial frame accepted")
	}
	if _, err := e.Write(context.Background(), s.Token, make([]byte, 400)); err != nil {
		t.Fatal(err)
	}
	if _, err := e.Release(context.Background(), s.Token); !errors.Is(err, ErrState) {
		t.Fatal("live producer released")
	}
	ended, err := e.EndProducer(context.Background(), s.Token)
	if err != nil || !ended.ProducerEnded || ended.OutputReleased || ended.AcceptedFrames != 100 {
		t.Fatalf("%+v %v", ended, err)
	}
	if _, err := e.Write(context.Background(), s.Token, make([]byte, 4)); !errors.Is(err, ErrState) {
		t.Fatal("samples admitted beyond EOF")
	}
	released, err := e.Release(context.Background(), s.Token)
	if err != nil || !released.OutputReleased || released.Phase != "idle" {
		t.Fatalf("%+v %v", released, err)
	}
	if err := e.ProducerFailed(s.Token); !errors.Is(err, ErrStale) {
		t.Fatal("late producer failure invalidated release")
	}
	second, err := e.Open(context.Background(), stereo)
	if err != nil || second.Token == s.Token {
		t.Fatal("replacement generation absent")
	}
	if _, err := e.Write(context.Background(), s.Token, make([]byte, 4)); !errors.Is(err, ErrStale) || e.Snapshot().Token != second.Token {
		t.Fatal("stale samples reached replacement")
	}
}

func TestDrainRefusalAndMismatchedRepliesRemainUnknown(t *testing.T) {
	for _, mode := range []string{"refused", "generation", "sequence", "offset", "frames", "format"} {
		t.Run(mode, func(t *testing.T) {
			e := testEngine(t, fixtureDriver{exchange: func(_ context.Context, r Request) (Reply, error) {
				p := receipt(r)
				if r.Operation == Release {
					switch mode {
					case "refused":
						p.Effect = Unknown
					case "generation":
						p.Token.Generation++
					case "sequence":
						p.Sequence++
					case "offset":
						p.FirstFrame++
					case "frames":
						p.Frames++
					case "format":
						p.Format.Rate = 48000
					}
				}
				return p, nil
			}}, Limits{})
			s := opened(t, e)
			_, _ = e.EndProducer(context.Background(), s.Token)
			out, err := e.Release(context.Background(), s.Token)
			if !errors.Is(err, ErrEvidence) || out.OutputReleased || out.Phase != "unknown" {
				t.Fatalf("%+v %v", out, err)
			}
			if _, err = e.Open(context.Background(), stereo); !errors.Is(err, ErrUnknown) {
				t.Fatal("uncertain release authorized replacement")
			}
		})
	}
}

func TestCancelledDriverRetainsExclusiveWorkerAndFencesLateReply(t *testing.T) {
	entered, gate := make(chan struct{}), make(chan struct{})
	e := testEngine(t, fixtureDriver{exchange: func(_ context.Context, r Request) (Reply, error) {
		if r.Operation == Open {
			close(entered)
			<-gate
		}
		return receipt(r), nil
	}}, Limits{})
	_, _ = e.VerifyIdle(context.Background())
	ctx, cancel := context.WithCancel(context.Background())
	finished := make(chan error, 1)
	go func() { _, err := e.Open(ctx, stereo); finished <- err }()
	<-entered
	cancel()
	if err := <-finished; !errors.Is(err, context.Canceled) || e.Snapshot().Phase != "unknown" {
		t.Fatal("cancelled open became known")
	}
	queued, stop := context.WithTimeout(context.Background(), 30*time.Millisecond)
	defer stop()
	if _, err := e.VerifyIdle(queued); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatal("new I/O bypassed stuck driver")
	}
	close(gate)
	// A successful late Open must not leave the engine in streaming state.
	if _, err := e.VerifyIdle(context.Background()); err != nil {
		t.Fatal(err)
	}
	if e.Snapshot().Phase != "idle" {
		t.Fatal("explicit idle check not retained")
	}
}

func TestQueueBackpressureAndSampleCopiesAreBounded(t *testing.T) {
	entered, gate := make(chan struct{}), make(chan struct{})
	var mu sync.Mutex
	var captured [][]byte
	first := true
	e := testEngine(t, fixtureDriver{exchange: func(_ context.Context, r Request) (Reply, error) {
		if r.Operation == Write {
			if first {
				first = false
				close(entered)
				<-gate
			}
			mu.Lock()
			captured = append(captured, append([]byte(nil), r.Data...))
			mu.Unlock()
		}
		return receipt(r), nil
	}}, Limits{QueueDepth: 1})
	s := opened(t, e)
	one := make(chan error, 1)
	two := make(chan error, 1)
	go func() { _, err := e.Write(context.Background(), s.Token, []byte{1, 2, 3, 4}); one <- err }()
	<-entered
	data := []byte{5, 6, 7, 8}
	go func() { _, err := e.Write(context.Background(), s.Token, data); two <- err }()
	deadline := time.Now().Add(time.Second)
	for {
		e.mu.Lock()
		queued := len(e.queue) == 1
		e.mu.Unlock()
		if queued {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("queue admission stalled")
		}
		time.Sleep(time.Millisecond)
	}
	data[0] = 99
	if _, err := e.Write(context.Background(), s.Token, make([]byte, 4)); !errors.Is(err, ErrBusy) {
		t.Fatal("queue grew past bound")
	}
	close(gate)
	if err := <-one; err != nil {
		t.Fatal(err)
	}
	if err := <-two; err != nil {
		t.Fatal(err)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(captured) != 2 || captured[1][0] != 5 {
		t.Fatal("queued sample alias")
	}
}

type chunkReader struct {
	data   []byte
	chunk  int
	closed bool
}

func (r *chunkReader) Read(p []byte) (int, error) {
	if len(r.data) == 0 {
		return 0, io.EOF
	}
	n := min(len(p), r.chunk, len(r.data))
	copy(p, r.data[:n])
	r.data = r.data[n:]
	if len(r.data) == 0 {
		return n, io.EOF
	}
	return n, nil
}
func (r *chunkReader) Close() error { r.closed = true; return nil }
func TestFragmentedPCMIngressAndTruncatedFinalFrame(t *testing.T) {
	for _, truncated := range []bool{false, true} {
		t.Run(map[bool]string{false: "complete", true: "truncated"}[truncated], func(t *testing.T) {
			var received []byte
			e := testEngine(t, fixtureDriver{exchange: func(_ context.Context, r Request) (Reply, error) {
				received = append(received, r.Data...)
				return receipt(r), nil
			}}, Limits{MaxPacketBytes: 128})
			s := opened(t, e)
			payload := bytes.Repeat([]byte{1, 2, 3, 4}, 100)
			if truncated {
				payload = append(payload, 7)
			}
			reader := &chunkReader{data: payload, chunk: 7}
			frames, err := e.CopyPCM(context.Background(), s.Token, reader)
			if !reader.closed || frames != 100 || !bytes.Equal(received, payload[:400]) {
				t.Fatal("fragmented frames changed")
			}
			if truncated {
				if !errors.Is(err, io.ErrUnexpectedEOF) || e.Snapshot().Phase != "unknown" {
					t.Fatal("truncated frame became clean EOF")
				}
			} else if err != nil || !e.Snapshot().ProducerEnded || e.Snapshot().OutputReleased {
				t.Fatal("EOF substituted for drain")
			}
		})
	}
}

func TestIngressCancellationClosesReaderWithoutRelease(t *testing.T) {
	e := testEngine(t, fixtureDriver{exchange: func(_ context.Context, r Request) (Reply, error) { return receipt(r), nil }}, Limits{})
	s := opened(t, e)
	reader, writer := io.Pipe()
	defer writer.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Millisecond)
	defer cancel()
	_, err := e.CopyPCM(ctx, s.Token, reader)
	if !errors.Is(err, context.DeadlineExceeded) || e.Snapshot().OutputReleased || e.Snapshot().Phase != "unknown" {
		t.Fatalf("%+v %v", e.Snapshot(), err)
	}
}

func TestCloseDoesNotClaimReleaseOrCreateReplacementWorker(t *testing.T) {
	gate, entered := make(chan struct{}), make(chan struct{})
	d := fixtureDriver{exchange: func(_ context.Context, r Request) (Reply, error) { close(entered); <-gate; return receipt(r), nil }}
	e, err := New(d, Limits{})
	if err != nil {
		t.Fatal(err)
	}
	result := make(chan error, 1)
	go func() { _, err := e.VerifyIdle(context.Background()); result <- err }()
	<-entered
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Millisecond)
	defer cancel()
	if err = e.Close(ctx); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatal("stuck worker disappeared")
	}
	if err = <-result; !errors.Is(err, ErrClosed) || e.Snapshot().OutputReleased {
		t.Fatal("close became release evidence")
	}
	close(gate)
	if err = e.Close(context.Background()); err != nil {
		t.Fatal(err)
	}
}

func TestFormatsAndLimitsFailClosed(t *testing.T) {
	for _, f := range []Format{{Rate: 12345, Channels: 2, Encoding: S16LE}, {Rate: 44100, Channels: 9, Encoding: S16LE}, {Rate: 48000, Channels: 2, Encoding: 99}} {
		if f.FrameBytes() != 0 {
			t.Fatal("unsupported format accepted")
		}
	}
	if _, err := New(fixtureDriver{}, Limits{QueueDepth: 17}); !errors.Is(err, ErrInput) {
		t.Fatal("unbounded queue")
	}
	if _, err := New(fixtureDriver{}, Limits{MaxPacketBytes: 65537}); !errors.Is(err, ErrInput) {
		t.Fatal("unbounded samples")
	}
}

func TestProducerFailureFencesAnInflightOpen(t *testing.T) {
	gate, entered := make(chan struct{}), make(chan struct{})
	e := testEngine(t, fixtureDriver{exchange: func(_ context.Context, r Request) (Reply, error) {
		if r.Operation == Open {
			close(entered)
			<-gate
		}
		return receipt(r), nil
	}}, Limits{})
	_, _ = e.VerifyIdle(context.Background())
	finished := make(chan error, 1)
	go func() { _, err := e.Open(context.Background(), stereo); finished <- err }()
	<-entered
	if err := e.ProducerFailed(e.Snapshot().Token); err != nil {
		t.Fatal(err)
	}
	close(gate)
	if err := <-finished; !errors.Is(err, ErrUnknown) || e.Snapshot().Phase != "unknown" {
		t.Fatal("late open cleared producer failure")
	}
}

func TestEngineCloseCancelsActiveIngress(t *testing.T) {
	e := testEngine(t, fixtureDriver{exchange: func(_ context.Context, r Request) (Reply, error) { return receipt(r), nil }}, Limits{})
	s := opened(t, e)
	reader, writer := io.Pipe()
	defer writer.Close()
	finished := make(chan error, 1)
	go func() { _, err := e.CopyPCM(context.Background(), s.Token, reader); finished <- err }()
	deadline := time.Now().Add(time.Second)
	for {
		e.mu.Lock()
		active := e.ingressActive
		e.mu.Unlock()
		if active {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("ingress not admitted")
		}
		time.Sleep(time.Millisecond)
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	if err := e.Close(ctx); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-finished:
		if !errors.Is(err, context.Canceled) {
			t.Fatal(err)
		}
	case <-ctx.Done():
		t.Fatal("reader survived engine close")
	}
}
