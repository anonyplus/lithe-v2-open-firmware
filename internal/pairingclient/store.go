package pairingclient

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"time"
)

var ErrCredentialStore = errors.New("invalid client credential store")

const (
	credentialVersion = 1
	credentialBytes   = 16 << 10
)

// ClientCredential holds the pinned server fingerprint and bearer token issued
// to a paired client. Because it contains a live bearer token, it must be
// stored with owner-only permissions (0600) and never committed to Git.
type ClientCredential struct {
	Version     int       `json:"version"`
	DeviceID    string    `json:"device_id"`
	Fingerprint string    `json:"fingerprint"`
	TokenID     string    `json:"token_id"`
	Token       string    `json:"token"`
	Name        string    `json:"name"`
	ExpiresAt   time.Time `json:"expires_at"`
}

// Validate checks all structural invariants and verifies that the credential
// has not expired at now.
func (c ClientCredential) Validate(expectedDeviceID string, now time.Time) error {
	if c.Version != credentialVersion {
		return fmt.Errorf("%w: unsupported version %d", ErrCredentialStore, c.Version)
	}
	if !devicePattern.MatchString(c.DeviceID) || (expectedDeviceID != "" && c.DeviceID != expectedDeviceID) {
		return fmt.Errorf("%w: device id mismatch", ErrCredentialStore)
	}
	if !hex64Pattern.MatchString(c.Fingerprint) {
		return fmt.Errorf("%w: invalid fingerprint", ErrCredentialStore)
	}
	if !hex16Pattern.MatchString(c.TokenID) {
		return fmt.Errorf("%w: invalid token id", ErrCredentialStore)
	}
	if !hex64Pattern.MatchString(c.Token) {
		return fmt.Errorf("%w: invalid bearer token", ErrCredentialStore)
	}
	if !namePattern.MatchString(c.Name) {
		return fmt.Errorf("%w: invalid client name", ErrCredentialStore)
	}
	if !now.Before(c.ExpiresAt) {
		return fmt.Errorf("%w: credential has expired", ErrCredentialStore)
	}
	return nil
}

// CredentialStore reads and writes one ClientCredential file atomically with
// mode 0600.
type CredentialStore struct {
	path string
	now  func() time.Time
}

// NewCredentialStore validates the path and returns a store handle.
func NewCredentialStore(path string) (*CredentialStore, error) {
	if strings.TrimSpace(path) == "" {
		return nil, ErrCredentialStore
	}
	return &CredentialStore{
		path: path,
		now:  func() time.Time { return time.Now().UTC() },
	}, nil
}

// Path returns the underlying file path.
func (s *CredentialStore) Path() string { return s.path }

// Save validates cred and writes it via a 0600 temporary file, flush, rename
// and directory sync so an interrupted write never leaves a partial token file.
func (s *CredentialStore) Save(cred ClientCredential) error {
	cred.Fingerprint = strings.ToLower(cred.Fingerprint)
	cred.TokenID = strings.ToLower(cred.TokenID)
	cred.Token = strings.ToLower(cred.Token)
	cred.ExpiresAt = cred.ExpiresAt.UTC()
	if err := cred.Validate(cred.DeviceID, s.now()); err != nil {
		return err
	}
	body, err := json.Marshal(cred)
	if err != nil {
		return fmt.Errorf("%w: %v", ErrCredentialStore, err)
	}
	body = append(body, '\n')

	dir := filepath.Dir(s.path)
	temp, err := os.CreateTemp(dir, filepath.Base(s.path)+".tmp-*")
	if err != nil {
		return fmt.Errorf("%w: %v", ErrCredentialStore, err)
	}
	name := temp.Name()
	discard := func() {
		_ = temp.Close()
		_ = os.Remove(name)
	}
	if err := temp.Chmod(0o600); err != nil {
		discard()
		return fmt.Errorf("%w: %v", ErrCredentialStore, err)
	}
	if _, err := temp.Write(body); err != nil {
		discard()
		return fmt.Errorf("%w: %v", ErrCredentialStore, err)
	}
	if err := temp.Sync(); err != nil {
		discard()
		return fmt.Errorf("%w: %v", ErrCredentialStore, err)
	}
	if err := temp.Close(); err != nil {
		_ = os.Remove(name)
		return fmt.Errorf("%w: %v", ErrCredentialStore, err)
	}
	if err := os.Rename(name, s.path); err != nil {
		_ = os.Remove(name)
		return fmt.Errorf("%w: %v", ErrCredentialStore, err)
	}
	if handle, err := os.Open(dir); err == nil {
		_ = handle.Sync()
		_ = handle.Close()
	}
	return nil
}

// Load reads and validates a stored ClientCredential for expectedDeviceID.
func (s *CredentialStore) Load(expectedDeviceID string) (ClientCredential, error) {
	if !devicePattern.MatchString(expectedDeviceID) {
		return ClientCredential{}, ErrCredentialStore
	}
	file, err := os.Open(s.path)
	if err != nil {
		return ClientCredential{}, fmt.Errorf("%w: %w", ErrCredentialStore, err)
	}
	defer file.Close()
	info, err := file.Stat()
	if err != nil || info.IsDir() || info.Size() <= 0 || info.Size() > credentialBytes {
		return ClientCredential{}, ErrCredentialStore
	}
	if runtime.GOOS != "windows" && info.Mode().Perm()&0o077 != 0 {
		return ClientCredential{}, ErrCredentialStore
	}
	raw, err := io.ReadAll(io.LimitReader(file, credentialBytes))
	if err != nil {
		return ClientCredential{}, ErrCredentialStore
	}
	return parseCredentialBytes(raw, expectedDeviceID, s.now())
}

func parseCredentialBytes(raw []byte, expectedDeviceID string, now time.Time) (ClientCredential, error) {
	if len(raw) == 0 || len(raw) > credentialBytes {
		return ClientCredential{}, ErrCredentialStore
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	var cred ClientCredential
	if err := dec.Decode(&cred); err != nil {
		return ClientCredential{}, ErrCredentialStore
	}
	var extra any
	if err := dec.Decode(&extra); err != io.EOF {
		return ClientCredential{}, ErrCredentialStore
	}
	if err := cred.Validate(expectedDeviceID, now); err != nil {
		return ClientCredential{}, err
	}
	cred.ExpiresAt = cred.ExpiresAt.UTC()
	return cred, nil
}
