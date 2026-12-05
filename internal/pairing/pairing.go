package pairing

import (
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"maps"
	"regexp"
	"strings"
	"sync"
	"time"
)

var (
	ErrNoPIN     = errors.New("no pairing PIN has been set")
	ErrRequest   = errors.New("invalid pairing request")
	ErrChallenge = errors.New("unknown, used or expired pairing challenge")
	ErrProof     = errors.New("pairing proof rejected")
	ErrCooldown  = errors.New("pairing is in cooldown after repeated failures")
	ErrBusy      = errors.New("too many pending pairing challenges")
	ErrToken     = errors.New("unknown, revoked or expired token")
)

const (
	proofPrefix      = ProofFormat
	challengeBytes   = 16
	tokenBytes       = 32
	defaultChallenge = 120 * time.Second
	defaultToken     = 7 * 24 * time.Hour
	defaultSessions  = 4
	defaultAttempts  = 5
	defaultCooldown  = time.Minute
	defaultMaxTokens = 32
)

// ProofFormat identifies the pairing transcript version. A client that builds a
// proof itself must use exactly this prefix; the device rejects anything else.
const ProofFormat = "lithe-pair-v1"

var (
	pinPattern  = regexp.MustCompile(`^[0-9]{8}$`)
	hex32       = regexp.MustCompile(`^[a-f0-9]{32}$`)
	hex64       = regexp.MustCompile(`^[a-f0-9]{64}$`)
	pairingName = regexp.MustCompile(`^[A-Za-z0-9 ._-]{1,32}$`)
)

// Config is supplied by trusted server code. Zero fields take documented
// defaults; no field is accepted from an unauthenticated request.
type Config struct {
	DeviceID     string
	Now          func() time.Time
	Random       io.Reader
	ChallengeTTL time.Duration
	TokenTTL     time.Duration
	MaxSessions  int
	MaxAttempts  int
	Cooldown     time.Duration
	MaxTokens    int
}

type challenge struct {
	id       string
	server   string
	expires  time.Time
	attempts int
}

type grant struct {
	id      string
	name    string
	hash    [32]byte
	expires time.Time
	issued  uint64
}

// Token is returned exactly once, on successful pairing.
type Token struct {
	Value     string    `json:"value"`
	ID        string    `json:"id"`
	Name      string    `json:"name"`
	ExpiresAt time.Time `json:"expires_at"`
}

// Grant is what a verified bearer token resolves to. It never contains the token.
type Grant struct {
	ID        string    `json:"id"`
	Name      string    `json:"name"`
	ExpiresAt time.Time `json:"expires_at"`
}

// Challenge is the public half of a pairing attempt.
type Challenge struct {
	ID          string    `json:"session_id"`
	ServerNonce string    `json:"server_nonce"`
	ExpiresAt   time.Time `json:"expires_at"`
}

// Snapshot is safe to log: counters and timestamps only, never a PIN, nonce,
// proof or token.
type Snapshot struct {
	Pending      int        `json:"pending_challenges"`
	Tokens       int        `json:"tokens"`
	PINSet       bool       `json:"pin_set"`
	CooldownTill *time.Time `json:"cooldown_until,omitempty"`
	Attempts     int        `json:"rejected_proofs"`
	Paired       int        `json:"paired_tokens"`
}

type Manager struct {
	mu           sync.Mutex
	deviceID     string
	now          func() time.Time
	random       io.Reader
	challengeTTL time.Duration
	tokenTTL     time.Duration
	maxSessions  int
	maxAttempts  int
	cooldown     time.Duration
	maxTokens    int
	pin          string
	challenges   map[string]*challenge
	grants       map[string]*grant
	blocked      time.Time
	rejected     int
	paired       int
	issued       uint64
}

// New validates the configuration and returns an empty manager. No PIN exists
// until RotatePIN or SetPIN is called; Begin fails closed until then.
func New(config Config) (*Manager, error) {
	if !devicePattern.MatchString(config.DeviceID) {
		return nil, ErrDevice
	}
	if config.Now == nil {
		config.Now = func() time.Time { return time.Now().UTC() }
	}
	if config.Random == nil {
		config.Random = rand.Reader
	}
	if config.ChallengeTTL == 0 {
		config.ChallengeTTL = defaultChallenge
	}
	if config.TokenTTL == 0 {
		config.TokenTTL = defaultToken
	}
	if config.MaxSessions == 0 {
		config.MaxSessions = defaultSessions
	}
	if config.MaxAttempts == 0 {
		config.MaxAttempts = defaultAttempts
	}
	if config.Cooldown == 0 {
		config.Cooldown = defaultCooldown
	}
	if config.MaxTokens == 0 {
		config.MaxTokens = defaultMaxTokens
	}
	if config.ChallengeTTL < time.Second || config.ChallengeTTL > 5*time.Minute ||
		config.TokenTTL < time.Minute || config.TokenTTL > 10*365*24*time.Hour ||
		config.MaxSessions < 1 || config.MaxSessions > 8 ||
		config.MaxAttempts < 1 || config.MaxAttempts > 20 ||
		config.Cooldown < time.Second || config.Cooldown > 10*time.Minute ||
		config.MaxTokens < 1 || config.MaxTokens > 64 {
		return nil, ErrConfig
	}
	return &Manager{
		deviceID:     config.DeviceID,
		now:          config.Now,
		random:       config.Random,
		challengeTTL: config.ChallengeTTL,
		tokenTTL:     config.TokenTTL,
		maxSessions:  config.MaxSessions,
		maxAttempts:  config.MaxAttempts,
		cooldown:     config.Cooldown,
		maxTokens:    config.MaxTokens,
		challenges:   map[string]*challenge{},
		grants:       map[string]*grant{},
	}, nil
}

// DeviceID is the identifier every proof transcript is bound to.
func (m *Manager) DeviceID() string { return m.deviceID }

// SetPIN installs a locally displayed eight-digit PIN. Only the PIN value is
// kept in memory; it is never included in a snapshot and never logged.
// Active cooldown windows are preserved so a restart or PIN rotation cannot
// bypass rate limiting after repeated failed attempts.
func (m *Manager) SetPIN(pin string) error {
	if !pinPattern.MatchString(pin) {
		return ErrRequest
	}
	m.mu.Lock()
	m.pin = pin
	m.challenges = map[string]*challenge{}
	m.mu.Unlock()
	return nil
}

// RotatePIN generates a new local PIN and returns it for display.
func (m *Manager) RotatePIN() (string, error) {
	var pin [8]byte
	for i := range pin {
		for {
			var b [1]byte
			if _, err := io.ReadFull(m.random, b[:]); err != nil {
				return "", err
			}
			// Reject the top six values so every digit is uniform.
			if b[0] < 250 {
				pin[i] = '0' + b[0]%10
				break
			}
		}
	}
	value := string(pin[:])
	return value, m.SetPIN(value)
}

// Proof is the client half of the pairing transcript. Both sides call this so a
// protocol change cannot drift. All fields are fixed-length or validated, and
// the separator prevents field-shifting ambiguities.
func Proof(pin, deviceID, sessionID, serverNonce, clientNonce string) (string, error) {
	if !pinPattern.MatchString(pin) || !devicePattern.MatchString(deviceID) || !hex32.MatchString(sessionID) ||
		!hex32.MatchString(serverNonce) || !hex32.MatchString(clientNonce) {
		return "", ErrRequest
	}
	mac := hmac.New(sha256.New, []byte(pin))
	_, _ = fmt.Fprintf(mac, "%s|%s|%s|%s|%s", proofPrefix, deviceID, sessionID, serverNonce, clientNonce)
	return hex.EncodeToString(mac.Sum(nil)), nil
}

// Begin opens one short-lived challenge. Repeated calls are bounded so a client
// cannot exhaust memory with pending sessions.
func (m *Manager) Begin() (Challenge, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	now := m.now()
	m.expire(now)
	if m.pin == "" {
		return Challenge{}, ErrNoPIN
	}
	if now.Before(m.blocked) {
		return Challenge{}, ErrCooldown
	}
	if len(m.challenges) >= m.maxSessions {
		return Challenge{}, ErrBusy
	}
	id, err := m.secret(challengeBytes)
	if err != nil {
		return Challenge{}, err
	}
	server, err := m.secret(challengeBytes)
	if err != nil {
		return Challenge{}, err
	}
	c := &challenge{id: id, server: server, expires: now.Add(m.challengeTTL)}
	m.challenges[id] = c
	return Challenge{ID: id, ServerNonce: server, ExpiresAt: c.expires.UTC()}, nil
}

// Complete verifies a client proof and issues a token on success. A challenge is
// single-use: success and exhausted failures both remove it.
func (m *Manager) Complete(sessionID, clientNonce, proof, name string) (Token, error) {
	return m.CompleteAndSave(sessionID, clientNonce, proof, name, nil)
}

// CompleteAndSave commits the token table before making the grant visible.
// save, if supplied, runs under the manager lock and must not call the manager.
func (m *Manager) CompleteAndSave(sessionID, clientNonce, proof, name string, save func(State) error) (Token, error) {
	if !hex32.MatchString(sessionID) || !hex32.MatchString(clientNonce) || !hex64.MatchString(proof) || !pairingName.MatchString(name) {
		return Token{}, ErrRequest
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	now := m.now()
	m.expire(now)
	if now.Before(m.blocked) {
		return Token{}, ErrCooldown
	}
	if m.pin == "" {
		return Token{}, ErrNoPIN
	}
	c, ok := m.challenges[sessionID]
	if !ok {
		return Token{}, ErrChallenge
	}
	expected, err := Proof(m.pin, m.deviceID, c.id, c.server, clientNonce)
	if err != nil {
		return Token{}, ErrRequest
	}
	if subtle.ConstantTimeCompare([]byte(expected), []byte(proof)) != 1 {
		c.attempts++
		m.rejected++
		if c.attempts >= m.maxAttempts {
			delete(m.challenges, c.id)
			m.blocked = now.Add(m.cooldown)
		}
		if save != nil {
			_ = save(m.exportLocked())
		}
		return Token{}, ErrProof
	}
	delete(m.challenges, c.id)
	return m.issueTokenLocked(name, now, save)
}

// ValidPairingName reports whether name obeys client label rules.
func ValidPairingName(name string) bool {
	return pairingName.MatchString(name)
}

// IssueDirectTokenAndSave issues a bearer token after an alternative trusted
// authentication flow (such as the Household Admin Password) has succeeded.
func (m *Manager) IssueDirectTokenAndSave(name string, save func(State) error) (Token, error) {
	if !pairingName.MatchString(name) {
		return Token{}, ErrRequest
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	now := m.now()
	m.expire(now)
	return m.issueTokenLocked(name, now, save)
}

func (m *Manager) issueTokenLocked(name string, now time.Time, save func(State) error) (Token, error) {
	value, err := m.secret(tokenBytes)
	if err != nil {
		return Token{}, err
	}
	id, err := m.secret(8)
	if err != nil {
		return Token{}, err
	}
	sum := sha256.Sum256([]byte(value))
	var prior map[string]*grant
	if save != nil {
		prior = maps.Clone(m.grants)
	}
	if len(m.grants) >= m.maxTokens {
		m.evictOldest()
	}
	m.issued++
	m.grants[id] = &grant{id: id, name: name, hash: sum, expires: now.Add(m.tokenTTL), issued: m.issued}
	if save != nil {
		if err := save(m.exportLocked()); err != nil {
			m.grants = prior
			m.issued--
			return Token{}, err
		}
	}
	m.paired++
	return Token{Value: value, ID: id, Name: name, ExpiresAt: m.grants[id].expires.UTC()}, nil
}

// Authenticate resolves a presented bearer token. Stored tokens are hashed, so a
// snapshot cannot be turned back into a credential.
func (m *Manager) Authenticate(value string) (Grant, error) {
	if len(value) != 64 || !hex64.MatchString(value) {
		return Grant{}, ErrToken
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	now := m.now()
	m.expire(now)
	sum := sha256.Sum256([]byte(value))
	for id, g := range m.grants {
		if subtle.ConstantTimeCompare(g.hash[:], sum[:]) == 1 {
			return Grant{ID: id, Name: g.name, ExpiresAt: g.expires.UTC()}, nil
		}
	}
	return Grant{}, ErrToken
}

// Revoke removes one token by its identifier. Unknown identifiers are reported
// as false rather than as an error, so revocation is idempotent.
func (m *Manager) Revoke(id string) bool {
	removed, _ := m.RevokeAndSave(id, nil)
	return removed
}

// RevokeAndSave removes a grant only if the new table can be committed.
// save, if supplied, runs under the manager lock and must not call the manager.
func (m *Manager) RevokeAndSave(id string, save func(State) error) (bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	id = strings.ToLower(id)
	prior, ok := m.grants[id]
	if !ok {
		return false, nil
	}
	delete(m.grants, id)
	if save != nil {
		if err := save(m.exportLocked()); err != nil {
			m.grants[id] = prior
			return false, err
		}
	}
	return true, nil
}

// Snapshot reports counts only.
func (m *Manager) Snapshot() Snapshot {
	m.mu.Lock()
	defer m.mu.Unlock()
	now := m.now()
	m.expire(now)
	s := Snapshot{Pending: len(m.challenges), Tokens: len(m.grants), PINSet: m.pin != "", Attempts: m.rejected, Paired: m.paired}
	if now.Before(m.blocked) {
		blocked := m.blocked.UTC()
		s.CooldownTill = &blocked
	}
	return s
}

func (m *Manager) secret(bytes int) (string, error) {
	b := make([]byte, bytes)
	if _, err := io.ReadFull(m.random, b); err != nil {
		return "", err
	}
	return hex.EncodeToString(b), nil
}

func (m *Manager) expire(now time.Time) {
	for id, c := range m.challenges {
		if !now.Before(c.expires) {
			delete(m.challenges, id)
		}
	}
	for id, g := range m.grants {
		if !now.Before(g.expires) {
			delete(m.grants, id)
		}
	}
}

func (m *Manager) evictOldest() {
	var oldest string
	var issued uint64
	for id, g := range m.grants {
		// Tokens can share an expiry to the second, so eviction follows issue
		// order rather than a timestamp tie.
		if oldest == "" || g.issued < issued {
			oldest, issued = id, g.issued
		}
	}
	if oldest != "" {
		delete(m.grants, oldest)
	}
}
