package pairing

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"time"
)

// storeBytes bounds the amount read from disk, so a damaged or hostile file
// cannot make startup allocate without limit.
const storeBytes = 64 << 10

var (
	activeStoreLocksMu sync.Mutex
	activeStoreLocks   = map[string]struct{}{}
)

// Store is one atomic file holding a device identity and its hashed token table.
// The file is written with owner-only permissions and contains a private key, so
// it is a device secret: it must never be committed, copied into a report or
// served over the network.
type Store struct {
	path string
	mu   sync.Mutex
	lock *os.File
}

// NewStore validates the path and returns a handle. It does not create anything;
// Save does.
func NewStore(path string) (*Store, error) {
	if strings.TrimSpace(path) == "" {
		return nil, ErrStore
	}
	return &Store{path: path}, nil
}

// Path is the file this store reads and writes.
func (s *Store) Path() string { return s.path }

// Lock acquires an exclusive single-owner lock for this store path (`<path>.lock`).
// Both in-process duplicate owners and concurrent OS processes fail closed with
// ErrStoreLocked. Because the OS kernel lock is tied to the open file descriptor,
// a hard-killed process releases its lock immediately on exit.
func (s *Store) Lock() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.lock != nil {
		return ErrStoreLocked
	}
	key := filepath.Clean(s.path)
	activeStoreLocksMu.Lock()
	if _, busy := activeStoreLocks[key]; busy {
		activeStoreLocksMu.Unlock()
		return ErrStoreLocked
	}
	activeStoreLocks[key] = struct{}{}
	activeStoreLocksMu.Unlock()

	releaseKey := func() {
		activeStoreLocksMu.Lock()
		delete(activeStoreLocks, key)
		activeStoreLocksMu.Unlock()
	}

	lockPath := s.path + ".lock"
	if info, err := os.Lstat(lockPath); err == nil {
		if info.Mode()&os.ModeSymlink != 0 || info.IsDir() {
			releaseKey()
			return ErrStore
		}
	}
	file, err := os.OpenFile(lockPath, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		releaseKey()
		return fmt.Errorf("%w: %w", ErrStore, err)
	}
	if runtime.GOOS != "windows" {
		if err := file.Chmod(0o600); err != nil {
			_ = file.Close()
			releaseKey()
			return fmt.Errorf("%w: %w", ErrStore, err)
		}
	}
	if err := lockOSFile(file); err != nil {
		_ = file.Close()
		releaseKey()
		return ErrStoreLocked
	}
	s.lock = file
	return nil
}

// Unlock releases the single-owner lock if held by this Store instance.
func (s *Store) Unlock() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.lock == nil {
		return nil
	}
	file := s.lock
	s.lock = nil
	lockPath := s.path + ".lock"
	if runtime.GOOS != "windows" {
		_ = os.Remove(lockPath)
	}
	unlockErr := unlockOSFile(file)
	closeErr := file.Close()
	if runtime.GOOS == "windows" {
		_ = os.Remove(lockPath)
	}
	activeStoreLocksMu.Lock()
	delete(activeStoreLocks, filepath.Clean(s.path))
	activeStoreLocksMu.Unlock()
	if unlockErr != nil {
		return fmt.Errorf("%w: %w", ErrStore, unlockErr)
	}
	if closeErr != nil {
		return fmt.Errorf("%w: %w", ErrStore, closeErr)
	}
	return nil
}

type document struct {
	Version       int           `json:"version"`
	DeviceID      string        `json:"device_id"`
	Identity      string        `json:"identity_pem"`
	Issued        uint64        `json:"issued"`
	CooldownUntil *time.Time    `json:"cooldown_until,omitempty"`
	Rejected      int           `json:"rejected_proofs,omitempty"`
	Grants        []StoredGrant `json:"grants"`
}

// Save writes a temporary file in the destination directory, flushes it, then
// renames it over the target. A failure leaves the previous file intact rather
// than a truncated key or token table. On platforms that support it, the
// directory is synced after the rename.
func (s *Store) Save(identity *Identity, state State) error {
	if identity == nil || identity.DeviceID() != state.DeviceID || state.Rejected < 0 {
		return ErrStore
	}
	if state.CooldownUntil != nil && state.CooldownUntil.IsZero() {
		return ErrStore
	}
	encoded, err := identity.MarshalPEM()
	if err != nil {
		return fmt.Errorf("%w: %w", ErrStore, err)
	}
	body, err := json.Marshal(document{
		Version:       state.Version,
		DeviceID:      state.DeviceID,
		Identity:      string(encoded),
		Issued:        state.Issued,
		CooldownUntil: state.CooldownUntil,
		Rejected:      state.Rejected,
		Grants:        state.Grants,
	})
	if err != nil {
		return fmt.Errorf("%w: %w", ErrStore, err)
	}
	body = append(body, '\n')

	directory := filepath.Dir(s.path)
	temp, err := os.CreateTemp(directory, filepath.Base(s.path)+".tmp-*")
	if err != nil {
		return fmt.Errorf("%w: %w", ErrStore, err)
	}
	name := temp.Name()
	discard := func() {
		_ = temp.Close()
		_ = os.Remove(name)
	}
	if err := temp.Chmod(0o600); err != nil {
		discard()
		return fmt.Errorf("%w: %w", ErrStore, err)
	}
	if _, err := temp.Write(body); err != nil {
		discard()
		return fmt.Errorf("%w: %w", ErrStore, err)
	}
	if err := temp.Sync(); err != nil {
		discard()
		return fmt.Errorf("%w: %w", ErrStore, err)
	}
	if err := temp.Close(); err != nil {
		_ = os.Remove(name)
		return fmt.Errorf("%w: %w", ErrStore, err)
	}
	if err := os.Rename(name, s.path); err != nil {
		_ = os.Remove(name)
		return fmt.Errorf("%w: %w", ErrStore, err)
	}
	if handle, err := os.Open(directory); err == nil {
		_ = handle.Sync()
		_ = handle.Close()
	}
	return nil
}

// Load reads and validates a store for deviceID. Every problem, including a
// foreign device, a wrong version, trailing data or oversized groups, is
// reported as ErrStore so a caller fails closed instead of silently starting
// with a partial identity.
func (s *Store) Load(deviceID string) (*Identity, State, error) {
	file, err := os.Open(s.path)
	if err != nil {
		return nil, State{}, fmt.Errorf("%w: %w", ErrStore, err)
	}
	defer file.Close()
	info, err := file.Stat()
	if err != nil || info.IsDir() || info.Size() <= 0 || info.Size() > storeBytes {
		return nil, State{}, ErrStore
	}
	// The file contains a private key; refuse group/other readable material
	// where the mode bits are meaningful.
	if runtime.GOOS != "windows" && info.Mode().Perm()&0o077 != 0 {
		return nil, State{}, ErrStore
	}
	body, err := io.ReadAll(io.LimitReader(file, storeBytes))
	if err != nil {
		return nil, State{}, ErrStore
	}
	decoder := json.NewDecoder(bytes.NewReader(body))
	decoder.DisallowUnknownFields()
	var doc document
	if err := decoder.Decode(&doc); err != nil {
		return nil, State{}, ErrStore
	}
	var extra any
	if err := decoder.Decode(&extra); err != io.EOF {
		return nil, State{}, ErrStore
	}
	if doc.Version != stateVersion || doc.DeviceID != deviceID || doc.Rejected < 0 {
		return nil, State{}, ErrStore
	}
	if doc.CooldownUntil != nil && doc.CooldownUntil.IsZero() {
		return nil, State{}, ErrStore
	}
	identity, err := ParseIdentity(deviceID, []byte(doc.Identity))
	if err != nil {
		return nil, State{}, ErrStore
	}
	return identity, State{
		Version:       doc.Version,
		DeviceID:      doc.DeviceID,
		Issued:        doc.Issued,
		CooldownUntil: doc.CooldownUntil,
		Rejected:      doc.Rejected,
		Grants:        doc.Grants,
	}, nil
}
