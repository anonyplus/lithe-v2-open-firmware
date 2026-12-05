package httpapi

import (
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"strings"

	"speakerplatform/internal/control"
)

const (
	persistentWPAPath        = "/system/chrome/rw/wpa.conf"
	runtimeWPAPath           = "/data/wifi/wpa.conf"
	runtimeWPASupplicantPath = "/data/wifi/wpa_supplicant.conf"
	deviceNamePath           = "/system/chrome/rw/device_name"
	networkQueue             = "/system/chrome/rw/runtime/network-queue"
)

type networkStatusResponse struct {
	Mode            string `json:"mode"`
	WlanIP          string `json:"wlan_ip"`
	APIP            string `json:"ap_ip"`
	SSID            string `json:"ssid"`
	MAC             string `json:"mac"`
	WPAConfigured   bool   `json:"wpa_configured"`
	DeviceName      string `json:"device_name"`
	WifiRSSIDbm     *int   `json:"wifi_rssi_dbm,omitempty"`
	WifiSignalPct   *int   `json:"wifi_signal_pct,omitempty"`
	WifiNoiseDbm    *int   `json:"wifi_noise_dbm,omitempty"`
	WifiLinkQuality *int   `json:"wifi_link_quality,omitempty"`
}

func registerNetworkHandlers(mux *http.ServeMux, engine *control.Engine, write func(http.ResponseWriter, int, any), problem func(http.ResponseWriter, int, string)) {
	mux.HandleFunc("GET /v1/hardware/audio", func(w http.ResponseWriter, r *http.Request) {
		write(w, http.StatusOK, engine.HardwareAudioStatus())
	})

	mux.HandleFunc("POST /v1/hardware/audio", func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Content-Type") != "application/json" {
			problem(w, http.StatusUnsupportedMediaType, "Content-Type must be application/json")
			return
		}
		r.Body = http.MaxBytesReader(w, r.Body, 1024)
		var body struct {
			Volume         *int    `json:"volume"`
			LeftVolume     *int    `json:"left_volume"`
			RightVolume    *int    `json:"right_volume"`
			ChannelsLinked *bool   `json:"channels_linked"`
			Muted          *bool   `json:"muted"`
			Source         *string `json:"source"`
		}
		decoder := json.NewDecoder(r.Body)
		decoder.DisallowUnknownFields()
		if err := decoder.Decode(&body); err != nil {
			problem(w, http.StatusBadRequest, "invalid hardware audio JSON")
			return
		}
		var extra any
		if err := decoder.Decode(&extra); err != io.EOF {
			problem(w, http.StatusBadRequest, "only one JSON object is accepted")
			return
		}
		if body.Volume == nil && body.LeftVolume == nil && body.RightVolume == nil && body.ChannelsLinked == nil && body.Muted == nil && body.Source == nil {
			problem(w, http.StatusBadRequest, "specify at least one of volume, left_volume, right_volume, channels_linked, muted, or source")
			return
		}
		updated, err := engine.UpdateHardwareAudio(control.HardwareAudioUpdate{
			Volume:         body.Volume,
			LeftVolume:     body.LeftVolume,
			RightVolume:    body.RightVolume,
			ChannelsLinked: body.ChannelsLinked,
			Muted:          body.Muted,
			Source:         body.Source,
			BypassPriority: engine.VerifyAdminToken(r.Header.Get("X-Admin-Token")),
		})
		if err != nil {
			status := http.StatusBadRequest
			if errors.Is(err, control.ErrClosed) {
				status = http.StatusServiceUnavailable
			} else if errors.Is(err, control.ErrHighPriorityActive) {
				status = http.StatusConflict
			}
			problem(w, status, err.Error())
			return
		}
		write(w, http.StatusOK, updated)
	})

	mux.HandleFunc("POST /v1/playback/priority", func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Content-Type") != "application/json" {
			problem(w, http.StatusUnsupportedMediaType, "Content-Type must be application/json")
			return
		}
		r.Body = http.MaxBytesReader(w, r.Body, 1024)
		var body struct {
			Priority   string `json:"priority"`
			Owner      string `json:"owner"`
			Label      string `json:"label"`
			TTLSeconds int    `json:"ttl_seconds"`
		}
		decoder := json.NewDecoder(r.Body)
		decoder.DisallowUnknownFields()
		if err := decoder.Decode(&body); err != nil {
			problem(w, http.StatusBadRequest, "invalid playback priority JSON")
			return
		}
		var extra any
		if err := decoder.Decode(&extra); err != io.EOF {
			problem(w, http.StatusBadRequest, "only one JSON object is accepted")
			return
		}
		if body.Priority != "high" && body.Priority != "normal" {
			problem(w, http.StatusBadRequest, "priority must be high or normal")
			return
		}
		if len(body.Owner) > 64 || len(body.Label) > 64 {
			problem(w, http.StatusBadRequest, "owner and label must be <= 64 bytes")
			return
		}
		if body.TTLSeconds < 0 || body.TTLSeconds > 1800 {
			problem(w, http.StatusBadRequest, "ttl_seconds must be 0..1800")
			return
		}
		ttl := body.TTLSeconds
		if ttl == 0 && body.Priority == "high" {
			ttl = 420
		}
		updated, err := engine.SetPlaybackPriority(body.Priority, strings.TrimSpace(body.Owner), strings.TrimSpace(body.Label), ttl)
		if err != nil {
			status := http.StatusBadRequest
			if errors.Is(err, control.ErrClosed) {
				status = http.StatusServiceUnavailable
			}
			problem(w, status, err.Error())
			return
		}
		write(w, http.StatusOK, updated)
	})

	mux.HandleFunc("DELETE /v1/playback/priority", func(w http.ResponseWriter, r *http.Request) {
		force := r.URL.Query().Get("force") == "true"
		if force && !requireAdmin(w, r, engine, problem) {
			return
		}
		updated, err := engine.ClearPlaybackPriority(force || engine.VerifyAdminToken(r.Header.Get("X-Admin-Token")))
		if err != nil {
			status := http.StatusBadRequest
			if errors.Is(err, control.ErrClosed) {
				status = http.StatusServiceUnavailable
			}
			problem(w, status, err.Error())
			return
		}
		write(w, http.StatusOK, updated)
	})

	mux.HandleFunc("GET /v1/network/status", func(w http.ResponseWriter, r *http.Request) {
		write(w, http.StatusOK, readNetworkStatus())
	})

	mux.HandleFunc("POST /v1/device/name", func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Content-Type") != "application/json" {
			problem(w, http.StatusUnsupportedMediaType, "Content-Type must be application/json")
			return
		}
		r.Body = http.MaxBytesReader(w, r.Body, 1024)
		var body struct {
			DeviceName string `json:"device_name"`
		}
		decoder := json.NewDecoder(r.Body)
		decoder.DisallowUnknownFields()
		if err := decoder.Decode(&body); err != nil {
			problem(w, http.StatusBadRequest, "invalid device name JSON")
			return
		}
		var extra any
		if err := decoder.Decode(&extra); err != io.EOF {
			problem(w, http.StatusBadRequest, "only one JSON object is accepted")
			return
		}
		cleanName, err := validateDeviceName(body.DeviceName)
		if err != nil {
			problem(w, http.StatusBadRequest, err.Error())
			return
		}
		if cleanName == "" {
			problem(w, http.StatusBadRequest, "device_name is required")
			return
		}
		if err := engine.SetDeviceName(cleanName); err != nil {
			status := http.StatusInternalServerError
			if errors.Is(err, control.ErrClosed) {
				status = http.StatusServiceUnavailable
			}
			problem(w, status, err.Error())
			return
		}
		write(w, http.StatusOK, map[string]string{
			"status":      "updated",
			"device_name": cleanName,
			"hostname":    DeviceHostnameSlug(cleanName),
		})
	})

	mux.HandleFunc("POST /v1/network/wifi", func(w http.ResponseWriter, r *http.Request) {
		if !requireAdmin(w, r, engine, problem) {
			return
		}
		if r.Header.Get("Content-Type") != "application/json" {
			problem(w, http.StatusUnsupportedMediaType, "Content-Type must be application/json")
			return
		}
		r.Body = http.MaxBytesReader(w, r.Body, 4096)
		var body struct {
			SSID       string `json:"ssid"`
			PSK        string `json:"psk"`
			DeviceName string `json:"device_name"`
		}
		decoder := json.NewDecoder(r.Body)
		decoder.DisallowUnknownFields()
		if err := decoder.Decode(&body); err != nil {
			problem(w, http.StatusBadRequest, "invalid Wi-Fi configuration JSON")
			return
		}
		var extra any
		if err := decoder.Decode(&extra); err != io.EOF {
			problem(w, http.StatusBadRequest, "only one JSON object is accepted")
			return
		}
		if err := validateSSID(body.SSID); err != nil {
			problem(w, http.StatusBadRequest, err.Error())
			return
		}
		if err := validatePSK(body.PSK); err != nil {
			problem(w, http.StatusBadRequest, err.Error())
			return
		}
		cleanName, err := validateDeviceName(body.DeviceName)
		if err != nil {
			problem(w, http.StatusBadRequest, err.Error())
			return
		}
		if runtime.GOOS != "linux" {
			problem(w, http.StatusServiceUnavailable, "speaker Wi-Fi manager unavailable")
			return
		}
		if err := queueNetworkRequest(networkQueue, wifiRequest(body.SSID, body.PSK, cleanName)); err != nil {
			status := http.StatusInternalServerError
			if errors.Is(err, os.ErrExist) {
				status = http.StatusConflict
			}
			problem(w, status, "unable to queue Wi-Fi change; check for a pending request")
			return
		}
		write(w, http.StatusOK, map[string]string{
			"status": "provisioning",
			"ssid":   body.SSID,
		})
	})

	mux.HandleFunc("POST /v1/network/reset", func(w http.ResponseWriter, r *http.Request) {
		if !requireAdmin(w, r, engine, problem) {
			return
		}
		if !parseConfirmRequest(w, r, "invalid network reset JSON", problem) {
			return
		}
		if runtime.GOOS != "linux" {
			problem(w, http.StatusServiceUnavailable, "speaker Wi-Fi manager unavailable")
			return
		}
		if err := queueNetworkRequest(networkQueue, "setup\n"); err != nil {
			status := http.StatusInternalServerError
			if errors.Is(err, os.ErrExist) {
				status = http.StatusConflict
			}
			problem(w, status, "unable to queue setup; check for a pending request")
			return
		}
		write(w, http.StatusOK, map[string]string{
			"status": "entering_onboarding_ap",
		})
	})

	mux.HandleFunc("POST /v1/system/software-reset", func(w http.ResponseWriter, r *http.Request) {
		if !requireAdmin(w, r, engine, problem) {
			return
		}
		if !parseConfirmRequest(w, r, "invalid software reset JSON", problem) {
			return
		}
		respondSystemAction(w, "resetting_software", engine.RequestSoftwareReset(), write, problem)
	})

	mux.HandleFunc("POST /v1/system/reboot", func(w http.ResponseWriter, r *http.Request) {
		if !requireAdmin(w, r, engine, problem) {
			return
		}
		if !parseConfirmRequest(w, r, "invalid reboot JSON", problem) {
			return
		}
		respondSystemAction(w, "rebooting", engine.RequestReboot(), write, problem)
	})

	mux.HandleFunc("POST /v1/system/factory-reset", func(w http.ResponseWriter, r *http.Request) {
		if !requireAdmin(w, r, engine, problem) {
			return
		}
		if !parseConfirmRequest(w, r, "invalid factory reset JSON", problem) {
			return
		}
		respondSystemAction(w, "factory_resetting", engine.RequestFactoryReset(), write, problem)
	})
}

func parseConfirmRequest(w http.ResponseWriter, r *http.Request, invalidMsg string, problem func(http.ResponseWriter, int, string)) bool {
	if r.Header.Get("Content-Type") != "application/json" {
		problem(w, http.StatusUnsupportedMediaType, "Content-Type must be application/json")
		return false
	}
	r.Body = http.MaxBytesReader(w, r.Body, 1024)
	var body struct {
		Confirm bool `json:"confirm"`
	}
	decoder := json.NewDecoder(r.Body)
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&body); err != nil {
		problem(w, http.StatusBadRequest, invalidMsg)
		return false
	}
	var extra any
	if err := decoder.Decode(&extra); err != io.EOF {
		problem(w, http.StatusBadRequest, "only one JSON object is accepted")
		return false
	}
	if !body.Confirm {
		problem(w, http.StatusBadRequest, "confirm must be true")
		return false
	}
	return true
}

func respondSystemAction(w http.ResponseWriter, statusKey string, err error, write func(http.ResponseWriter, int, any), problem func(http.ResponseWriter, int, string)) {
	if err != nil {
		status := http.StatusInternalServerError
		if errors.Is(err, control.ErrClosed) {
			status = http.StatusServiceUnavailable
		} else if errors.Is(err, control.ErrSystemActionInProgress) {
			status = http.StatusConflict
		}
		problem(w, status, err.Error())
		return
	}
	write(w, http.StatusAccepted, map[string]string{
		"status": statusKey,
	})
}

func readNetworkStatus() networkStatusResponse {
	wlanIP, wlanMAC := inspectInterface("wlan0")
	apIP, apMAC := inspectInterface("p2p0")
	mac := wlanMAC
	if mac == "" {
		mac = apMAC
	}
	mode := "disconnected"
	if apIP == "192.168.43.1" {
		mode = "onboarding_ap"
	}
	if wlanIP != "" {
		mode = "station"
	}
	ssid, configured := readConfiguredSSID()
	deviceName := ""
	if raw, err := os.ReadFile(deviceNamePath); err == nil {
		deviceName = strings.TrimSpace(string(raw))
	}
	resp := networkStatusResponse{
		Mode:          mode,
		WlanIP:        wlanIP,
		APIP:          apIP,
		SSID:          ssid,
		MAC:           mac,
		WPAConfigured: configured,
		DeviceName:    deviceName,
	}
	if sig, ok := control.ReadWifiSignal("wlan0"); ok {
		rssi, pct, noise, qual := sig.RSSIDbm, sig.SignalPct, sig.NoiseDbm, sig.LinkQuality
		resp.WifiRSSIDbm = &rssi
		resp.WifiSignalPct = &pct
		resp.WifiNoiseDbm = &noise
		resp.WifiLinkQuality = &qual
	}
	return resp
}

func inspectInterface(name string) (ipv4 string, mac string) {
	iface, err := net.InterfaceByName(name)
	if err != nil {
		return "", ""
	}
	if len(iface.HardwareAddr) > 0 {
		mac = iface.HardwareAddr.String()
	}
	addrs, err := iface.Addrs()
	if err != nil {
		return "", mac
	}
	for _, a := range addrs {
		var ip net.IP
		switch v := a.(type) {
		case *net.IPNet:
			ip = v.IP
		case *net.IPAddr:
			ip = v.IP
		}
		if v4 := ip.To4(); v4 != nil && !v4.IsLoopback() {
			return v4.String(), mac
		}
	}
	return "", mac
}

func readConfiguredSSID() (string, bool) {
	for _, p := range []string{persistentWPAPath, runtimeWPAPath, runtimeWPASupplicantPath} {
		data, err := os.ReadFile(p)
		if err != nil || len(data) == 0 {
			continue
		}
		for _, line := range strings.Split(string(data), "\n") {
			trimmed := strings.TrimSpace(line)
			if strings.HasPrefix(trimmed, "ssid=") {
				if raw, err := hex.DecodeString(strings.TrimPrefix(trimmed, "ssid=")); err == nil && len(raw) > 0 {
					return string(raw), true
				}
			}
			if strings.HasPrefix(trimmed, "ssid=\"") && strings.HasSuffix(trimmed, "\"") && len(trimmed) >= 7 {
				return trimmed[6 : len(trimmed)-1], true
			}
		}
		return "", true
	}
	return "", false
}

func validateSSID(ssid string) error {
	if len(ssid) < 1 || len(ssid) > 32 {
		return errors.New("ssid must be 1 to 32 bytes")
	}
	for i := 0; i < len(ssid); i++ {
		c := ssid[i]
		if c < 0x20 || c == 0x7f || c == '"' || c == '\\' {
			return errors.New("ssid contains unsupported control or quote characters")
		}
	}
	return nil
}

func validatePSK(psk string) error {
	if psk == "" {
		return nil
	}
	if len(psk) == 64 {
		if _, err := hex.DecodeString(psk); err != nil {
			return errors.New("64-character PSK must be hexadecimal")
		}
	}
	if len(psk) < 8 || len(psk) > 64 {
		return errors.New("psk must be empty (open network) or 8 to 64 ASCII characters")
	}
	for i := 0; i < len(psk); i++ {
		c := psk[i]
		if c < 0x20 || c > 0x7e || c == '"' || c == '\\' {
			return errors.New("psk contains invalid ASCII or quote characters")
		}
	}
	return nil
}

func validateDeviceName(name string) (string, error) {
	trimmed := strings.TrimSpace(name)
	if trimmed == "" {
		return "", nil
	}
	if len(trimmed) > 48 {
		return "", errors.New("device_name must be 1 to 48 ASCII characters")
	}
	for i := 0; i < len(trimmed); i++ {
		c := trimmed[i]
		if c < 0x20 || c > 0x7e || c == '"' || c == '\\' || c == ';' || c == '$' || c == '`' {
			return "", errors.New("device_name contains unsupported characters")
		}
	}
	return trimmed, nil
}

// DeviceHostnameSlug converts a friendly speaker name into an RFC-safe DHCP/OS hostname slug.
func DeviceHostnameSlug(name string) string {
	var b strings.Builder
	lastDash := true
	for i := 0; i < len(name) && b.Len() < 32; i++ {
		c := name[i]
		if c >= 'A' && c <= 'Z' {
			c += 'a' - 'A'
		}
		if (c >= 'a' && c <= 'z') || (c >= '0' && c <= '9') {
			b.WriteByte(c)
			lastDash = false
		} else if !lastDash {
			b.WriteByte('-')
			lastDash = true
		}
	}
	slug := strings.Trim(b.String(), "-")
	if slug == "" {
		return "lithe-speaker"
	}
	return slug
}

// Encode SSIDs as bytes and quote passphrases using wpa_supplicant's literal
// quoted-string syntax. A 64-digit hexadecimal key is already a PSK.
func wifiRequest(ssid, psk, name string) string {
	key := " key_mgmt=NONE\n"
	if psk != "" {
		value := psk
		if len(psk) != 64 {
			value = "\"" + psk + "\""
		}
		key = " key_mgmt=WPA-PSK\n psk=" + value + "\n"
	}
	return fmt.Sprintf("# name=%s\nctrl_interface=/data/wifi\nupdate_config=0\nnetwork={\n ssid=%x\n%s}\n", name, ssid, key)
}

// Publish a complete, private request. A second writer cannot overwrite a
// request while the radio manager is testing it.
func queueNetworkRequest(dir, body string) error {
	if err := os.MkdirAll(dir, 0700); err != nil {
		return err
	}
	file, err := os.CreateTemp(dir, ".request-*")
	if err != nil {
		return err
	}
	defer os.Remove(file.Name())
	_, err = file.WriteString(body)
	if err == nil {
		err = file.Sync()
	}
	closeErr := file.Close()
	if err != nil {
		return err
	}
	if closeErr != nil {
		return closeErr
	}
	return os.Link(file.Name(), filepath.Join(dir, "pending"))
}
