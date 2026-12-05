package webcontrol

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"speakerplatform/internal/control"
	"speakerplatform/internal/pairing"
	"speakerplatform/internal/pairingapi"
	"speakerplatform/internal/pairingclient"
)

type pipeListener struct {
	ch     chan net.Conn
	closed chan struct{}
	once   sync.Once
}

func newPipeListener() *pipeListener {
	return &pipeListener{
		ch:     make(chan net.Conn, 16),
		closed: make(chan struct{}),
	}
}

func (l *pipeListener) Accept() (net.Conn, error) {
	select {
	case conn := <-l.ch:
		return conn, nil
	case <-l.closed:
		return nil, net.ErrClosed
	}
}

func (l *pipeListener) Close() error {
	l.once.Do(func() { close(l.closed) })
	return nil
}

func (l *pipeListener) Addr() net.Addr {
	return &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 9443}
}

func (l *pipeListener) DialContext(ctx context.Context, _, _ string) (net.Conn, error) {
	serverConn, clientConn := net.Pipe()
	select {
	case l.ch <- serverConn:
		return clientConn, nil
	case <-l.closed:
		_ = serverConn.Close()
		_ = clientConn.Close()
		return nil, net.ErrClosed
	case <-ctx.Done():
		_ = serverConn.Close()
		_ = clientConn.Close()
		return nil, ctx.Err()
	}
}

func startPairedRoomClient(t *testing.T, deviceID, name string, backend control.Backend) (RoomConfig, string) {
	t.Helper()
	engine, err := control.NewWithOptions(backend, control.Options{QueueDepth: 8, SimulateSources: true})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(engine.Close)

	identity, err := pairing.NewIdentity(deviceID, nil)
	if err != nil {
		t.Fatal(err)
	}
	manager, err := pairing.New(pairing.Config{DeviceID: deviceID})
	if err != nil {
		t.Fatal(err)
	}
	pin, err := manager.RotatePIN()
	if err != nil {
		t.Fatal(err)
	}
	apiSrv, err := pairingapi.New(engine, identity, manager)
	if err != nil {
		t.Fatal(err)
	}
	pl := newPipeListener()
	go func() { _ = apiSrv.Serve(pl) }()
	t.Cleanup(func() {
		_ = pl.Close()
		_ = apiSrv.Shutdown(context.Background())
	})

	client, err := pairingclient.New(pairingclient.Config{
		BaseURL:     "https://127.0.0.1:9443",
		DeviceID:    deviceID,
		Fingerprint: identity.Fingerprint(),
		DialContext: pl.DialContext,
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(client.CloseIdleConnections)

	cred, err := client.Pair(context.Background(), pin, "Web Gateway")
	if err != nil {
		t.Fatal(err)
	}
	return RoomConfig{
		DeviceID: deviceID,
		Name:     name,
		Client:   client,
	}, cred.Token
}

func TestTwoRoomWebControlGatewayCSRFOriginAndPresetLock(t *testing.T) {
	roomKitchen, tokenKitchen := startPairedRoomClient(
		t,
		"kitchen-a1",
		"Kitchen Speaker",
		&control.Simulated{Delay: 2 * time.Millisecond},
	)
	roomStudy, tokenStudy := startPairedRoomClient(
		t,
		"study-b2",
		"Study Speaker",
		&control.SimulatedBridge{Outer: true, Delay: 2 * time.Millisecond},
	)

	gw, err := New(Config{Rooms: []RoomConfig{roomKitchen, roomStudy}})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	ts := httptest.NewServer(gw.Handler())
	defer ts.Close()

	// 1. GET / serves HTML with CSP and CSRF token, and never leaks bearer tokens
	resp, err := http.Get(ts.URL + "/")
	if err != nil {
		t.Fatal(err)
	}
	htmlBytes, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	htmlStr := string(htmlBytes)
	if resp.StatusCode != http.StatusOK || !strings.Contains(htmlStr, gw.CSRFToken()) {
		t.Fatalf("unexpected index response: status=%d", resp.StatusCode)
	}
	if strings.Contains(htmlStr, tokenKitchen) || strings.Contains(htmlStr, tokenStudy) {
		t.Fatal("HTML leaked speaker bearer token")
	}
	if resp.Header.Get("X-Frame-Options") != "DENY" || !strings.Contains(resp.Header.Get("Content-Security-Policy"), "default-src 'self'") {
		t.Fatalf("missing security headers: %+v", resp.Header)
	}

	// 2. GET /api/rooms returns both rooms without bearer tokens
	resp, err = http.Get(ts.URL + "/api/rooms")
	if err != nil {
		t.Fatal(err)
	}
	roomsRaw, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if strings.Contains(string(roomsRaw), tokenKitchen) || strings.Contains(string(roomsRaw), tokenStudy) {
		t.Fatal("/api/rooms leaked speaker bearer token")
	}
	var roomsOut RoomsResponse
	if err := json.Unmarshal(roomsRaw, &roomsOut); err != nil {
		t.Fatal(err)
	}
	if len(roomsOut.Rooms) != 2 || roomsOut.Backend != "simulated" || roomsOut.HardwareConnected {
		t.Fatalf("unexpected /api/rooms payload: %+v", roomsOut)
	}

	// 3. Refuse POST without CSRF token, with wrong Origin, or with Sec-Fetch-Site: cross-site
	for _, bad := range []struct {
		name    string
		headers map[string]string
	}{
		{
			name:    "missing_csrf",
			headers: map[string]string{"Content-Type": "application/json"},
		},
		{
			name: "wrong_csrf",
			headers: map[string]string{
				"Content-Type": "application/json",
				"X-CSRF-Token": strings.Repeat("0", 64),
			},
		},
		{
			name: "cross_origin_header",
			headers: map[string]string{
				"Content-Type": "application/json",
				"X-CSRF-Token": gw.CSRFToken(),
				"Origin":       "https://evil.example",
			},
		},
		{
			name: "cross_site_fetch_metadata",
			headers: map[string]string{
				"Content-Type":   "application/json",
				"X-CSRF-Token":   gw.CSRFToken(),
				"Sec-Fetch-Site": "cross-site",
			},
		},
	} {
		t.Run(bad.name, func(t *testing.T) {
			req, _ := http.NewRequest(
				http.MethodPost,
				ts.URL+"/api/rooms/kitchen-a1/set",
				strings.NewReader(`{"id":"bad-1","field":"bass","value":2}`),
			)
			for k, v := range bad.headers {
				req.Header.Set(k, v)
			}
			r, err := http.DefaultClient.Do(req)
			if err != nil {
				t.Fatal(err)
			}
			_ = r.Body.Close()
			if r.StatusCode != http.StatusForbidden {
				t.Fatalf("expected 403 Forbidden for %s, got %d", bad.name, r.StatusCode)
			}
		})
	}

	postJSON := func(path string, payload string, wantStatus int, out any) {
		t.Helper()
		req, err := http.NewRequest(http.MethodPost, ts.URL+path, bytes.NewBufferString(payload))
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("X-CSRF-Token", gw.CSRFToken())
		req.Header.Set("Origin", ts.URL)
		req.Header.Set("Sec-Fetch-Site", "same-origin")
		r, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer r.Body.Close()
		body, _ := io.ReadAll(r.Body)
		if r.StatusCode != wantStatus {
			t.Fatalf("POST %s status=%d want=%d body=%s", path, r.StatusCode, wantStatus, string(body))
		}
		if out != nil {
			if err := json.Unmarshal(body, out); err != nil {
				t.Fatalf("unmarshal %s: %v", path, err)
			}
		}
	}

	// 4. Synchronized two-room group set (POST /api/group/set) across logical and outer-bridge rooms
	var groupOut GroupSetResponse
	postJSON(
		"/api/group/set",
		`{"id_prefix":"grp-bass-1","devices":["kitchen-a1","study-b2"],"field":"bass","value":-4,"wait":true}`,
		http.StatusOK,
		&groupOut,
	)
	if len(groupOut.Results) != 2 {
		t.Fatalf("expected 2 room results, got %+v", groupOut)
	}
	resKitchen := groupOut.Results[0]
	resStudy := groupOut.Results[1]
	if resKitchen.Command.Status != "confirmed" || !resKitchen.State.Settings["bass"].Fresh || resKitchen.State.Settings["bass"].Reported != float64(-4) {
		t.Fatalf("unexpected kitchen result: %+v", resKitchen)
	}
	if resStudy.Command.Status != "outcome_unknown" || resStudy.State.Settings["bass"].Fresh ||
		resStudy.State.Settings["bass"].Reported != float64(-4) ||
		resStudy.State.Settings["bass"].Provenance != "simulated_legacy_field_observation" {
		t.Fatalf("unexpected study outer-bridge result: %+v", resStudy)
	}

	// 5. Select non-Normal preset on kitchen-a1 and verify EQ band lock
	var presetOut SetResponse
	postJSON(
		"/api/rooms/kitchen-a1/set",
		`{"id":"k-preset-jazz","field":"preset_index","value":2,"wait":true}`,
		http.StatusOK,
		&presetOut,
	)
	postJSON(
		"/api/rooms/kitchen-a1/set",
		`{"id":"k-treble-locked","field":"treble","value":3,"wait":true}`,
		http.StatusBadRequest,
		nil,
	)
	// Balance remains adjustable even when preset_index != 0
	var balOut SetResponse
	postJSON(
		"/api/rooms/kitchen-a1/set",
		`{"id":"k-bal-ok","field":"balance","value":2,"wait":true}`,
		http.StatusOK,
		&balOut,
	)

	// 6. Per-room source reconcile and select
	var srcRec SourceResponse
	postJSON(
		"/api/rooms/study-b2/source",
		`{"id":"study-rec-1","operation":"reconcile","wait":true}`,
		http.StatusOK,
		&srcRec,
	)
	if srcRec.SourceCommand.Status != "confirmed" {
		t.Fatalf("expected confirmed reconcile on study-b2, got %+v", srcRec)
	}
	var srcSel SourceResponse
	postJSON(
		"/api/rooms/study-b2/source",
		`{"id":"study-ap-1","operation":"select","source":"airplay","session_id":"web-ap2-1","wait":true}`,
		http.StatusOK,
		&srcSel,
	)
	if srcSel.SourceCommand.Status != "confirmed" || srcSel.State.Source.Reported != "airplay" {
		t.Fatalf("expected airplay active on study-b2, got %+v", srcSel)
	}

	// 7. Test sound listing, upload, and notification dispatch
	resp, err = ts.Client().Get(ts.URL + "/api/sounds")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var soundList struct {
		Sounds []SoundAsset `json:"sounds"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&soundList); err != nil {
		t.Fatal(err)
	}
	if len(soundList.Sounds) < 3 {
		t.Fatalf("expected at least 3 default sounds, got %d", len(soundList.Sounds))
	}

	// Test notify doorbell chime dispatch across both rooms
	var notOut NotifyResponse
	postJSON(
		"/api/notify",
		`{"sound":"doorbell-dingdong.wav","priority":3,"devices":["kitchen-a1","study-b2"]}`,
		http.StatusOK,
		&notOut,
	)
	if len(notOut.Results) != 2 || notOut.Sound != "doorbell-dingdong.wav" {
		t.Fatalf("unexpected notify response: %+v", notOut)
	}
	if notOut.Results[0].Error != nil {
		t.Fatalf("unexpected notify error: %+v", notOut.Results[0].Error)
	}

	// 8. Test notify priority 1 emergency siren (defaults to emergency-siren.wav)
	var sirenOut NotifyResponse
	postJSON(
		"/api/notify",
		`{"event":"siren","priority":1,"devices":["kitchen-a1"]}`,
		http.StatusOK,
		&sirenOut,
	)
	if sirenOut.Sound != "emergency-siren.wav" || sirenOut.Priority != 1 || sirenOut.ResolvedAudio != "stored_asset:emergency-siren.wav" {
		t.Fatalf("unexpected siren response: %+v", sirenOut)
	}
	if sirenOut.Results[0].Error != nil {
		t.Fatalf("unexpected siren error: %+v", sirenOut.Results[0].Error)
	}

	// 9. Test dynamic pushed audio payload (base64) overriding stored sound.
	// The payload is a real 44.1 kHz 16-bit PCM WAV: the gateway validates what
	// it forwards, so a fake RIFF header is no longer accepted.
	pushedWav := generateToneWAV(44100, []toneSegment{
		{freqStart: 880, durationSec: 0.10, amplitude: 12000, decay: 3.0},
	})
	pushedWavBase64 := base64.StdEncoding.EncodeToString(pushedWav)
	var dynamicOut NotifyResponse
	postJSON(
		"/api/notify",
		`{"sound":"doorbell-dingdong.wav","priority":2,"audio_data":"`+pushedWavBase64+`","devices":["kitchen-a1"]}`,
		http.StatusOK,
		&dynamicOut,
	)
	if dynamicOut.ResolvedAudio != "pushed_data" || !strings.HasPrefix(dynamicOut.Sound, "pushed-") {
		t.Fatalf("expected dynamic audio to override stored sound, got %+v", dynamicOut)
	}
	if len(dynamicOut.Results) > 0 && dynamicOut.Results[0].Error != nil {
		t.Fatalf("dynamicOut had error: %+v", dynamicOut.Results[0].Error)
	}

	// 9b. A non-WAV payload is rejected instead of being queued as unplayable
	// audio, and an unknown stored sound never falls back to the doorbell.
	postJSON(
		"/api/notify",
		`{"priority":2,"audio_data":"`+base64.StdEncoding.EncodeToString([]byte("RIFF1234WAVEfmt test audio data"))+`","devices":["kitchen-a1"]}`,
		http.StatusBadRequest,
		nil,
	)
	postJSON(
		"/api/notify",
		`{"sound":"no-such-chime.wav","priority":2,"devices":["kitchen-a1"]}`,
		http.StatusBadRequest,
		nil,
	)

	// 9c. Remote audio_url is fetched by the gateway (never by the speaker) and
	// delivered as the bytes that were actually fetched. By default, loopback and
	// link-local/metadata IPs (127.0.0.1, ::1, 169.254.169.254) are blocked at dial time.
	remote := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "audio/wav")
		_, _ = w.Write(generateToneWAV(44100, []toneSegment{
			{freqStart: 660, durationSec: 0.08, amplitude: 12000, decay: 3.0},
		}))
	}))
	defer remote.Close()
	postJSON(
		"/api/notify",
		`{"priority":2,"audio_url":"`+remote.URL+`/chime.wav","devices":["kitchen-a1"]}`,
		http.StatusBadRequest,
		nil,
	)
	postJSON(
		"/api/notify",
		`{"priority":2,"audio_url":"http://169.254.169.254/latest/meta-data/","devices":["kitchen-a1"]}`,
		http.StatusBadRequest,
		nil,
	)
	allowLoopbackAudioFetch.Store(true)
	defer allowLoopbackAudioFetch.Store(false)
	var urlOut NotifyResponse
	postJSON(
		"/api/notify",
		`{"priority":2,"audio_url":"`+remote.URL+`/chime.wav","devices":["kitchen-a1"]}`,
		http.StatusOK,
		&urlOut,
	)
	if !strings.HasPrefix(urlOut.ResolvedAudio, "pushed_url:"+remote.URL) || !strings.HasPrefix(urlOut.Sound, "url-") {
		t.Fatalf("expected audio_url to be fetched and registered, got %+v", urlOut)
	}
	if len(urlOut.Results) > 0 && urlOut.Results[0].Error != nil {
		t.Fatalf("audio_url dispatch had error: %+v", urlOut.Results[0].Error)
	}
	// A non-HTTP scheme is refused before any request is made.
	postJSON(
		"/api/notify",
		`{"priority":2,"audio_url":"file:///etc/passwd","devices":["kitchen-a1"]}`,
		http.StatusBadRequest,
		nil,
	)

	// 10. Test interrupt active chime/siren
	var intOut map[string]any
	postJSON(
		"/api/notify/interrupt",
		`{"devices":["kitchen-a1"]}`,
		http.StatusOK,
		&intOut,
	)
	if intOut["interrupted"] != true {
		t.Fatalf("expected interrupted: true, got %+v", intOut)
	}

	// 11. Test AUX Exclusive "Dumb Speaker" mode
	// Reconcile kitchen-a1 before testing AUX
	var recKitchen SourceResponse
	postJSON(
		"/api/rooms/kitchen-a1/source",
		`{"id":"k-rec-1","operation":"reconcile","wait":true}`,
		http.StatusOK,
		&recKitchen,
	)

	var auxSet SetResponse
	postJSON(
		"/api/rooms/kitchen-a1/set",
		`{"id":"k-aux-on","field":"aux_available","value":true,"wait":true}`,
		http.StatusOK,
		&auxSet,
	)
	if auxSet.State.Source.Reported != "aux" {
		t.Fatalf("expected AUX source active after aux_available=true, got %s", auxSet.State.Source.Reported)
	}

	// Toggle AUX off restores wireless standby
	postJSON(
		"/api/rooms/kitchen-a1/set",
		`{"id":"k-aux-off","field":"aux_available","value":false,"wait":true}`,
		http.StatusOK,
		&auxSet,
	)
}
