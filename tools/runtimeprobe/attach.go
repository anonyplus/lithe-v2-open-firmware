package main

import (
	"encoding/json"
	"errors"
	"net/http"
	"net/url"
	"os"
	"time"

	"speakerplatform/internal/httpapi"
)

func validateAttach(base string) error {
	u, err := url.Parse(base)
	if err != nil || u.Scheme != "http" || u.User != nil || u.Path != "" || u.RawQuery != "" || u.Fragment != "" || u.Port() == "" {
		return errors.New("attach requires a plain explicit loopback HTTP origin")
	}
	return httpapi.ValidateListen(u.Host)
}

// Attach is for the bounded benchlaunch child, not a stock or physical backend.
// The launcher independently enforces expiry even if this client disappears.
func runAttached(base, bridge string, sources bool) error {
	if err := validateAttach(base); err != nil {
		return err
	}
	switch bridge {
	case "none", "inner", "outer", "stock-mcu":
	default:
		return errors.New("invalid simulated bridge profile")
	}
	token := os.Getenv("SPEAKER_DEV_TOKEN")
	if len(token) < 32 {
		return errors.New("SPEAKER_DEV_TOKEN must have at least 32 characters")
	}
	client := &http.Client{Timeout: 3 * time.Second, CheckRedirect: func(_ *http.Request, _ []*http.Request) error { return errors.New("bench redirects are refused") }}
	defer client.CloseIdleConnections()
	before := request(client, token, "GET", base+"/v1/state", "", 200)
	assertSimulation(before)
	caps := request(client, token, "GET", base+"/v1/capabilities", "", 200)
	if caps["source_control"].(map[string]any)["available"] != sources {
		return errors.New("source capability does not match requested simulation profile")
	}
	settings := settingsFlow(client, token, base, bridge)
	var sourceChecks []string
	if sources {
		sourceChecks = sourceFlow(client, token, base)
	} else {
		request(client, token, "POST", base+"/v1/source-commands", `{"id":"bench_unavailable","operation":"reconcile"}`, 503)
	}
	after := request(client, token, "GET", base+"/v1/state", "", 200)
	assertSimulation(after)
	if after["boot_id"] != before["boot_id"] {
		return errors.New("daemon restarted during trial")
	}
	mediaChecks, err := mediaPipelineFlow()
	if err != nil {
		return err
	}
	return json.NewEncoder(os.Stdout).Encode(map[string]any{"scope": "attached simulated RAM-trial client", "settings_checks": settings, "source_checks": sourceChecks, "media_pipeline_checks": mediaChecks, "hardware_connected": false, "physical_effects_tested": false, "lifecycle_verified_by_this_client": false})
}
