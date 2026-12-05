// Package receiver supervises registered foreground processes. Process readiness
// and exit are deliberately separate from receiver playback and output release.
// No command path or argument is accepted from the management HTTP API.
package receiver

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"time"
)

var (
	ErrSpec     = errors.New("invalid registered receiver specification")
	ErrBusy     = errors.New("receiver process or readiness probe is still active")
	ErrStale    = errors.New("receiver handle belongs to an earlier generation")
	ErrIdentity = errors.New("registered executable identity does not match")
	ErrSpawn    = errors.New("receiver process could not start")
	ErrReady    = errors.New("receiver readiness was not established")
	ErrExited   = errors.New("receiver exited before readiness")
	ErrStop     = errors.New("receiver termination is unconfirmed")
)

var namePattern = regexp.MustCompile(`^[A-Za-z0-9_-]{1,64}$`)
var digestPattern = regexp.MustCompile(`^[a-f0-9]{64}$`)
var envPattern = regexp.MustCompile(`^[A-Z][A-Z0-9_]{0,63}$`)

// Spec is supplied by trusted registration code, not JSON. Only foreground
// processes without daemonization/hooks/descendant services are supported.
// SHA256 is a bounded preflight identity check, not signed deployment or an
// atomic executable attestation; production files also require trusted storage.
type Spec struct {
	ID             string
	Executable     string
	SHA256         string
	Args           []string
	Environment    []string
	Directory      string
	StartupTimeout time.Duration
	StopGrace      time.Duration
	LogBytes       int
	Ready          func(context.Context) error
	Assets         []PinnedFile
}
type PinnedFile struct {
	Path   string
	SHA256 string
}

type Token struct {
	ID         string `json:"id"`
	Instance   string `json:"instance"`
	Generation uint64 `json:"generation"`
}

type Snapshot struct {
	Token     Token      `json:"token"`
	Revision  uint64     `json:"revision"`
	State     string     `json:"state"`
	PID       int        `json:"pid"`
	Ready     bool       `json:"ready"`
	Reason    string     `json:"reason"`
	StartedAt *time.Time `json:"started_at"`
	ExitedAt  *time.Time `json:"exited_at"`
	ExitCode  *int       `json:"exit_code"`
	Forced    bool       `json:"forced"`
}

func (s Snapshot) clone() Snapshot {
	if s.StartedAt != nil {
		v := *s.StartedAt
		s.StartedAt = &v
	}
	if s.ExitedAt != nil {
		v := *s.ExitedAt
		s.ExitedAt = &v
	}
	if s.ExitCode != nil {
		v := *s.ExitCode
		s.ExitCode = &v
	}
	return s
}

type owned struct {
	cmd           *exec.Cmd
	token         Token
	done          chan struct{}
	stopDone      chan struct{}
	stopRequested bool
	stopErr       error
	log           *tail
	final         Snapshot
}

type Supervisor struct {
	mu          sync.Mutex
	spec        Spec
	state       Snapshot
	current     *owned
	probeActive bool
	onChange    func(Snapshot)
}

func New(spec Spec, onChange func(Snapshot)) (*Supervisor, error) {
	if !namePattern.MatchString(spec.ID) || !filepath.IsAbs(spec.Executable) || !digestPattern.MatchString(spec.SHA256) || (spec.Directory != "" && !filepath.IsAbs(spec.Directory)) || len(spec.Args) > 32 || len(spec.Environment) > 32 {
		return nil, ErrSpec
	}
	total := 0
	for _, arg := range spec.Args {
		if strings.ContainsRune(arg, 0) || len(arg) > 2048 {
			return nil, ErrSpec
		}
		total += len(arg)
	}
	for _, entry := range spec.Environment {
		key, value, ok := strings.Cut(entry, "=")
		if !ok || !envPattern.MatchString(key) || strings.ContainsRune(value, 0) || len(value) > 4096 {
			return nil, ErrSpec
		}
		total += len(entry)
	}
	if total > 16384 {
		return nil, ErrSpec
	}
	if len(spec.Assets) > 8 {
		return nil, ErrSpec
	}
	for _, asset := range spec.Assets {
		if !filepath.IsAbs(asset.Path) || !digestPattern.MatchString(asset.SHA256) {
			return nil, ErrSpec
		}
	}
	if spec.StartupTimeout == 0 {
		spec.StartupTimeout = 5 * time.Second
	}
	if spec.StopGrace == 0 {
		spec.StopGrace = 500 * time.Millisecond
	}
	if spec.LogBytes == 0 {
		spec.LogBytes = 8192
	}
	if spec.StartupTimeout < 10*time.Millisecond || spec.StartupTimeout > 30*time.Second || spec.StopGrace < 10*time.Millisecond || spec.StopGrace > 5*time.Second || spec.LogBytes < 256 || spec.LogBytes > 65536 {
		return nil, ErrSpec
	}
	spec.Args = append([]string(nil), spec.Args...)
	spec.Environment = append([]string{}, spec.Environment...)
	spec.Assets = append([]PinnedFile(nil), spec.Assets...)
	instance := make([]byte, 16)
	if _, err := rand.Read(instance); err != nil {
		return nil, err
	}
	return &Supervisor{spec: spec, state: Snapshot{Token: Token{ID: spec.ID, Instance: hex.EncodeToString(instance)}, State: "stopped", Reason: "not_started"}, onChange: onChange}, nil
}

func (s *Supervisor) Snapshot() Snapshot { s.mu.Lock(); defer s.mu.Unlock(); return s.state.clone() }
func (s *Supervisor) snapshotFor(p *owned) Snapshot {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.current == p {
		return s.state.clone()
	}
	return p.final.clone()
}
func (s *Supervisor) notify() {
	if s.onChange != nil {
		s.onChange(s.Snapshot())
	}
}
func closed(ch <-chan struct{}) bool {
	select {
	case <-ch:
		return true
	default:
		return false
	}
}

func executableMatches(path, digest string) bool {
	f, err := os.Open(path)
	if err != nil {
		return false
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil || !info.Mode().IsRegular() || info.Size() > 128<<20 {
		return false
	}
	h := sha256.New()
	n, err := io.Copy(h, io.LimitReader(f, (128<<20)+1))
	return err == nil && n == info.Size() && hex.EncodeToString(h.Sum(nil)) == digest
}

func (s *Supervisor) Start(ctx context.Context) (Snapshot, error) {
	if ctx == nil {
		return s.Snapshot(), ErrSpec
	}
	if ctx.Err() != nil {
		return s.Snapshot(), ctx.Err()
	}
	s.mu.Lock()
	if s.probeActive || (s.current != nil && !closed(s.current.done)) {
		s.mu.Unlock()
		return s.Snapshot(), ErrBusy
	}
	if s.state.Token.Generation == math.MaxUint64 {
		s.mu.Unlock()
		return s.Snapshot(), ErrSpec
	}
	if !executableMatches(s.spec.Executable, s.spec.SHA256) {
		s.mu.Unlock()
		return s.Snapshot(), ErrIdentity
	}
	for _, asset := range s.spec.Assets {
		if !executableMatches(asset.Path, asset.SHA256) {
			s.mu.Unlock()
			return s.Snapshot(), ErrIdentity
		}
	}
	token := Token{ID: s.spec.ID, Instance: s.state.Token.Instance, Generation: s.state.Token.Generation + 1}
	cmd := exec.Command(s.spec.Executable, s.spec.Args...)
	cmd.Env = append([]string{}, s.spec.Environment...)
	cmd.Dir = s.spec.Directory
	cmd.Stdin = nil
	cmd.WaitDelay = s.spec.StopGrace
	configureProcess(cmd)
	log := &tail{limit: s.spec.LogBytes}
	cmd.Stdout = log
	cmd.Stderr = log
	p := &owned{cmd: cmd, token: token, done: make(chan struct{}), log: log}
	s.current = p
	s.state = Snapshot{Token: token, Revision: s.state.Revision + 1, State: "starting", Reason: "spawn_pending"}
	if ctx.Err() != nil {
		close(p.done)
		s.state.State = "stopped"
		s.state.Reason = "cancelled_before_spawn"
		p.final = s.state.clone()
		s.mu.Unlock()
		return s.snapshotFor(p), ctx.Err()
	}
	if err := cmd.Start(); err != nil {
		s.state.State = "failed"
		s.state.Reason = "spawn_failed"
		p.final = s.state.clone()
		close(p.done)
		s.mu.Unlock()
		s.notify()
		return s.snapshotFor(p), ErrSpawn
	}
	now := time.Now().UTC()
	s.state.StartedAt = &now
	s.state.PID = cmd.Process.Pid
	s.state.Reason = "process_started"
	if s.spec.Ready != nil {
		s.probeActive = true
	}
	go s.wait(p)
	s.mu.Unlock()
	s.notify()
	if s.spec.Ready == nil {
		s.mu.Lock()
		running := s.current == p && !closed(p.done) && !p.stopRequested
		if running {
			s.state.State = "running"
			s.state.Reason = "readiness_not_probed"
			s.state.Revision++
		}
		s.mu.Unlock()
		s.notify()
		if !running || closed(p.done) {
			return s.snapshotFor(p), ErrExited
		}
		return s.snapshotFor(p), nil
	}
	probeCtx, cancel := context.WithTimeout(ctx, s.spec.StartupTimeout)
	defer cancel()
	result := make(chan error, 1)
	go func() {
		defer func() { s.mu.Lock(); s.probeActive = false; s.mu.Unlock() }()
		defer func() {
			if recover() != nil {
				result <- ErrReady
			}
		}()
		result <- s.spec.Ready(probeCtx)
	}()
	var readyErr error
	select {
	case readyErr = <-result:
	case <-p.done:
		readyErr = ErrExited
	case <-probeCtx.Done():
		readyErr = probeCtx.Err()
	}
	if readyErr == nil && probeCtx.Err() == nil {
		s.mu.Lock()
		if s.current == p && !closed(p.done) && !p.stopRequested {
			s.state.State = "running"
			s.state.Ready = true
			s.state.Reason = "registered_probe_passed"
			s.state.Revision++
			s.mu.Unlock()
			s.notify()
			return s.snapshotFor(p), nil
		}
		s.mu.Unlock()
		readyErr = ErrExited
	}
	// Startup cancellation must not leave an unmanaged foreground child. Cleanup
	// has its own bounded budget and continues if the original caller has gone.
	cleanup, cancelCleanup := context.WithTimeout(context.Background(), 2*s.spec.StopGrace+100*time.Millisecond)
	_, _ = s.Stop(cleanup, token)
	cancelCleanup()
	if errors.Is(readyErr, ErrExited) {
		return s.snapshotFor(p), ErrExited
	}
	return s.snapshotFor(p), ErrReady
}

func (s *Supervisor) wait(p *owned) {
	err := p.cmd.Wait()
	code := -1
	if p.cmd.ProcessState != nil {
		code = p.cmd.ProcessState.ExitCode()
	}
	now := time.Now().UTC()
	s.mu.Lock()
	if s.current == p {
		s.state.Ready = false
		s.state.ExitedAt = &now
		s.state.ExitCode = &code
		s.state.Revision++
		if p.stopRequested {
			s.state.State = "stopped"
			s.state.Reason = "owner_stop"
		} else {
			s.state.State = "exited"
			s.state.Reason = "unexpected_exit"
		}
		if err != nil && code == 0 {
			s.state.Reason = "process_io_incomplete"
		}
		p.final = s.state.clone()
	}
	close(p.done)
	s.mu.Unlock()
	s.notify()
}

func (s *Supervisor) Stop(ctx context.Context, token Token) (Snapshot, error) {
	if ctx == nil {
		return s.Snapshot(), ErrSpec
	}
	s.mu.Lock()
	p := s.current
	if p == nil || p.token != token {
		s.mu.Unlock()
		return s.Snapshot(), ErrStale
	}
	if closed(p.done) {
		s.mu.Unlock()
		return s.snapshotFor(p), nil
	}
	if p.stopDone == nil {
		p.stopDone = make(chan struct{})
		p.stopRequested = true
		s.state.State = "stopping"
		s.state.Ready = false
		s.state.Reason = "owner_stop_requested"
		s.state.Revision++
		go s.stop(p)
	}
	done := p.stopDone
	s.mu.Unlock()
	s.notify()
	select {
	case <-done:
		s.mu.Lock()
		err := p.stopErr
		s.mu.Unlock()
		return s.snapshotFor(p), err
	case <-ctx.Done():
		return s.snapshotFor(p), ctx.Err()
	}
}

// Kill forcibly terminates the current process without an owner stop request.
// It exists for trusted lab fault injection — proving that a receiver death is
// not an output release — and is deliberately unreachable from the management
// HTTP API. Stop stays the only orderly shutdown path.
func (s *Supervisor) Kill(ctx context.Context, token Token) (Snapshot, error) {
	if ctx == nil {
		return Snapshot{}, ErrSpec
	}
	s.mu.Lock()
	p := s.current
	if p == nil || p.token != token {
		s.mu.Unlock()
		return s.Snapshot(), ErrStale
	}
	if closed(p.done) {
		s.mu.Unlock()
		return s.snapshotFor(p), nil
	}
	_ = p.cmd.Process.Kill()
	if s.current == p {
		s.state.Ready = false
		s.state.Forced = true
		s.state.Reason = "killed_without_owner_stop"
		s.state.Revision++
	}
	done := p.done
	s.mu.Unlock()
	s.notify()
	select {
	case <-done:
		// A kill that still ends in an observed exit is not a termination
		// failure; an exit that never arrives is reported through ctx.
		return s.snapshotFor(p), nil
	case <-ctx.Done():
		return s.snapshotFor(p), ctx.Err()
	}
}

func (s *Supervisor) stop(p *owned) {
	s.mu.Lock()
	forced := terminateProcess(p.cmd.Process)
	if forced {
		if s.current == p {
			s.state.Forced = true
			s.state.Revision++
		}
	}
	s.mu.Unlock()
	timer := time.NewTimer(s.spec.StopGrace)
	defer timer.Stop()
	select {
	case <-p.done:
	case <-timer.C:
		s.mu.Lock()
		_ = p.cmd.Process.Kill()
		if s.current == p {
			s.state.Forced = true
			s.state.Revision++
			if closed(p.done) {
				p.final = s.state.clone()
			}
		}
		s.mu.Unlock()
		select {
		case <-p.done:
		case <-time.After(s.spec.StopGrace):
			s.mu.Lock()
			p.stopErr = ErrStop
			if s.current == p {
				s.state.State = "termination_unknown"
				s.state.Ready = false
				s.state.Reason = "termination_unconfirmed"
				s.state.Revision++
			}
			s.mu.Unlock()
		}
	}
	s.mu.Lock()
	close(p.stopDone)
	s.mu.Unlock()
	s.notify()
}

// LogTail is a private diagnostic accessor for trusted tooling. Raw child output
// is deliberately absent from public lifecycle snapshots and HTTP responses.
func (s *Supervisor) LogTail() []byte {
	s.mu.Lock()
	p := s.current
	s.mu.Unlock()
	if p == nil {
		return nil
	}
	return p.log.copy()
}

type tail struct {
	mu    sync.Mutex
	limit int
	data  []byte
}

func (t *tail) Write(p []byte) (int, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	n := len(p)
	if n >= t.limit {
		t.data = append(t.data[:0], p[n-t.limit:]...)
	} else {
		if len(t.data)+n > t.limit {
			t.data = append(t.data[:0], t.data[len(t.data)+n-t.limit:]...)
		}
		t.data = append(t.data, p...)
	}
	return n, nil
}
func (t *tail) copy() []byte { t.mu.Lock(); defer t.mu.Unlock(); return append([]byte(nil), t.data...) }
