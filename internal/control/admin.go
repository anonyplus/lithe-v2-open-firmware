package control

import (
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"sync"
	"time"
)

var (
	ErrAdminUnauthorized  = errors.New("admin password or token rejected")
	ErrAdminCooldown      = errors.New("too many failed admin password attempts; try again shortly")
	ErrAdminNotConfigured = errors.New("admin password has not been configured")
	ErrAdminBadPassword   = errors.New("admin password must be 6 to 64 printable ASCII characters")
)

const (
	adminPBKDF2Iterations = 100000
	adminSaltBytes        = 16
	adminHashBytes        = 32
	adminTokenTTL         = 24 * time.Hour
	adminMaxTokens        = 16
	adminMaxAttempts      = 5
	adminCooldownDuration = 30 * time.Second
)

// SSHControlHook manages on-device SSH daemon state when admin mode toggles SSH.
type SSHControlHook interface {
	IsSSHRunning() bool
	SetSSHEnabled(enabled bool) error
}

// AdminStatus summarizes whether Household Admin Mode is configured, unlocked
// for the caller's token, and whether SSH remote management is enabled.
type AdminStatus struct {
	PasswordSet   bool `json:"password_set"`
	SSHEnabled    bool `json:"ssh_enabled"`
	SSHRunning    bool `json:"ssh_running"`
	AdminUnlocked bool `json:"admin_unlocked"`
}

type persistedAdminAuth struct {
	PasswordSalt string `json:"password_salt,omitempty"`
	PasswordHash string `json:"password_hash,omitempty"`
	SSHEnabled   bool   `json:"ssh_enabled"`
}

type adminTokenEntry struct {
	digest    [32]byte
	issuedSeq uint64
	expiresAt time.Time
}

type adminState struct {
	mu          sync.Mutex
	persistPath string
	sshHook     SSHControlHook

	passwordSet  bool
	passwordSalt []byte
	passwordHash []byte
	sshEnabled   bool

	failedAttempts int
	cooldownUntil  time.Time
	tokenSeq       uint64
	tokens         map[string]adminTokenEntry
	now            func() time.Time
}

func newAdminState() *adminState {
	return &adminState{
		sshEnabled: true,
		tokens:     make(map[string]adminTokenEntry),
		now:        func() time.Time { return time.Now().UTC() },
	}
}

func pbkdf2SHA256(password, salt []byte, iter, keyLen int) []byte {
	prf := func(key, data []byte) []byte {
		m := hmac.New(sha256.New, key)
		_, _ = m.Write(data)
		return m.Sum(nil)
	}
	numBlocks := (keyLen + sha256.Size - 1) / sha256.Size
	var dk []byte
	var u, t [sha256.Size]byte
	for block := 1; block <= numBlocks; block++ {
		msg := make([]byte, len(salt)+4)
		copy(msg, salt)
		msg[len(salt)] = byte(block >> 24)
		msg[len(salt)+1] = byte(block >> 16)
		msg[len(salt)+2] = byte(block >> 8)
		msg[len(salt)+3] = byte(block)

		first := prf(password, msg)
		copy(u[:], first)
		copy(t[:], first)
		for i := 2; i <= iter; i++ {
			next := prf(password, u[:])
			copy(u[:], next)
			for j := range t {
				t[j] ^= u[j]
			}
		}
		dk = append(dk, t[:]...)
	}
	return dk[:keyLen]
}

func validateAdminPassword(pw string) error {
	if len(pw) < 6 || len(pw) > 64 {
		return ErrAdminBadPassword
	}
	for i := 0; i < len(pw); i++ {
		c := pw[i]
		if c < 0x20 || c > 0x7e {
			return ErrAdminBadPassword
		}
	}
	return nil
}

func (a *adminState) verifyPasswordLocked(pw string) bool {
	if !a.passwordSet || len(a.passwordSalt) == 0 || len(a.passwordHash) == 0 {
		return false
	}
	candidate := pbkdf2SHA256([]byte(pw), a.passwordSalt, adminPBKDF2Iterations, len(a.passwordHash))
	return subtle.ConstantTimeCompare(candidate, a.passwordHash) == 1
}

func (a *adminState) persistLocked() error {
	if a.persistPath == "" {
		return nil
	}
	if err := os.MkdirAll(filepath.Dir(a.persistPath), 0700); err != nil {
		return err
	}
	payload := persistedAdminAuth{
		SSHEnabled: a.sshEnabled,
	}
	if a.passwordSet {
		payload.PasswordSalt = hex.EncodeToString(a.passwordSalt)
		payload.PasswordHash = hex.EncodeToString(a.passwordHash)
	}
	data, err := json.Marshal(payload)
	if err != nil {
		return err
	}
	tmp := a.persistPath + ".tmp"
	if err := os.WriteFile(tmp, data, 0600); err != nil {
		return err
	}
	return os.Rename(tmp, a.persistPath)
}

func (a *adminState) expireTokensLocked(now time.Time) {
	for k, entry := range a.tokens {
		if !now.Before(entry.expiresAt) {
			delete(a.tokens, k)
		}
	}
}

func (a *adminState) issueTokenLocked(now time.Time) (string, time.Time, error) {
	a.expireTokensLocked(now)
	var raw [32]byte
	if _, err := rand.Read(raw[:]); err != nil {
		return "", time.Time{}, err
	}
	tok := hex.EncodeToString(raw[:])
	sum := sha256.Sum256([]byte(tok))
	if len(a.tokens) >= adminMaxTokens {
		var oldestKey string
		var oldestSeq uint64
		for k, entry := range a.tokens {
			if oldestKey == "" || entry.issuedSeq < oldestSeq {
				oldestKey, oldestSeq = k, entry.issuedSeq
			}
		}
		if oldestKey != "" {
			delete(a.tokens, oldestKey)
		}
	}
	a.tokenSeq++
	exp := now.Add(adminTokenTTL)
	a.tokens[hex.EncodeToString(sum[:8])] = adminTokenEntry{
		digest:    sum,
		issuedSeq: a.tokenSeq,
		expiresAt: exp,
	}
	return tok, exp, nil
}

func (a *adminState) verifyTokenLocked(now time.Time, tok string) bool {
	if !a.passwordSet {
		return true
	}
	if len(tok) != 64 {
		return false
	}
	a.expireTokensLocked(now)
	sum := sha256.Sum256([]byte(tok))
	for _, entry := range a.tokens {
		if subtle.ConstantTimeCompare(entry.digest[:], sum[:]) == 1 {
			return true
		}
	}
	return false
}

// SetAdminPersistence configures the disk persistence path (e.g. admin-auth.json)
// and SSH lifecycle hook, loading existing admin credentials and synchronizing
// initial SSH state when present.
func (e *Engine) SetAdminPersistence(persistPath string, sshHook SSHControlHook) error {
	a := e.admin
	a.mu.Lock()
	a.persistPath = persistPath
	a.sshHook = sshHook
	if persistPath != "" {
		if raw, err := os.ReadFile(persistPath); err == nil {
			var saved persistedAdminAuth
			if json.Unmarshal(raw, &saved) == nil {
				a.sshEnabled = saved.SSHEnabled
				if saved.PasswordSalt != "" && saved.PasswordHash != "" {
					if salt, err1 := hex.DecodeString(saved.PasswordSalt); err1 == nil && len(salt) == adminSaltBytes {
						if h, err2 := hex.DecodeString(saved.PasswordHash); err2 == nil && len(h) == adminHashBytes {
							a.passwordSet = true
							a.passwordSalt = salt
							a.passwordHash = h
						}
					}
				}
			}
		}
	}
	sshEnabled := a.sshEnabled
	a.mu.Unlock()
	if sshHook != nil {
		return sshHook.SetSSHEnabled(sshEnabled)
	}
	return nil
}

// AdminPasswordSet reports whether a Household Admin Password is configured.
func (e *Engine) AdminPasswordSet() bool {
	a := e.admin
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.passwordSet
}

// VerifyAdminToken returns true if no Admin Password is set or if adminToken is valid.
func (e *Engine) VerifyAdminToken(adminToken string) bool {
	a := e.admin
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.verifyTokenLocked(a.now(), adminToken)
}

// AdminStatus returns current Admin Mode & SSH status for the caller's token.
func (e *Engine) AdminStatus(adminToken string) AdminStatus {
	a := e.admin
	a.mu.Lock()
	passwordSet := a.passwordSet
	sshEnabled := a.sshEnabled
	unlocked := a.verifyTokenLocked(a.now(), adminToken)
	hook := a.sshHook
	a.mu.Unlock()

	sshRunning := false
	if hook != nil {
		sshRunning = hook.IsSSHRunning()
	}
	return AdminStatus{
		PasswordSet:   passwordSet,
		SSHEnabled:    sshEnabled,
		SSHRunning:    sshRunning,
		AdminUnlocked: unlocked,
	}
}

// SetAdminPassword configures or rotates the speaker's Household Admin Password,
// optionally toggling SSH, persists credentials, and returns an active Admin Token.
func (e *Engine) SetAdminPassword(currentPassword, newPassword string, disableSSH *bool) (string, time.Time, AdminStatus, error) {
	if err := validateAdminPassword(newPassword); err != nil {
		return "", time.Time{}, AdminStatus{}, err
	}
	e.mu.Lock()
	closed := e.closed
	e.mu.Unlock()
	if closed {
		return "", time.Time{}, AdminStatus{}, ErrClosed
	}

	a := e.admin
	a.mu.Lock()
	now := a.now()
	if a.passwordSet {
		if now.Before(a.cooldownUntil) {
			a.mu.Unlock()
			return "", time.Time{}, AdminStatus{}, ErrAdminCooldown
		}
		if !a.verifyPasswordLocked(currentPassword) {
			a.failedAttempts++
			if a.failedAttempts >= adminMaxAttempts {
				a.cooldownUntil = now.Add(adminCooldownDuration)
				a.failedAttempts = 0
			}
			a.mu.Unlock()
			return "", time.Time{}, AdminStatus{}, ErrAdminUnauthorized
		}
		a.failedAttempts = 0
		a.cooldownUntil = time.Time{}
	}

	salt := make([]byte, adminSaltBytes)
	if _, err := rand.Read(salt); err != nil {
		a.mu.Unlock()
		return "", time.Time{}, AdminStatus{}, err
	}
	derived := pbkdf2SHA256([]byte(newPassword), salt, adminPBKDF2Iterations, adminHashBytes)

	prevSet := a.passwordSet
	prevSalt := a.passwordSalt
	prevHash := a.passwordHash
	prevSSH := a.sshEnabled

	a.passwordSet = true
	a.passwordSalt = salt
	a.passwordHash = derived
	if disableSSH != nil {
		a.sshEnabled = !*disableSSH
	}
	if err := a.persistLocked(); err != nil {
		a.passwordSet = prevSet
		a.passwordSalt = prevSalt
		a.passwordHash = prevHash
		a.sshEnabled = prevSSH
		a.mu.Unlock()
		return "", time.Time{}, AdminStatus{}, err
	}
	a.tokens = make(map[string]adminTokenEntry)
	tok, exp, err := a.issueTokenLocked(now)
	if err != nil {
		a.mu.Unlock()
		return "", time.Time{}, AdminStatus{}, err
	}
	sshEnabled := a.sshEnabled
	hook := a.sshHook
	a.mu.Unlock()

	sshRunning := false
	if hook != nil {
		if disableSSH != nil {
			if err := hook.SetSSHEnabled(sshEnabled); err != nil {
				a.mu.Lock()
				a.sshEnabled = prevSSH
				_ = a.persistLocked()
				a.mu.Unlock()
				return tok, exp, AdminStatus{PasswordSet: true, SSHEnabled: prevSSH, SSHRunning: hook.IsSSHRunning(), AdminUnlocked: true}, err
			}
		}
		sshRunning = hook.IsSSHRunning()
	}
	return tok, exp, AdminStatus{
		PasswordSet:   true,
		SSHEnabled:    sshEnabled,
		SSHRunning:    sshRunning,
		AdminUnlocked: true,
	}, nil
}

// UnlockAdmin verifies password (with brute-force cooldown) and issues a 24h Admin Token.
func (e *Engine) UnlockAdmin(password string) (string, time.Time, error) {
	e.mu.Lock()
	closed := e.closed
	e.mu.Unlock()
	if closed {
		return "", time.Time{}, ErrClosed
	}

	a := e.admin
	a.mu.Lock()
	defer a.mu.Unlock()
	if !a.passwordSet {
		return "", time.Time{}, ErrAdminNotConfigured
	}
	now := a.now()
	if now.Before(a.cooldownUntil) {
		return "", time.Time{}, ErrAdminCooldown
	}
	if !a.verifyPasswordLocked(password) {
		a.failedAttempts++
		if a.failedAttempts >= adminMaxAttempts {
			a.cooldownUntil = now.Add(adminCooldownDuration)
			a.failedAttempts = 0
		}
		return "", time.Time{}, ErrAdminUnauthorized
	}
	a.failedAttempts = 0
	a.cooldownUntil = time.Time{}
	return a.issueTokenLocked(now)
}

// LockAdmin revokes the supplied adminToken, or all issued admin tokens if empty.
func (e *Engine) LockAdmin(adminToken string) {
	a := e.admin
	a.mu.Lock()
	defer a.mu.Unlock()
	if adminToken == "" {
		a.tokens = make(map[string]adminTokenEntry)
		return
	}
	sum := sha256.Sum256([]byte(adminToken))
	for k, entry := range a.tokens {
		if subtle.ConstantTimeCompare(entry.digest[:], sum[:]) == 1 {
			delete(a.tokens, k)
		}
	}
}

// SetSSHEnabled toggles the speaker's SSH daemon and persists the preference.
func (e *Engine) SetSSHEnabled(enabled bool) (AdminStatus, error) {
	e.mu.Lock()
	closed := e.closed
	e.mu.Unlock()
	if closed {
		return AdminStatus{}, ErrClosed
	}

	a := e.admin
	a.mu.Lock()
	hook := a.sshHook
	prevSSH := a.sshEnabled
	a.sshEnabled = enabled
	if err := a.persistLocked(); err != nil {
		a.sshEnabled = prevSSH
		a.mu.Unlock()
		return AdminStatus{}, err
	}
	passwordSet := a.passwordSet
	a.mu.Unlock()

	if hook != nil {
		if err := hook.SetSSHEnabled(enabled); err != nil {
			a.mu.Lock()
			a.sshEnabled = prevSSH
			_ = a.persistLocked()
			a.mu.Unlock()
			return AdminStatus{}, err
		}
	}
	sshRunning := false
	if hook != nil {
		sshRunning = hook.IsSSHRunning()
	}
	return AdminStatus{
		PasswordSet:   passwordSet,
		SSHEnabled:    enabled,
		SSHRunning:    sshRunning,
		AdminUnlocked: true,
	}, nil
}
