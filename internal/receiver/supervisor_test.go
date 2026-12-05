package receiver

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"os/signal"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"speakerplatform/internal/source"
)

func TestReceiverFixtureProcess(t *testing.T) {
	if os.Getenv("RECEIVER_FIXTURE") != "1" {
		return
	}
	mode := os.Args[len(os.Args)-1]
	if mode == "exit" {
		os.Exit(7)
	}
	if os.Getenv("SPEAKER_DEV_TOKEN") != "" {
		fmt.Println("INHERITED_MANAGEMENT_TOKEN")
		os.Exit(9)
	}
	if mode == "ignore" {
		signal.Ignore(syscall.SIGTERM)
	}
	if mode == "noisy" {
		fmt.Print(strings.Repeat("X", 100000))
	}
	fmt.Println("READY")
	for {
		time.Sleep(time.Second)
	}
}

func fixtureSpec(t *testing.T, mode string) Spec {
	t.Helper()
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	args := []string{"-test.run=^TestReceiverFixtureProcess$", "--", mode}
	if emulator := os.Getenv("RECEIVER_TEST_EMULATOR"); emulator != "" {
		args = append([]string{"-cpu", "cortex-a9", exe}, args...)
		exe = emulator
	}
	data, err := os.ReadFile(exe)
	if err != nil {
		t.Fatal(err)
	}
	digest := sha256.Sum256(data)
	return Spec{ID: "fixture", Executable: exe, SHA256: hex.EncodeToString(digest[:]), Args: args, Environment: []string{"RECEIVER_FIXTURE=1"}, StartupTimeout: time.Second, StopGrace: 80 * time.Millisecond, LogBytes: 1024}
}

func awaitReady(ctx context.Context, s *Supervisor) error {
	for {
		if bytes.Contains(s.LogTail(), []byte("READY")) {
			return nil
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(time.Millisecond):
		}
	}
}

func readySupervisor(t *testing.T, mode string) *Supervisor {
	t.Helper()
	spec := fixtureSpec(t, mode)
	var s *Supervisor
	spec.Ready = func(ctx context.Context) error { return awaitReady(ctx, s) }
	var err error
	s, err = New(spec, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		snap := s.Snapshot()
		if snap.Token.Generation > 0 {
			ctx, cancel := context.WithTimeout(context.Background(), time.Second)
			defer cancel()
			_, _ = s.Stop(ctx, snap.Token)
		}
	})
	return s
}

func TestForegroundLifecycleAndStaleStopHandle(t *testing.T) {
	s := readySupervisor(t, "ready")
	first, err := s.Start(context.Background())
	if err != nil || !first.Ready || first.State != "running" {
		t.Fatalf("%+v %v", first, err)
	}
	if _, err := s.Start(context.Background()); !errors.Is(err, ErrBusy) {
		t.Fatal("second foreground child admitted")
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	stopped, err := s.Stop(ctx, first.Token)
	if err != nil || stopped.State != "stopped" || stopped.Ready || stopped.ExitedAt == nil {
		t.Fatalf("%+v %v", stopped, err)
	}
	second, err := s.Start(context.Background())
	if err != nil || second.Token.Generation <= first.Token.Generation {
		t.Fatalf("%+v %v", second, err)
	}
	if _, err := s.Stop(ctx, first.Token); !errors.Is(err, ErrStale) || s.Snapshot().State != "running" {
		t.Fatal("old handle stopped replacement")
	}
	copy := s.Snapshot()
	*copy.StartedAt = time.Time{}
	if s.Snapshot().StartedAt.IsZero() {
		t.Fatal("snapshot timestamp alias")
	}
}

func TestIdentityAndRegistrationBounds(t *testing.T) {
	spec := fixtureSpec(t, "ready")
	spec.SHA256 = strings.Repeat("0", 64)
	s, err := New(spec, nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.Start(context.Background()); !errors.Is(err, ErrIdentity) || s.Snapshot().PID != 0 {
		t.Fatal("unmatched executable launched")
	}
	for _, bad := range []Spec{{ID: "bad", Executable: "relative", SHA256: strings.Repeat("a", 64)}, {ID: "bad", Executable: filepath.Join(t.TempDir(), "file"), SHA256: "invalid"}} {
		if _, err := New(bad, nil); !errors.Is(err, ErrSpec) {
			t.Fatal("invalid registration accepted")
		}
	}
}

func TestLogsBoundedAndParentCredentialsNotInherited(t *testing.T) {
	t.Setenv("SPEAKER_DEV_TOKEN", "fixture-parent-token-must-not-reach-child")
	s := readySupervisor(t, "noisy")
	snapshot, err := s.Start(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	log := s.LogTail()
	if len(log) > 1024 || !bytes.Contains(log, []byte("READY")) || bytes.Contains(log, []byte("INHERITED")) {
		t.Fatal("unbounded log or inherited management token")
	}
	log[0] = '!'
	if bytes.Equal(log, s.LogTail()) {
		t.Fatal("mutable log alias")
	}
	if snapshot.State != "running" {
		t.Fatalf("%+v", snapshot)
	}
}

func TestReadinessDoesNotFollowProcessExit(t *testing.T) {
	s := readySupervisor(t, "exit")
	state, err := s.Start(context.Background())
	if !errors.Is(err, ErrExited) || state.Ready || state.ExitCode == nil || *state.ExitCode != 7 {
		t.Fatalf("%+v %v", state, err)
	}
}

func TestCancelledStartupAndStuckProbeRemainBounded(t *testing.T) {
	gate := make(chan struct{})
	spec := fixtureSpec(t, "ready")
	var s *Supervisor
	spec.Ready = func(ctx context.Context) error { <-gate; return awaitReady(ctx, s) }
	var err error
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	s, err = New(spec, func(snapshot Snapshot) {
		if snapshot.Reason == "process_started" {
			cancel()
		}
	})
	if err != nil {
		t.Fatal(err)
	}
	state, err := s.Start(ctx)
	if !errors.Is(err, ErrReady) || state.Ready || state.ExitedAt == nil {
		t.Fatalf("%+v %v", state, err)
	}
	if _, err := s.Start(context.Background()); !errors.Is(err, ErrBusy) {
		t.Fatal("stuck probe spawned another worker")
	}
	close(gate)
	end := time.Now().Add(time.Second)
	for {
		s.mu.Lock()
		active := s.probeActive
		s.mu.Unlock()
		if !active {
			break
		}
		if time.Now().After(end) {
			t.Fatal("probe did not exit")
		}
		time.Sleep(time.Millisecond)
	}
}

func TestKillTerminatesWithoutOwnerStopAndStaysStale(t *testing.T) {
	s := readySupervisor(t, "ignore")
	state, err := s.Start(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	killed, err := s.Kill(ctx, state.Token)
	if err != nil || killed.State != "exited" || killed.ExitedAt == nil || killed.Ready || !killed.Forced {
		t.Fatalf("%+v %v", killed, err)
	}
	if killed.Reason != "unexpected_exit" {
		t.Fatalf("kill was reported as an owner stop: %s", killed.Reason)
	}
	if _, err := s.Kill(ctx, state.Token); err != nil {
		t.Fatal("repeat kill on a dead generation was not idempotent")
	}
	next, err := s.Start(context.Background())
	if err != nil || next.Token.Generation <= state.Token.Generation {
		t.Fatalf("%+v %v", next, err)
	}
	if _, err := s.Kill(ctx, state.Token); !errors.Is(err, ErrStale) {
		t.Fatal("stale handle killed the replacement process")
	}
}

func TestStopBudgetAndConcurrentStopRequests(t *testing.T) {
	s := readySupervisor(t, "ignore")
	registry := NewRegistry()
	s.onChange = func(snapshot Snapshot) { _ = registry.Observe(snapshot) }
	if err := registry.Register(Capabilities{ID: s.spec.ID, Source: source.AirPlay, Role: "receiver", Version: "fixture", ExecutableSHA256: s.spec.SHA256, Scope: "lab_candidate"}, s); err != nil {
		t.Fatal(err)
	}
	state, err := s.Start(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	for range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			ctx, cancel := context.WithTimeout(context.Background(), time.Second)
			defer cancel()
			if _, err := s.Stop(ctx, state.Token); err != nil {
				t.Error(err)
			}
		}()
	}
	wg.Wait()
	state = s.Snapshot()
	if state.State != "stopped" || state.Ready || !state.Forced {
		t.Fatalf("%s: %+v", runtime.GOOS, state)
	}
	if observed := registry.Snapshot()[0].Process; !observed.Forced || observed.Ready || observed.Revision != state.Revision {
		t.Fatalf("forced stop not reflected in capabilities: %+v", observed)
	}
}

func TestMissingProbeNeverClaimsReceiverReady(t *testing.T) {
	spec := fixtureSpec(t, "ready")
	s, err := New(spec, nil)
	if err != nil {
		t.Fatal(err)
	}
	state, err := s.Start(context.Background())
	if err != nil || state.Ready || state.Reason != "readiness_not_probed" {
		t.Fatalf("%+v %v", state, err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	_, _ = s.Stop(ctx, state.Token)
}

func TestStartStoppedByObserverDoesNotReportSuccess(t *testing.T) {
	spec := fixtureSpec(t, "ready")
	var s *Supervisor
	var once sync.Once
	var err error
	s, err = New(spec, func(snapshot Snapshot) {
		if snapshot.Reason == "process_started" {
			once.Do(func() {
				ctx, cancel := context.WithTimeout(context.Background(), time.Second)
				defer cancel()
				_, _ = s.Stop(ctx, snapshot.Token)
			})
		}
	})
	if err != nil {
		t.Fatal(err)
	}
	state, err := s.Start(context.Background())
	if !errors.Is(err, ErrExited) || state.State != "stopped" || state.Ready {
		t.Fatalf("%+v %v", state, err)
	}
}

func TestCompletedOperationKeepsItsOwnGeneration(t *testing.T) {
	s := readySupervisor(t, "ready")
	first, err := s.Start(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	s.mu.Lock()
	old := s.current
	s.mu.Unlock()
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	if _, err := s.Stop(ctx, first.Token); err != nil {
		t.Fatal(err)
	}
	second, err := s.Start(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	completed := s.snapshotFor(old)
	if completed.Token != first.Token || completed.Token == second.Token || completed.State != "stopped" {
		t.Fatalf("old operation returned replacement: %+v", completed)
	}
}

func TestPinnedAssetsMustMatchBeforeSpawn(t *testing.T) {
	spec := fixtureSpec(t, "ready")
	path := filepath.Join(t.TempDir(), "receiver.conf")
	if err := os.WriteFile(path, []byte("trusted"), 0600); err != nil {
		t.Fatal(err)
	}
	digest := sha256.Sum256([]byte("trusted"))
	spec.Assets = []PinnedFile{{Path: path, SHA256: hex.EncodeToString(digest[:])}}
	s, err := New(spec, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte("changed"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Start(context.Background()); !errors.Is(err, ErrIdentity) || s.Snapshot().PID != 0 {
		t.Fatal("modified receiver config admitted")
	}
}
