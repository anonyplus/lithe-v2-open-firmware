package webcontrol

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"speakerplatform/internal/control"
	"speakerplatform/internal/httpapi"
	"speakerplatform/internal/pairing"
	"speakerplatform/internal/pairingclient"
)

// Real pinned TLS over in-memory pipes; hooks fail selected HTTP stages without
// contacting speakers, opening LAN listeners or mocking the gateway's results.
func instrumentedRoom(t *testing.T, id string, wrap func(http.Handler) http.Handler) (RoomConfig, *control.Simulated) {
	t.Helper()
	backend := &control.Simulated{Delay: time.Millisecond}
	engine, err := control.NewWithOptions(backend, control.Options{QueueDepth: 8, SimulateSources: true})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(engine.Close)
	token := strings.Repeat("a", 64)
	handler, err := httpapi.Handler(engine, token)
	if err != nil {
		t.Fatal(err)
	}
	if wrap != nil {
		handler = wrap(handler)
	}
	identity, err := pairing.NewIdentity(id, nil)
	if err != nil {
		t.Fatal(err)
	}
	pl := newPipeListener()
	server := &http.Server{Handler: handler, TLSConfig: identity.ServerConfig()}
	go func() { _ = server.ServeTLS(pl, "", "") }()
	t.Cleanup(func() { _ = pl.Close(); _ = server.Close() })
	client, err := pairingclient.New(pairingclient.Config{
		BaseURL: "https://127.0.0.1:9443", DeviceID: id,
		Fingerprint: identity.Fingerprint(), Token: token, DialContext: pl.DialContext,
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(client.CloseIdleConnections)
	return RoomConfig{DeviceID: id, Name: id, Client: client}, backend
}

func gatewayRequest(t *testing.T, gw *Server, method, path, body string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(method, "http://127.0.0.1:8080"+path, strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-CSRF-Token", gw.CSRFToken())
	out := httptest.NewRecorder()
	gw.Handler().ServeHTTP(out, req)
	return out
}

func TestGatewayIsolatesUnreachableAndStalledRooms(t *testing.T) {
	healthy, backend := instrumentedRoom(t, "healthy-room", nil)
	broken := func(id string, stall bool) RoomConfig {
		client, err := pairingclient.New(pairingclient.Config{
			BaseURL: "https://127.0.0.1:9443", DeviceID: id,
			Fingerprint: strings.Repeat("b", 64), Token: strings.Repeat("a", 64),
			DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
				if stall {
					<-ctx.Done()
					return nil, ctx.Err()
				}
				return nil, errors.New("private-upstream-detail-must-not-leak")
			},
		})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(client.CloseIdleConnections)
		return RoomConfig{DeviceID: id, Name: id, Client: client}
	}
	gw, err := New(Config{Rooms: []RoomConfig{broken("offline-room", false), broken("stalled-room", true), healthy}})
	if err != nil {
		t.Fatal(err)
	}
	gw.requestTimeout = 300 * time.Millisecond
	start := time.Now()
	out := gatewayRequest(t, gw, "GET", "/api/rooms", "")
	var rooms RoomsResponse
	if err := json.Unmarshal(out.Body.Bytes(), &rooms); err != nil {
		t.Fatal(err)
	}
	if out.Code != 200 || !rooms.Partial || len(rooms.Rooms) != 3 || rooms.Rooms[2].Error != nil || rooms.Rooms[2].State.BootID == "" {
		t.Fatalf("healthy room lost behind failed rooms: %s", out.Body.String())
	}
	if time.Since(start) > 2*time.Second || rooms.Rooms[1].Error.Code != "deadline_exceeded" {
		t.Fatal("stalled room escaped the request deadline")
	}
	var raw struct {
		Rooms []map[string]json.RawMessage `json:"rooms"`
	}
	_ = json.Unmarshal(out.Body.Bytes(), &raw)
	if raw.Rooms[0]["state"] != nil || strings.Contains(out.Body.String(), "private-upstream-detail") {
		t.Fatal("unavailable room fabricated state or exposed upstream details")
	}
	out = gatewayRequest(t, gw, "POST", "/api/group/set", `{"id_prefix":"isolated","devices":["offline-room","stalled-room","healthy-room"],"field":"bass","value":2,"wait":true}`)
	var set GroupSetResponse
	_ = json.Unmarshal(out.Body.Bytes(), &set)
	if out.Code != 200 || !set.Partial || len(set.Results) != 3 || set.Results[2].Command.Status != "confirmed" || backend.CallCount() != 1 {
		t.Fatalf("group set blocked healthy room: %s", out.Body.String())
	}
	if set.Results[0].Error.Outcome != "not_submitted" || set.Results[0].RequestID != "isolated-offline-room" {
		t.Fatal("lost failed room's submission boundary or stable request ID")
	}
	out = gatewayRequest(t, gw, "POST", "/api/group/source", `{"id_prefix":"reconcile","devices":["offline-room","stalled-room","healthy-room"],"operation":"reconcile","wait":true}`)
	var sources GroupSourceResponse
	_ = json.Unmarshal(out.Body.Bytes(), &sources)
	if out.Code != 200 || !sources.Partial || len(sources.Results) != 3 || sources.Results[2].SourceCommand.Status != "confirmed" {
		t.Fatalf("group source blocked healthy room: %s", out.Body.String())
	}
}

func TestGatewayPreservesReceiptsWhenRefreshFails(t *testing.T) {
	var reads atomic.Int32
	room, backend := instrumentedRoom(t, "refresh-fault", func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/v1/state" && reads.Add(1) > 1 {
				http.Error(w, "private response detail", 503)
				return
			}
			next.ServeHTTP(w, r)
		})
	})
	gw, _ := New(Config{Rooms: []RoomConfig{room}})
	out := gatewayRequest(t, gw, "POST", "/api/group/set", `{"id_prefix":"known","devices":["refresh-fault"],"field":"bass","value":3,"wait":true}`)
	var set GroupSetResponse
	_ = json.Unmarshal(out.Body.Bytes(), &set)
	if !set.Partial || len(set.Results) != 1 || set.Results[0].Command.Status != "confirmed" || set.Results[0].Error.Stage != "after_submit" || set.Results[0].Error.Outcome != "command_known" || backend.CallCount() != 1 {
		t.Fatalf("confirmed receipt discarded: %s", out.Body.String())
	}
	out = gatewayRequest(t, gw, "POST", "/api/group/source", `{"id_prefix":"known-source","devices":["refresh-fault"],"operation":"reconcile","wait":true}`)
	var sources GroupSourceResponse
	_ = json.Unmarshal(out.Body.Bytes(), &sources)
	if !sources.Partial || len(sources.Results) != 1 || sources.Results[0].SourceCommand.Status != "confirmed" || sources.Results[0].Error.Outcome != "command_known" {
		t.Fatalf("source receipt discarded: %s", out.Body.String())
	}
}

func TestGatewayReportsLostSubmissionReplyWithoutRetry(t *testing.T) {
	var posts atomic.Int32
	room, backend := instrumentedRoom(t, "lost-reply", func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Method == "POST" && r.URL.Path == "/v1/commands" {
				posts.Add(1)
				next.ServeHTTP(httptest.NewRecorder(), r) // applied, but acknowledgement damaged
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(202)
				_, _ = io.WriteString(w, "{")
				return
			}
			next.ServeHTTP(w, r)
		})
	})
	healthy, _ := instrumentedRoom(t, "other-room", nil)
	gw, _ := New(Config{Rooms: []RoomConfig{room, healthy}})
	out := gatewayRequest(t, gw, "POST", "/api/group/set", `{"id_prefix":"lost","devices":["lost-reply","other-room"],"field":"bass","value":4,"wait":true}`)
	var result GroupSetResponse
	_ = json.Unmarshal(out.Body.Bytes(), &result)
	if len(result.Results) != 2 || result.Results[0].Error == nil || result.Results[0].Error.Outcome != "submission_unknown" || result.Results[0].Command.ID != "" || result.Results[1].Command.Status != "confirmed" {
		t.Fatalf("submission uncertainty lost: %s", out.Body.String())
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	cmd, err := room.Client.WaitCommand(ctx, "lost-lost-reply", time.Millisecond)
	if err != nil || cmd.Status != "confirmed" || posts.Load() != 1 || backend.CallCount() != 1 {
		t.Fatalf("ambiguous POST was retried or not recoverable by stable ID: %+v %v", cmd, err)
	}
}

func TestGatewayValidatesEveryGroupTargetBeforeDispatch(t *testing.T) {
	var posts atomic.Int32
	wrap := func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Method == "POST" {
				posts.Add(1)
			}
			next.ServeHTTP(w, r)
		})
	}
	short, _ := instrumentedRoom(t, "abc", wrap)
	long, _ := instrumentedRoom(t, strings.Repeat("r", 32), wrap)
	gw, _ := New(Config{Rooms: []RoomConfig{short, long}})
	for _, path := range []string{"/api/group/set", "/api/group/source"} {
		body := map[string]any{"id_prefix": strings.Repeat("p", 32), "devices": []string{short.DeviceID, long.DeviceID}}
		if strings.HasSuffix(path, "/set") {
			body["field"], body["value"] = "bass", 1
		} else {
			body["operation"] = "reconcile"
		}
		encoded, _ := json.Marshal(body)
		out := gatewayRequest(t, gw, "POST", path, string(encoded))
		if out.Code != 400 || posts.Load() != 0 {
			t.Fatalf("invalid later ID caused partial dispatch: %s", out.Body.String())
		}
	}
	for _, body := range []string{
		`{"id_prefix":"bad","devices":["abc"],"operation":"reconcile","source":"airplay"}`,
		`{"id_prefix":"bad","devices":["abc"],"operation":"select","source":"invalid","session_id":"abc"}`,
		`{"id_prefix":"bad","devices":["abc"],"operation":"release","takeover":false}`,
	} {
		out := gatewayRequest(t, gw, "POST", "/api/group/source", body)
		if out.Code != 400 || posts.Load() != 0 {
			t.Fatal("invalid source fields reached a room")
		}
	}
}
