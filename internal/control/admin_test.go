package control

import (
	"errors"
	"path/filepath"
	"testing"
	"time"
)

type fakeSSHHook struct {
	running bool
	calls   []bool
	fail    bool
}

func (f *fakeSSHHook) IsSSHRunning() bool { return f.running }
func (f *fakeSSHHook) SetSSHEnabled(enabled bool) error {
	if f.fail {
		return errors.New("ssh switch failed")
	}
	f.running = enabled
	f.calls = append(f.calls, enabled)
	return nil
}

func TestAdminModeLifecyclePersistenceAndCooldown(t *testing.T) {
	dir := t.TempDir()
	persistPath := filepath.Join(dir, "admin-auth.json")
	sshHook := &fakeSSHHook{running: true}

	e, err := New(&Simulated{Delay: time.Millisecond}, 4)
	if err != nil {
		t.Fatal(err)
	}
	defer e.Close()

	now := time.Date(2026, 11, 19, 12, 0, 0, 0, time.UTC)
	e.admin.now = func() time.Time { return now }
	if err := e.SetAdminPersistence(persistPath, sshHook); err != nil {
		t.Fatal(err)
	}
	if !e.VerifyAdminToken("") {
		t.Fatal("expected unconfigured admin mode to pass through")
	}
	if _, _, _, err := e.SetAdminPassword("", "short", nil); !errors.Is(err, ErrAdminBadPassword) {
		t.Fatalf("expected ErrAdminBadPassword for short password, got %v", err)
	}
	if _, _, err := e.UnlockAdmin("anything"); !errors.Is(err, ErrAdminNotConfigured) {
		t.Fatalf("expected ErrAdminNotConfigured, got %v", err)
	}

	disableSSH := true
	tok1, _, st, err := e.SetAdminPassword("", "HouseholdSecret1", &disableSSH)
	if err != nil {
		t.Fatal(err)
	}
	if !st.PasswordSet || st.SSHEnabled || st.SSHRunning || !st.AdminUnlocked {
		t.Fatalf("unexpected initial status: %+v", st)
	}
	if !e.VerifyAdminToken(tok1) || e.VerifyAdminToken("") {
		t.Fatal("admin token verification mismatch")
	}

	// Trigger 5 failed unlock attempts -> cooldown on 6th.
	for i := 0; i < 5; i++ {
		if _, _, err := e.UnlockAdmin("WrongPass"); !errors.Is(err, ErrAdminUnauthorized) {
			t.Fatalf("attempt %d expected ErrAdminUnauthorized, got %v", i, err)
		}
	}
	if _, _, err := e.UnlockAdmin("HouseholdSecret1"); !errors.Is(err, ErrAdminCooldown) {
		t.Fatalf("expected ErrAdminCooldown during lockout, got %v", err)
	}

	now = now.Add(31 * time.Second)
	tok2, _, err := e.UnlockAdmin("HouseholdSecret1")
	if err != nil {
		t.Fatalf("expected unlock after cooldown, got %v", err)
	}
	if !e.VerifyAdminToken(tok2) {
		t.Fatal("expected tok2 valid")
	}

	// Token expiry and revocation.
	e.LockAdmin(tok1)
	if e.VerifyAdminToken(tok1) || !e.VerifyAdminToken(tok2) {
		t.Fatal("expected only tok1 revoked")
	}
	now = now.Add(25 * time.Hour)
	if e.VerifyAdminToken(tok2) {
		t.Fatal("expected tok2 expired after 24h")
	}

	// Reload persisted admin-auth.json onto a new Engine instance.
	e2, err := New(&Simulated{Delay: time.Millisecond}, 4)
	if err != nil {
		t.Fatal(err)
	}
	defer e2.Close()
	sshHook2 := &fakeSSHHook{running: true}
	if err := e2.SetAdminPersistence(persistPath, sshHook2); err != nil {
		t.Fatal(err)
	}
	if !e2.AdminPasswordSet() || e2.VerifyAdminToken("") {
		t.Fatal("expected persisted admin password active and locked across restart")
	}
	if sshHook2.running {
		t.Fatal("expected SetAdminPersistence to synchronize persisted ssh_enabled=false")
	}
	if _, _, err := e2.UnlockAdmin("HouseholdSecret1"); err != nil {
		t.Fatalf("expected persisted password to unlock new engine: %v", err)
	}
}

func TestSetAdminPasswordRollsBackSSHOnHookFailure(t *testing.T) {
	dir := t.TempDir()
	persistPath := filepath.Join(dir, "admin-auth.json")
	sshHook := &fakeSSHHook{running: true}

	e, err := New(&Simulated{Delay: time.Millisecond}, 4)
	if err != nil {
		t.Fatal(err)
	}
	defer e.Close()
	if err := e.SetAdminPersistence(persistPath, sshHook); err != nil {
		t.Fatal(err)
	}

	sshHook.fail = true
	disableSSH := true
	_, _, st, err := e.SetAdminPassword("", "HouseholdSecret1", &disableSSH)
	if err == nil {
		t.Fatal("expected error when SSH hook fails")
	}
	if !st.SSHEnabled || !st.SSHRunning {
		t.Fatalf("expected ssh_enabled and ssh_running rolled back to true, got %+v", st)
	}

	e2, err := New(&Simulated{Delay: time.Millisecond}, 4)
	if err != nil {
		t.Fatal(err)
	}
	defer e2.Close()
	sshHook2 := &fakeSSHHook{running: true}
	if err := e2.SetAdminPersistence(persistPath, sshHook2); err != nil {
		t.Fatal(err)
	}
	if !e2.AdminStatus("").SSHEnabled || !sshHook2.running || len(sshHook2.calls) != 1 || !sshHook2.calls[0] {
		t.Fatalf("expected persisted ssh_enabled=true after rollback, status=%+v calls=%v", e2.AdminStatus(""), sshHook2.calls)
	}
}
