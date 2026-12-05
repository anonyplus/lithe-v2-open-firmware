package pairing

import (
	"os"
	"path/filepath"
	"testing"
)

func TestLocalPINIsReusedOnRestartAndRejectsCorruptStorage(t *testing.T) {
	path := filepath.Join(t.TempDir(), "speaker.pin")
	start := func() *Manager {
		t.Helper()
		manager, err := New(Config{DeviceID: "fixture"})
		if err != nil {
			t.Fatal(err)
		}
		return manager
	}
	first := start()
	if err := first.SetLocalPIN(path); err != nil {
		t.Fatal(err)
	}
	if first.pin != DefaultManagementPIN {
		t.Fatalf("expected default management PIN %q, got %q", DefaultManagementPIN, first.pin)
	}
	if err := first.SaveLocalPIN(path, "87654321"); err != nil {
		t.Fatal(err)
	}
	if err := first.SaveLocalPIN(path, "1234"); err == nil {
		t.Fatal("invalid custom PIN was accepted")
	}
	second := start()
	if err := second.SetLocalPIN(path); err != nil {
		t.Fatal(err)
	}
	if second.pin != "87654321" {
		t.Fatalf("restart did not reuse persisted custom PIN: got %q", second.pin)
	}
	if err := os.WriteFile(path, []byte("invalid"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := start().SetLocalPIN(path); err == nil {
		t.Fatal("invalid PIN storage was accepted")
	}
}
