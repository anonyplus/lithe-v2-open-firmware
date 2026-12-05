package main

import (
	"testing"
)

func TestAttachRefusesLANCredentialsRedirectOriginsAndUnexpectedPaths(t *testing.T) {
	for _, url := range []string{"http://192.168.50.55:7000", "http://localhost:19443", "http://user:secret@127.0.0.1:19443", "https://127.0.0.1:19443", "http://127.0.0.1:19443/commands", "http://127.0.0.1:19443?next=remote", "http://127.0.0.1", "http://0.0.0.0:19443"} {
		if validateAttach(url) == nil {
			t.Fatalf("accepted unsafe attach origin %q", url)
		}
	}
	if err := validateAttach("http://127.0.0.1:19443"); err != nil {
		t.Fatal(err)
	}
}

func TestMediaPipelineFlow(t *testing.T) {
	checks, err := mediaPipelineFlow()
	if err != nil {
		t.Fatalf("mediaPipelineFlow failed: %v", err)
	}
	if len(checks) != 5 {
		t.Fatalf("expected 5 media pipeline checks, got %v", checks)
	}
}
