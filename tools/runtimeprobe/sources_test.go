package main

import (
	"net/http/httptest"
	"testing"
	"time"

	"speakerplatform/internal/control"
	"speakerplatform/internal/httpapi"
)

func TestSourceClientCompletesAdmissionTakeoverAndRelease(t *testing.T) {
	e, err := control.NewWithOptions(&control.Simulated{}, control.Options{QueueDepth: 8, SimulateSources: true, SourceSimulationDelay: time.Millisecond})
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
	client := s.Client()
	client.Timeout = 3 * time.Second
	checks := sourceFlow(client, token, s.URL)
	if len(checks) != 6 {
		t.Fatalf("client checks incomplete: %v", checks)
	}
}
