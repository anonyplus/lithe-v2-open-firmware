package pairing

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
)

// DefaultManagementPIN is the factory default 8-digit pairing PIN used on
// initial setup or after a destructive Factory Reset until the owner sets an
// Admin password and chooses a custom Management PIN.
const DefaultManagementPIN = "12345678"

// SetLocalPIN reuses the room PIN created beside its pairing store, or
// initializes it to DefaultManagementPIN on first boot / after factory reset.
// The caller holds the store lock. Existing client grants are unaffected.
func (m *Manager) SetLocalPIN(path string) error {
	data, err := os.ReadFile(path)
	if err == nil {
		return m.SetPIN(strings.TrimSpace(string(data)))
	}
	if !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return m.SaveLocalPIN(path, DefaultManagementPIN)
}

// SaveLocalPIN validates and sets an 8-digit Management PIN in memory and,
// when path is non-empty, persists it atomically with 0600 permissions.
func (m *Manager) SaveLocalPIN(path, pin string) error {
	pin = strings.TrimSpace(pin)
	if !pinPattern.MatchString(pin) {
		return ErrRequest
	}
	if path != "" {
		if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
			return err
		}
		file, err := os.CreateTemp(filepath.Dir(path), ".pairing-pin-*")
		if err != nil {
			return err
		}
		defer os.Remove(file.Name())
		_, err = file.WriteString(pin + "\n")
		if err == nil {
			err = file.Sync()
		}
		if closeErr := file.Close(); err == nil {
			err = closeErr
		}
		if err != nil {
			return err
		}
		if err := os.Rename(file.Name(), path); err != nil {
			return err
		}
	}
	return m.SetPIN(pin)
}
