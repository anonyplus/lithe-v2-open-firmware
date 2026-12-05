package main

import (
	"net/http/httptest"
	"speakerplatform/internal/control"
	"speakerplatform/internal/httpapi"
	"testing"
	"time"
)

func TestAllWritableSettingsAcrossBridgeProfiles(t *testing.T) {
	for _, mode := range []string{"none", "inner", "outer", "stock-mcu"} {
		t.Run(mode, func(t *testing.T) {
			var backend control.Backend = &control.Simulated{}
			if mode != "none" {
				backend = &control.SimulatedBridge{Outer: mode == "outer", StockMCU: mode == "stock-mcu"}
			}
			e, err := control.New(backend, 8)
			if err != nil {
				t.Fatal(err)
			}
			defer e.Close()
			token := "runtime-probe-test-token-at-least-32-characters"
			h, err := httpapi.Handler(e, token)
			if err != nil {
				t.Fatal(err)
			}
			s := httptest.NewServer(h)
			defer s.Close()
			c := s.Client()
			c.Timeout = 3 * time.Second
			result := settingsFlow(c, token, s.URL, mode)
			if result["writable_fields"] != 19 || result["physical_effects_tested"] != false {
				t.Fatal(result)
			}
		})
	}
}
