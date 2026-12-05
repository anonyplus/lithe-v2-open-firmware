package releaseinfo

import (
	"os"
	"path/filepath"
	"testing"
)

func TestFingerprintRequiresAllComponentsAndChangesWithAudioCode(t *testing.T) {
	dir := t.TempDir()
	a, b := filepath.Join(dir, "a"), filepath.Join(dir, "b")
	if err := os.WriteFile(a, []byte("daemon"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := Fingerprint(map[string]string{"daemon": a, "receiver": b}); err == nil {
		t.Fatal("missing component qualified")
	}
	if err := os.WriteFile(b, []byte("receiver1"), 0600); err != nil {
		t.Fatal(err)
	}
	one, err := Fingerprint(map[string]string{"daemon": a, "receiver": b})
	if err != nil {
		t.Fatal(err)
	}
	two, err := Fingerprint(map[string]string{"receiver": b, "daemon": a})
	if err != nil || one != two {
		t.Fatal("inventory order changed identity")
	}
	if err := os.WriteFile(b, []byte("receiver2"), 0600); err != nil {
		t.Fatal(err)
	}
	three, err := Fingerprint(map[string]string{"daemon": a, "receiver": b})
	if err != nil || one == three {
		t.Fatal("receiver change did not change identity")
	}
}

func TestInstalledFingerprintFromFallbackAndOverride(t *testing.T) {
	root := t.TempDir()
	binDir := filepath.Join(root, "bin")
	if err := os.MkdirAll(binDir, 0755); err != nil {
		t.Fatal(err)
	}
	selfExe := filepath.Join(dirOrTemp(t), "speakerd")
	if err := os.WriteFile(selfExe, []byte("speakerd-bin"), 0755); err != nil {
		t.Fatal(err)
	}
	for name, content := range map[string]string{
		"pcm-alsa-hw":    "pcm-bin",
		"nqptp":          "nqptp-bin",
		"shairport-sync": "shairport-fallback-v1",
	} {
		if err := os.WriteFile(filepath.Join(binDir, name), []byte(content), 0755); err != nil {
			t.Fatal(err)
		}
	}

	fallbackFP := installedFingerprintFrom(root, selfExe)
	if fallbackFP == "" {
		t.Fatal("expected non-empty fingerprint with fallback bin/shairport-sync")
	}

	// Empty receivers/current/shairport-sync must still fall back cleanly to bin/shairport-sync.
	curDir := filepath.Join(root, "receivers", "current")
	if err := os.MkdirAll(curDir, 0755); err != nil {
		t.Fatal(err)
	}
	curShairport := filepath.Join(curDir, "shairport-sync")
	if err := os.WriteFile(curShairport, []byte{}, 0755); err != nil {
		t.Fatal(err)
	}
	if got := installedFingerprintFrom(root, selfExe); got != fallbackFP {
		t.Fatalf("empty override should keep fallback fingerprint: got %q want %q", got, fallbackFP)
	}

	// Populated receivers/current/shairport-sync takes precedence and changes the digest.
	if err := os.WriteFile(curShairport, []byte("shairport-current-v1"), 0755); err != nil {
		t.Fatal(err)
	}
	curFP := installedFingerprintFrom(root, selfExe)
	if curFP == "" || curFP == fallbackFP {
		t.Fatalf("expected distinct non-empty fingerprint for receivers/current override, got %q (fallback %q)", curFP, fallbackFP)
	}

	// Updating receivers/current/shairport-sync changes the digest again.
	if err := os.WriteFile(curShairport, []byte("shairport-current-v2"), 0755); err != nil {
		t.Fatal(err)
	}
	curFP2 := installedFingerprintFrom(root, selfExe)
	if curFP2 == "" || curFP2 == curFP {
		t.Fatalf("expected fingerprint to change when receivers/current/shairport-sync changes")
	}
}

func dirOrTemp(t *testing.T) string {
	t.Helper()
	return t.TempDir()
}
