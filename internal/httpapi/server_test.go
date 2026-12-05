package httpapi

import (
	"bufio"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"speakerplatform/internal/control"
)

func TestEstablishedStreamStopsAfterAuthenticationRevoked(t *testing.T) {
	engine, err := control.New(&control.Simulated{Delay: time.Millisecond}, 2)
	if err != nil {
		t.Fatal(err)
	}
	defer engine.Close()
	var allowed atomic.Bool
	allowed.Store(true)
	handler, err := HandlerWithAuthenticator(engine, func(r *http.Request) (string, bool) { return "test", allowed.Load() })
	if err != nil {
		t.Fatal(err)
	}
	server := httptest.NewServer(handler)
	defer server.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	req, _ := http.NewRequestWithContext(ctx, "GET", server.URL+"/v1/events", nil)
	resp, err := server.Client().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	reader := bufio.NewReader(resp.Body)
	for {
		line, err := reader.ReadString('\n')
		if err != nil {
			t.Fatal(err)
		}
		if line == "\n" {
			break
		}
	}
	allowed.Store(false)
	// A subsequent state event must close the stream before publishing data.
	if _, _, err := engine.Submit("post-revoke", "bass", 1, time.Second); err != nil {
		t.Fatal(err)
	}
	rest, err := io.ReadAll(reader)
	if err != nil || len(rest) != 0 {
		t.Fatalf("revoked stream delivered more data or stalled: bytes=%d error=%v", len(rest), err)
	}
}

const testToken = "local-test-token-with-at-least-32-characters"

func setup(t *testing.T) (*control.Engine, *httptest.Server) {
	t.Helper()
	e, err := control.New(&control.Simulated{Delay: time.Millisecond}, 2)
	if err != nil {
		t.Fatal(err)
	}
	h, err := Handler(e, testToken)
	if err != nil {
		t.Fatal(err)
	}
	s := httptest.NewServer(h)
	t.Cleanup(func() { e.Close(); s.Close() })
	return e, s
}
func request(t *testing.T, s *httptest.Server, method, path, body string, auth bool) *http.Response {
	t.Helper()
	r, err := http.NewRequest(method, s.URL+path, strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	if auth {
		r.Header.Set("Authorization", "Bearer "+testToken)
	}
	if body != "" {
		r.Header.Set("Content-Type", "application/json")
	}
	resp, err := s.Client().Do(r)
	if err != nil {
		t.Fatal(err)
	}
	return resp
}
func status(t *testing.T, r *http.Response, want int) {
	t.Helper()
	defer r.Body.Close()
	if r.StatusCode != want {
		b, _ := io.ReadAll(r.Body)
		t.Fatalf("status %d wanted %d: %s", r.StatusCode, want, b)
	}
}

func TestAuthenticationValidationAndIdempotency(t *testing.T) {
	_, s := setup(t)
	status(t, request(t, s, "GET", "/v1/state", "", false), 401)
	status(t, request(t, s, "GET", "/healthz", "", false), 200)
	status(t, request(t, s, "POST", "/v1/commands", `{"id":"a","field":"loudness","value":true}`, true), 202)
	status(t, request(t, s, "POST", "/v1/commands", `{"id":"a","field":"loudness","value":true}`, true), 200)
	status(t, request(t, s, "POST", "/v1/commands", `{"id":"a","field":"loudness","value":false}`, true), 409)
	status(t, request(t, s, "GET", "/v1/commands/missing", "", true), 404)
	for _, body := range []string{
		`{"id":"b","field":"loudness","value":1}`,
		`{"id":"b","field":"bass","value":true}`,
		`{"id":"b","field":"bass","value":null}`,
		`{"id":"b","field":"bass","value":7}`,
		`{"id":"b","field":"bass","value":1,"timeout_ms":9223372036854775807}`,
		`{"id":"b","field":"bass","value":1,"timeout_ms":0}`,
		`{"id":"b","field":"bass","value":1,"timeout_ms":null}`,
		`{"id":"b","field":"reset","value":0}`,
		`{"id":"b","field":"bass","value":1,"shell":"bad"}`,
		`{"id":"b","field":"bass","value":1} {}`,
	} {
		status(t, request(t, s, "POST", "/v1/commands", body, true), 400)
	}
	status(t, request(t, s, "POST", "/v1/commands", strings.Repeat("x", 4097), true), 400)
}

func TestStreamStartsWithCurrentSnapshotAndPublishesReadback(t *testing.T) {
	e, s := setup(t)
	response := request(t, s, "GET", "/v1/events", "", true)
	defer response.Body.Close()
	if response.StatusCode != 200 || response.Header.Get("Content-Type") != "text/event-stream" {
		t.Fatal("missing event stream")
	}
	reader := bufio.NewReader(response.Body)
	next := func() control.Event {
		t.Helper()
		for {
			line, err := reader.ReadString('\n')
			if err != nil {
				t.Fatal(err)
			}
			if strings.HasPrefix(line, "data: ") {
				var ev control.Event
				if err = json.Unmarshal([]byte(strings.TrimPrefix(line, "data: ")), &ev); err != nil {
					t.Fatal(err)
				}
				return ev
			}
		}
	}
	initial := next()
	if initial.Type != "snapshot" || initial.Snapshot.HardwareConnected {
		t.Fatal("bad snapshot")
	}
	_, _, err := e.Submit("events", "bluetooth_available", 1, time.Second)
	if err != nil {
		t.Fatal(err)
	}
	last := initial.Snapshot.Revision
	for i := 0; i < 3; i++ {
		ev := next()
		if ev.Snapshot.Revision <= last {
			t.Fatal("non-monotonic revision")
		}
		last = ev.Snapshot.Revision
		if ev.Command != nil && ev.Command.Status == "confirmed" {
			if ev.Snapshot.Settings["bluetooth_available"].Reported != true {
				t.Fatal("no readback in event")
			}
			return
		}
	}
	t.Fatal("no confirmed event")
}
func TestLANPairingRejectsWildcardAndPublicBind(t *testing.T) {
	for _, address := range []string{"0.0.0.0:8443", "[::]:8443", ":8443", "8.8.8.8:8443", "localhost:8443", "192.168.50.55:", "192.168.50.55:65536", "192.168.50.55:https"} {
		if err := ValidateLANListen(address); err == nil {
			t.Errorf("accepted unsafe or invalid address %q", address)
		}
	}
	for _, address := range []string{"192.168.50.55:8443", "[fd00::1]:8443", "127.0.0.1:0"} {
		if err := ValidateLANListen(address); err != nil {
			t.Errorf("rejected %q: %v", address, err)
		}
	}
}

func TestLoopbackAndOriginBoundaries(t *testing.T) {
	for _, address := range []string{"0.0.0.0:9000", ":9000", "localhost:9000", "192.168.50.1:9000"} {
		if ValidateListen(address) == nil {
			t.Fatal("non-explicit loopback accepted", address)
		}
	}
	for _, address := range []string{"127.0.0.1:0", "[::1]:0"} {
		if err := ValidateListen(address); err != nil {
			t.Fatal(err)
		}
	}
	_, s := setup(t)
	r, _ := http.NewRequest("GET", s.URL+"/v1/state", nil)
	r.Header.Set("Authorization", "Bearer "+testToken)
	r.Header.Set("Origin", "https://unrelated.example")
	resp, err := s.Client().Do(r)
	if err != nil {
		t.Fatal(err)
	}
	status(t, resp, 403)
	e, err := control.New(&control.Simulated{}, 1)
	if err != nil {
		t.Fatal(err)
	}
	defer e.Close()
	if _, err = Handler(e, "short"); err == nil {
		t.Fatal("weak token accepted")
	}
}

func TestSourcePolicyCapabilityAndUnsupportedRequests(t *testing.T) {
	_, s := setup(t)
	r := request(t, s, "GET", "/v1/capabilities", "", true)
	var capabilities struct {
		SchemaVersion string `json:"schema_version"`
		SourceControl struct {
			Available bool   `json:"available"`
			Reason    string `json:"reason"`
		} `json:"source_control"`
	}
	if err := json.NewDecoder(r.Body).Decode(&capabilities); err != nil {
		t.Fatal(err)
	}
	r.Body.Close()
	if capabilities.SchemaVersion != control.SchemaVersion || capabilities.SourceControl.Available || capabilities.SourceControl.Reason != "no_receiver_adapter" {
		t.Fatalf("%+v", capabilities)
	}
	status(t, request(t, s, "POST", "/v1/source-commands", `{"source":"cast"}`, true), 400)
	status(t, request(t, s, "POST", "/v1/source-commands", `{"id":"disabled","operation":"reconcile"}`, true), 503)
	status(t, request(t, s, "POST", "/v1/state", `{"source":"cast"}`, true), 405)
	status(t, request(t, s, "POST", "/v1/unknown-source-route", strings.Repeat("x", 4097), true), 413)
	r = request(t, s, "GET", "/v1/state", "", true)
	var state control.Snapshot
	if err := json.NewDecoder(r.Body).Decode(&state); err != nil {
		t.Fatal(err)
	}
	r.Body.Close()
	if state.Source.Policy == nil || state.Source.Policy.Phase != "unknown" || state.Source.Policy.OutputKnown || state.HardwareConnected {
		t.Fatal("unsupported source request changed ownership")
	}
}

func TestSourceHTTPAdmissionCannotClaimIdentityOrPriority(t *testing.T) {
	e, err := control.NewWithOptions(&control.Simulated{}, control.Options{QueueDepth: 8, SimulateSources: true, SourceSimulationDelay: time.Millisecond})
	if err != nil {
		t.Fatal(err)
	}
	h, err := Handler(e, testToken)
	if err != nil {
		t.Fatal(err)
	}
	s := httptest.NewServer(h)
	defer s.Close()
	defer e.Close()
	for _, body := range []string{
		`{"id":"bad","operation":"select","source":"cast","session_id":"tv","owner":"admin"}`,
		`{"id":"bad","operation":"select","source":"cast","session_id":"tv","priority":3}`,
		`{"id":"bad","operation":"select","source":"cast","session_id":"tv","trusted":true}`,
		`{"id":"bad","operation":"select","source":"cast","session_id":"tv","takeover":null}`,
		`{"id":"bad","operation":"select","source":null,"session_id":"tv"}`,
		`{"id":"bad","operation":"reconcile","source":null}`,
		`{"id":"bad","operation":"release","lease":{"boot_id":"boot","sequence":1,"trusted":true}}`,
		`{"id":"bad","operation":"release","lease":null}`,
		`{"id":"bad","operation":"reconcile","timeout_ms":null}`,
		`{"id":"bad","operation":"reconcile","timeout_ms":15001}`,
	} {
		status(t, request(t, s, "POST", "/v1/source-commands", body, true), 400)
	}
	status(t, request(t, s, "POST", "/v1/source-commands", `{"id":"ready","operation":"reconcile"}`, false), 401)
	status(t, request(t, s, "POST", "/v1/source-commands", `{"id":"ready","operation":"reconcile"}`, true), 202)
	limit := time.Now().Add(time.Second)
	for {
		c, _ := e.SourceCommand("ready")
		if c.Status == "confirmed" {
			break
		}
		if time.Now().After(limit) {
			t.Fatalf("%+v", c)
		}
		time.Sleep(time.Millisecond)
	}
	status(t, request(t, s, "POST", "/v1/source-commands", `{"id":"phone","operation":"select","source":"airplay","session_id":"phone"}`, true), 202)
	limit = time.Now().Add(time.Second)
	for {
		c, _ := e.SourceCommand("phone")
		if c.Status == "confirmed" {
			break
		}
		if time.Now().After(limit) {
			t.Fatalf("%+v", c)
		}
		time.Sleep(time.Millisecond)
	}
	response := request(t, s, "GET", "/v1/source-commands/phone", "", true)
	data, err := io.ReadAll(response.Body)
	response.Body.Close()
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(data), `"trusted"`) || !strings.Contains(string(data), `"owner":"development-client"`) || !strings.Contains(string(data), `"priority":1`) {
		t.Fatalf("admission identity incorrect: %s", data)
	}
}

func TestBluetoothPINAndHardwareAudioChannelsHTTP(t *testing.T) {
	_, s := setup(t)
	status(t, request(t, s, "POST", "/v1/bluetooth/pin", `{"pin":"12"}`, true), 400)
	status(t, request(t, s, "POST", "/v1/bluetooth/pin", `{"pin":"4829"}`, true), 200)
	status(t, request(t, s, "POST", "/v1/commands", `{"id":"pin_on","field":"bluetooth_pin_enabled","value":true}`, true), 202)
	status(t, request(t, s, "POST", "/v1/hardware/audio", `{"volume":70,"left_volume":50,"right_volume":95}`, true), 200)

	r := request(t, s, "GET", "/v1/hardware/audio", "", true)
	defer r.Body.Close()
	var hw control.HardwareAudioState
	if err := json.NewDecoder(r.Body).Decode(&hw); err != nil {
		t.Fatal(err)
	}
	if hw.Volume != 70 || hw.LeftVolume != 50 || hw.RightVolume != 95 {
		t.Fatalf("unexpected GET /v1/hardware/audio response: %+v", hw)
	}
	stResp := request(t, s, "GET", "/v1/state", "", true)
	defer stResp.Body.Close()
	raw, _ := io.ReadAll(stResp.Body)
	if strings.Contains(string(raw), "4829") {
		t.Fatalf("BT PIN leaked in /v1/state: %s", raw)
	}
	if !strings.Contains(string(raw), `"bluetooth_pin_set"`) {
		t.Fatalf("missing bluetooth_pin_set in /v1/state")
	}
}

type fakeSystemActionHook struct {
	softwareResets atomic.Int32
	reboots        atomic.Int32
	factoryResets  atomic.Int32
	busy           atomic.Bool
}

func (f *fakeSystemActionHook) OnSoftwareReset() error {
	if !f.busy.CompareAndSwap(false, true) {
		return control.ErrSystemActionInProgress
	}
	f.softwareResets.Add(1)
	return nil
}

func (f *fakeSystemActionHook) OnReboot() error {
	if !f.busy.CompareAndSwap(false, true) {
		return control.ErrSystemActionInProgress
	}
	f.reboots.Add(1)
	return nil
}

func (f *fakeSystemActionHook) OnFactoryReset() error {
	if !f.busy.CompareAndSwap(false, true) {
		return control.ErrSystemActionInProgress
	}
	f.factoryResets.Add(1)
	return nil
}

func TestSystemSoftwareResetAndRebootHTTP(t *testing.T) {
	e, s := setup(t)
	hook := &fakeSystemActionHook{}
	e.SetSystemActionHook(hook)

	for _, path := range []string{"/v1/system/software-reset", "/v1/system/reboot", "/v1/system/factory-reset"} {
		status(t, request(t, s, "POST", path, `{"confirm":true}`, false), 401)
		status(t, request(t, s, "POST", path, `{"confirm":false}`, true), 400)
		status(t, request(t, s, "POST", path, `{}`, true), 400)
		status(t, request(t, s, "POST", path, `{"confirm":true,"extra":1}`, true), 400)
	}

	r := request(t, s, "POST", "/v1/system/software-reset", `{"confirm":true}`, true)
	status(t, r, 202)
	if hook.softwareResets.Load() != 1 {
		t.Fatalf("expected OnSoftwareReset once, got %d", hook.softwareResets.Load())
	}

	// Second concurrent system action while busy must return 409 Conflict.
	status(t, request(t, s, "POST", "/v1/system/reboot", `{"confirm":true}`, true), 409)

	hook.busy.Store(false)
	r2 := request(t, s, "POST", "/v1/system/reboot", `{"confirm":true}`, true)
	status(t, r2, 202)
	if hook.reboots.Load() != 1 {
		t.Fatalf("expected OnReboot once, got %d", hook.reboots.Load())
	}

	hook.busy.Store(false)
	r3 := request(t, s, "POST", "/v1/system/factory-reset", `{"confirm":true}`, true)
	status(t, r3, 202)
	if hook.factoryResets.Load() != 1 {
		t.Fatalf("expected OnFactoryReset once, got %d", hook.factoryResets.Load())
	}
}

type fakeSSHHook struct {
	running atomic.Bool
}

func (f *fakeSSHHook) IsSSHRunning() bool { return f.running.Load() }
func (f *fakeSSHHook) SetSSHEnabled(enabled bool) error {
	f.running.Store(enabled)
	return nil
}

func requestWithHeaders(t *testing.T, s *httptest.Server, method, path, body string, headers map[string]string) *http.Response {
	t.Helper()
	r, err := http.NewRequest(method, s.URL+path, strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	r.Header.Set("Authorization", "Bearer "+testToken)
	if body != "" {
		r.Header.Set("Content-Type", "application/json")
	}
	for k, v := range headers {
		r.Header.Set(k, v)
	}
	resp, err := s.Client().Do(r)
	if err != nil {
		t.Fatal(err)
	}
	return resp
}

func TestAdminModeHTTPGatingSSHToggleAndCooldown(t *testing.T) {
	e, s := setup(t)
	sshHook := &fakeSSHHook{}
	sshHook.running.Store(true)
	if err := e.SetAdminPersistence("", sshHook); err != nil {
		t.Fatal(err)
	}
	sysHook := &fakeSystemActionHook{}
	e.SetSystemActionHook(sysHook)

	status(t, request(t, s, "GET", "/v1/admin/status", "", false), 401)
	status(t, request(t, s, "POST", "/v1/admin/password", `{"new_password":"123"}`, true), 400)

	resp := request(t, s, "POST", "/v1/admin/password", `{"new_password":"HouseholdPass9","disable_ssh":true}`, true)
	if resp.StatusCode != 200 {
		t.Fatalf("expected 200 setting admin password, got %d", resp.StatusCode)
	}
	var setOut struct {
		PasswordSet bool   `json:"password_set"`
		AdminToken  string `json:"admin_token"`
		SSHEnabled  bool   `json:"ssh_enabled"`
		SSHRunning  bool   `json:"ssh_running"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&setOut); err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if !setOut.PasswordSet || setOut.AdminToken == "" || setOut.SSHEnabled || setOut.SSHRunning {
		t.Fatalf("unexpected admin password setup output: %+v", setOut)
	}

	// Protected routes refuse requests missing X-Admin-Token once Admin Password is set.
	for _, tc := range []struct {
		path string
		body string
	}{
		{"/v1/system/software-reset", `{"confirm":true}`},
		{"/v1/system/reboot", `{"confirm":true}`},
		{"/v1/system/factory-reset", `{"confirm":true}`},
		{"/v1/network/wifi", `{"ssid":"Home","psk":"password123"}`},
		{"/v1/network/reset", `{"confirm":true}`},
		{"/v1/airplay/password", `{"password":"airplay9"}`},
		{"/v1/bluetooth/pin", `{"pin":"4829"}`},
		{"/v1/admin/ssh", `{"enabled":true}`},
		{"/v1/admin/lock", `{}`},
		{"/v1/commands", `{"id":"airplay-auth","field":"airplay_auth_enabled","value":false,"timeout_ms":500}`},
		{"/v1/commands", `{"id":"bluetooth-pin","field":"bluetooth_pin_enabled","value":false,"timeout_ms":500}`},
	} {
		status(t, request(t, s, "POST", tc.path, tc.body, true), 403)
	}

	// Authorized request with X-Admin-Token succeeds.
	hdr := map[string]string{"X-Admin-Token": setOut.AdminToken}
	status(t, requestWithHeaders(t, s, "POST", "/v1/admin/ssh", `{"enabled":true}`, hdr), 200)
	if !sshHook.running.Load() {
		t.Fatal("expected SSH hook enabled after POST /v1/admin/ssh")
	}

	// Lock token, then verify it is refused.
	status(t, requestWithHeaders(t, s, "POST", "/v1/admin/lock", `{}`, hdr), 200)
	status(t, requestWithHeaders(t, s, "POST", "/v1/bluetooth/pin", `{"pin":"4829"}`, hdr), 403)

	// Cooldown after 5 failed unlocks.
	for i := 0; i < 5; i++ {
		status(t, request(t, s, "POST", "/v1/admin/unlock", `{"password":"wrong"}`, true), 403)
	}
	status(t, request(t, s, "POST", "/v1/admin/unlock", `{"password":"HouseholdPass9"}`, true), 429)
}

func TestPlaybackPriorityHTTPHandlers(t *testing.T) {
	e, s := setup(t)
	defer e.Close()

	status(t, request(t, s, "POST", "/v1/playback/priority", `{"priority":"bogus"}`, true), 400)
	resp := request(t, s, "POST", "/v1/playback/priority", `{"priority":"high","owner":"Home Assistant","label":"Adhan","ttl_seconds":120}`, true)
	if resp.StatusCode != 200 {
		t.Fatalf("expected 200 on POST /v1/playback/priority, got %d", resp.StatusCode)
	}
	resp.Body.Close()

	resp = request(t, s, "DELETE", "/v1/playback/priority", "", true)
	if resp.StatusCode != 200 {
		t.Fatalf("expected 200 on DELETE /v1/playback/priority, got %d", resp.StatusCode)
	}
	resp.Body.Close()
}
