package pairingclient

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"speakerplatform/internal/control"
	"speakerplatform/internal/pairing"
)

func watchEvent(boot string, revision uint64, kind string) StreamEvent {
	state := control.Snapshot{APIVersion: 1, SchemaVersion: "1.3", BootID: boot,
		Revision: revision, Backend: "simulated", Settings: map[string]control.Setting{}}
	return StreamEvent{ID: fmt.Sprintf("%s:%d", boot, revision), Type: kind,
		Event: control.Event{Type: kind, Snapshot: state}}
}

func TestStreamCursorFencesBootRevisionAndEnvelope(t *testing.T) {
	boot := strings.Repeat("a", 32)
	base := watchEvent(boot, 7, "snapshot")
	cases := map[string]func(*StreamEvent){
		"id":           func(e *StreamEvent) { e.ID = boot + ":8" },
		"type":         func(e *StreamEvent) { e.Type = "command" },
		"api":          func(e *StreamEvent) { e.Event.Snapshot.APIVersion = 2 },
		"schema":       func(e *StreamEvent) { e.Event.Snapshot.SchemaVersion = "2.0" },
		"boot":         func(e *StreamEvent) { e.Event.Snapshot.BootID = "unknown" },
		"hardware":     func(e *StreamEvent) { e.Event.Snapshot.HardwareConnected = true },
		"backend":      func(e *StreamEvent) { e.Event.Snapshot.Backend = "physical" },
		"settings":     func(e *StreamEvent) { e.Event.Snapshot.Settings = nil },
		"not_snapshot": func(e *StreamEvent) { e.Type = "state"; e.Event.Type = "state" },
	}
	for name, edit := range cases {
		t.Run(name, func(t *testing.T) {
			e := base
			edit(&e)
			if err := (&streamCursor{}).accept(e); !errors.Is(err, ErrProtocol) {
				t.Fatalf("accepted invalid initial event: %v", err)
			}
		})
	}
	for _, next := range []StreamEvent{
		watchEvent(boot, 7, "state"), watchEvent(boot, 6, "state"),
		watchEvent(strings.Repeat("b", 32), 8, "state"), watchEvent(boot, 8, "snapshot"),
	} {
		cursor := streamCursor{}
		if err := cursor.accept(base); err != nil {
			t.Fatal(err)
		}
		if err := cursor.accept(next); !errors.Is(err, ErrProtocol) {
			t.Fatalf("accepted stale event: %v", err)
		}
	}
	cursor := streamCursor{}
	if err := cursor.accept(base); err != nil {
		t.Fatal(err)
	}
	// Full-state events can skip revisions and gain additive event types/schema.
	next := watchEvent(boot, 12, "future_state")
	next.Event.Snapshot.SchemaVersion = "1.4"
	if err := cursor.accept(next); err != nil {
		t.Fatal(err)
	}
	cursor.ready = false
	if err := cursor.accept(watchEvent(boot, 11, "snapshot")); !errors.Is(err, ErrProtocol) {
		t.Fatal("reconnect accepted older snapshot from the same boot")
	}
	if err := cursor.accept(watchEvent(boot, 12, "snapshot")); err != nil {
		t.Fatal(err)
	}
	cursor.ready = false
	if err := cursor.accept(watchEvent(strings.Repeat("b", 32), 0, "snapshot")); err != nil {
		t.Fatal(err)
	}
}

func TestProbePermitsAdditiveDescriptorMembers(t *testing.T) {
	var client *Client
	client = scriptedWatchClient(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/pairing" {
			w.WriteHeader(404)
			return
		}
		json.NewEncoder(w).Encode(map[string]any{"device": "watch-test", "fingerprint": client.Fingerprint(),
			"tls_minimum": "1.3", "proof_format": pairing.ProofFormat, "pin_set": true, "future": map[string]any{"x": 1}})
	}, time.Second)
	dial := client.streamHTTP.Transport.(*http.Transport).DialContext
	if _, err := ProbeDescriptor(context.Background(), client.baseURL, client.DeviceID(), WithProbeDialer(dial)); err != nil {
		t.Fatalf("additive descriptor rejected: %v", err)
	}
}

func TestResponseCompatibilityAndTruncatedSSE(t *testing.T) {
	var out struct {
		Known int `json:"known"`
	}
	if err := decodeResponseJSON(strings.NewReader(`{"known":1,"future":{"x":2}}`), &out); err != nil || out.Known != 1 {
		t.Fatalf("additive response rejected: %v", err)
	}
	if err := decodeStrictJSON(strings.NewReader(`{"known":1,"future":2}`), &out); !errors.Is(err, ErrProtocol) {
		t.Fatal("private format no longer strict")
	}
	for _, raw := range []string{`{} {}`, strings.Repeat(" ", maxResponse+1)} {
		if err := decodeResponseJSON(strings.NewReader(raw), &out); !errors.Is(err, ErrProtocol) {
			t.Fatalf("accepted unbounded/trailing response: %v", err)
		}
	}
	e := watchEvent(strings.Repeat("a", 32), 1, "snapshot")
	data, _ := json.Marshal(e.Event)
	data = append(data[:len(data)-1], []byte(`,"future":42}`)...)
	frame := fmt.Sprintf("id: %s\nevent: snapshot\ndata: %s\n", e.ID, data)
	output := make(chan StreamEvent, 1)
	if err := readSSEStream(context.Background(), strings.NewReader(frame), output); !errors.Is(err, ErrProtocol) || len(output) != 0 {
		t.Fatalf("partial EOF frame was delivered: %v", err)
	}
	if err := readSSEStream(context.Background(), strings.NewReader(frame+"\n"), output); err != nil || len(output) != 1 {
		t.Fatalf("complete additive frame rejected: %v", err)
	}
}

func scriptedWatchClient(t *testing.T, handler http.HandlerFunc, timeout time.Duration, wrongPin ...bool) *Client {
	t.Helper()
	identity, err := pairing.NewIdentity("watch-test", nil)
	if err != nil {
		t.Fatal(err)
	}
	listener := newPipeListener("127.0.0.1:49443")
	server := &http.Server{Handler: handler, TLSConfig: identity.ServerConfig(), ErrorLog: log.New(io.Discard, "", 0)}
	done := make(chan error, 1)
	go func() { done <- server.ServeTLS(listener, "", "") }()
	t.Cleanup(func() { server.Close(); <-done })
	fingerprint := identity.Fingerprint()
	if len(wrongPin) > 0 && wrongPin[0] {
		fingerprint = strings.Repeat("a", 64)
		if fingerprint == identity.Fingerprint() {
			fingerprint = strings.Repeat("b", 64)
		}
	}
	client, err := New(Config{BaseURL: "https://127.0.0.1:49443", DeviceID: "watch-test", Fingerprint: fingerprint,
		Token: strings.Repeat("a", 64), DialContext: listener.DialContext, Timeout: timeout})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(client.CloseIdleConnections)
	return client
}

func emitWatchEvent(w http.ResponseWriter, e StreamEvent) {
	data, _ := json.Marshal(e.Event)
	fmt.Fprintf(w, "id: %s\nevent: %s\ndata: %s\n\n", e.ID, e.Type, data)
	w.(http.Flusher).Flush()
}

func awaitWatch(t *testing.T, updates <-chan StateUpdate, match func(StateUpdate) bool) StateUpdate {
	t.Helper()
	timer := time.NewTimer(3 * time.Second)
	defer timer.Stop()
	for {
		select {
		case update, ok := <-updates:
			if !ok {
				t.Fatal("watch closed before expected update")
			}
			if match(update) {
				return update
			}
		case <-timer.C:
			t.Fatal("watch update timed out")
		}
	}
}

func TestWatchReconnectReplacesBootAndClearsStateWithoutPost(t *testing.T) {
	var gets, posts atomic.Int32
	disconnect := make(chan struct{})
	release := make(chan struct{})
	client := scriptedWatchClient(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Method != "GET" || r.URL.Path != "/v1/events" {
			posts.Add(1)
			w.WriteHeader(405)
			return
		}
		if r.Header.Get("Last-Event-ID") != "" {
			t.Error("reconnect requested replay")
		}
		n := gets.Add(1)
		w.Header().Set("Content-Type", "text/event-stream; charset=utf-8")
		if n == 1 {
			emitWatchEvent(w, watchEvent(strings.Repeat("a", 32), 99, "snapshot"))
			select {
			case <-disconnect:
			case <-r.Context().Done():
			}
			return
		}
		w.(http.Flusher).Flush()
		select {
		case <-release:
		case <-r.Context().Done():
			return
		}
		emitWatchEvent(w, watchEvent(strings.Repeat("b", 32), 0, "snapshot"))
		<-r.Context().Done()
	}, time.Second)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	updates, failures, err := client.WatchState(ctx, WatchOptions{RetryMin: 10 * time.Millisecond, RetryMax: 20 * time.Millisecond, IdleTimeout: time.Second})
	if err != nil {
		t.Fatal(err)
	}
	first := awaitWatch(t, updates, func(u StateUpdate) bool { return u.Available })
	close(disconnect)
	unavailable := awaitWatch(t, updates, func(u StateUpdate) bool { return !u.Available })
	if unavailable.State != nil {
		t.Fatal("stale state retained on disconnect")
	}
	close(release)
	next := awaitWatch(t, updates, func(u StateUpdate) bool { return u.Available })
	if first.State.BootID == next.State.BootID || next.Generation <= first.Generation || next.State.Revision != 0 {
		t.Fatal("restart was not fenced")
	}
	cancel()
	for range updates {
	}
	if err := <-failures; err != nil {
		t.Fatal(err)
	}
	if gets.Load() != 2 || posts.Load() != 0 {
		t.Fatalf("unexpected requests: gets=%d posts=%d", gets.Load(), posts.Load())
	}
}

func TestWatchUnauthorizedStopsAndDoesNotRetry(t *testing.T) {
	var calls atomic.Int32
	client := scriptedWatchClient(t, func(w http.ResponseWriter, r *http.Request) { calls.Add(1); http.Error(w, `{"error":"revoked"}`, 401) }, time.Second)
	updates, failures, err := client.WatchState(context.Background(), WatchOptions{})
	if err != nil {
		t.Fatal(err)
	}
	for u := range updates {
		if u.Available || u.State != nil {
			t.Fatal("unauthorized state published")
		}
	}
	if err := <-failures; !errors.Is(err, ErrUnauthorized) {
		t.Fatalf("wrong terminal failure: %v", err)
	}
	if calls.Load() != 1 {
		t.Fatal("retried unauthorized endpoint")
	}
}

func TestWatchPinMismatchStopsBeforeSendingBearer(t *testing.T) {
	var calls atomic.Int32
	client := scriptedWatchClient(t, func(w http.ResponseWriter, r *http.Request) { calls.Add(1) }, time.Second, true)
	updates, failures, err := client.WatchState(context.Background(), WatchOptions{})
	if err != nil {
		t.Fatal(err)
	}
	for u := range updates {
		if u.Available || u.State != nil {
			t.Fatal("identity mismatch published state")
		}
	}
	if err := <-failures; !errors.Is(err, ErrIdentityMismatch) {
		t.Fatalf("wrong terminal failure: %v", err)
	}
	if calls.Load() != 0 {
		t.Fatal("HTTP request/bearer reached wrong identity")
	}
}

func TestWatchSlowConsumerIsBoundedAndCancellationClosesReader(t *testing.T) {
	sent := make(chan struct{})
	closed := make(chan struct{})
	client := scriptedWatchClient(t, func(w http.ResponseWriter, r *http.Request) {
		defer close(closed)
		w.Header().Set("Content-Type", "text/event-stream")
		for revision := uint64(0); revision < 100; revision++ {
			kind := "state"
			if revision == 0 {
				kind = "snapshot"
			}
			emitWatchEvent(w, watchEvent(strings.Repeat("a", 32), revision, kind))
		}
		close(sent)
		<-r.Context().Done()
	}, time.Second)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	updates, failures, err := client.WatchState(ctx, WatchOptions{})
	if err != nil {
		t.Fatal(err)
	}
	select {
	case <-sent:
	case <-time.After(3 * time.Second):
		t.Fatal("slow consumer blocked stream")
	}
	last := awaitWatch(t, updates, func(u StateUpdate) bool { return u.Available && u.State.Revision == 99 })
	if last.Generation != 1 || cap(updates) != 1 {
		t.Fatal("unbounded output or unnecessary reconnect")
	}
	cancel()
	for range updates {
	}
	for err := range failures {
		t.Fatal(err)
	}
	select {
	case <-closed:
	case <-time.After(time.Second):
		t.Fatal("cancelled reader still connected")
	}
}

func TestWatchIdleAndHeartbeatWithoutBaselineAreBounded(t *testing.T) {
	for _, heartbeat := range []bool{false, true} {
		t.Run(fmt.Sprint(heartbeat), func(t *testing.T) {
			client := scriptedWatchClient(t, func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "text/event-stream")
				w.(http.Flusher).Flush()
				if !heartbeat {
					emitWatchEvent(w, watchEvent(strings.Repeat("a", 32), 1, "snapshot"))
				}
				ticker := time.NewTicker(15 * time.Millisecond)
				defer ticker.Stop()
				for {
					select {
					case <-r.Context().Done():
						return
					case <-ticker.C:
						if heartbeat {
							fmt.Fprint(w, ": alive\n\n")
							w.(http.Flusher).Flush()
						}
					}
				}
			}, time.Second)
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			updates, failures, err := client.WatchState(ctx, WatchOptions{IdleTimeout: 120 * time.Millisecond})
			if err != nil {
				t.Fatal(err)
			}
			reason := "idle_timeout"
			if heartbeat {
				reason = "snapshot_timeout"
			}
			u := awaitWatch(t, updates, func(u StateUpdate) bool { return u.Reason == reason })
			if u.Available || u.State != nil {
				t.Fatal("expired stream retained available state")
			}
			cancel()
			for range updates {
			}
			for err := range failures {
				t.Fatal(err)
			}
		})
	}
}

func TestSubscribeHeaderErrorBodyAndMIMEBounds(t *testing.T) {
	for _, mode := range []string{"headers", "error_body", "mime"} {
		t.Run(mode, func(t *testing.T) {
			client := scriptedWatchClient(t, func(w http.ResponseWriter, r *http.Request) {
				switch mode {
				case "headers":
					<-r.Context().Done()
				case "error_body":
					w.WriteHeader(401)
					w.(http.Flusher).Flush()
					<-r.Context().Done()
				case "mime":
					w.Header().Set("Content-Type", "text/event-stream-invalid")
					w.WriteHeader(200)
				}
			}, 100*time.Millisecond)
			ctx, cancel := context.WithTimeout(context.Background(), time.Second)
			defer cancel()
			start := time.Now()
			_, _, err := client.SubscribeEvents(ctx)
			if err == nil || time.Since(start) > 800*time.Millisecond {
				t.Fatalf("unbounded/accepted %s: %v", mode, err)
			}
		})
	}
}
