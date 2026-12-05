package httpapi

import (
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"speakerplatform/internal/control"
)

type stubNameHook struct {
	lastName string
}

func (s *stubNameHook) OnSoftwareVolume(string, int)     {}
func (s *stubNameHook) OnAirPlayAuth(bool, string)       {}
func (s *stubNameHook) OnBluetoothGuestPairing(bool)     {}
func (s *stubNameHook) OnDeviceName(name string) error   { s.lastName = name; return nil }

func TestPendingWiFiCannotBeOverwritten(t *testing.T) {
	dir := t.TempDir()
	for _, body := range []string{"setup\n", wifiRequest("new network", "new password", "Kitchen")} {
		if err := queueNetworkRequest(dir, body); err != nil {
			t.Fatal(err)
		}
		if err := queueNetworkRequest(dir, "second"); !errors.Is(err, os.ErrExist) {
			t.Fatalf("duplicate request: %v", err)
		}
		p := filepath.Join(dir, "pending")
		got, err := os.ReadFile(p)
		if err != nil || string(got) != body {
			t.Fatalf("pending content changed: %v", err)
		}
		if err := os.Remove(p); err != nil {
			t.Fatal(err)
		}
	}
}

func TestWiFi64DigitKey(t *testing.T) {
	key := strings.Repeat("ab", 32)
	if err := validatePSK(key); err != nil {
		t.Fatal(err)
	}
	if err := validatePSK(strings.Repeat("x", 64)); err == nil {
		t.Fatal("accepted non-hexadecimal key")
	}
	body := wifiRequest("Home", key, "")
	if !strings.Contains(body, "ssid=486f6d65\n") || !strings.Contains(body, "psk="+key+"\n") {
		t.Fatal("invalid supplicant format")
	}
}

func TestDeviceHostnameSlug(t *testing.T) {
	cases := map[string]string{
		"Kitchen Speaker":       "kitchen-speaker",
		"  Living & Dining Room! ": "living-dining-room",
		"---":                   "lithe-speaker",
		strings.Repeat("ab", 25): strings.Repeat("ab", 16),
	}
	for input, want := range cases {
		if got := DeviceHostnameSlug(input); got != want {
			t.Fatalf("DeviceHostnameSlug(%q) = %q, want %q", input, got, want)
		}
	}
}

func TestSetDeviceNameEndpoint(t *testing.T) {
	e, err := control.New(&control.Simulated{Delay: time.Millisecond}, 2)
	if err != nil {
		t.Fatal(err)
	}
	defer e.Close()
	hook := &stubNameHook{}
	e.SetSoftwarePolicyHook(hook)
	h, err := Handler(e, testToken)
	if err != nil {
		t.Fatal(err)
	}
	s := httptest.NewServer(h)
	defer s.Close()

	// Valid rename.
	resp := request(t, s, "POST", "/v1/device/name", `{"device_name":"  Living Dining  "}`, true)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("valid rename status = %d, want 200", resp.StatusCode)
	}
	var payload map[string]string
	if err := json.NewDecoder(resp.Body).Decode(&payload); err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if payload["status"] != "updated" || payload["device_name"] != "Living Dining" || payload["hostname"] != "living-dining" {
		t.Fatalf("unexpected response payload: %#v", payload)
	}
	if hook.lastName != "Living Dining" {
		t.Fatalf("hook.lastName = %q, want %q", hook.lastName, "Living Dining")
	}

	// Empty name rejected.
	status(t, request(t, s, "POST", "/v1/device/name", `{"device_name":"   "}`, true), http.StatusBadRequest)
	// Invalid characters rejected.
	status(t, request(t, s, "POST", "/v1/device/name", `{"device_name":"Bad;Name"}`, true), http.StatusBadRequest)
	// Unknown field rejected.
	status(t, request(t, s, "POST", "/v1/device/name", `{"device_name":"Kitchen","extra":1}`, true), http.StatusBadRequest)
}
