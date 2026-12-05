package pairing

import (
	"bytes"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"encoding/hex"
	"encoding/pem"
	"errors"
	"fmt"
	"regexp"
	"sort"
	"time"
)

var (
	ErrState       = errors.New("invalid persisted pairing state")
	ErrKey         = errors.New("invalid identity key material")
	ErrStore       = errors.New("invalid pairing store")
	ErrStoreLocked = fmt.Errorf("%w: store is already locked by another owner", ErrStore)
)

const (
	certificatePEM = "CERTIFICATE"
	privateKeyPEM  = "PRIVATE KEY"
	stateVersion   = 1
)

var idPattern = regexp.MustCompile(`^[a-f0-9]{16}$`)

// State is the restart-surviving part of a Manager: hashed tokens, the issue
// counter, rejected proof attempts, and any active cooldown deadline. The PIN
// is deliberately absent, so a copied store cannot pair a new client and every
// restart needs a fresh local PIN. The state holds no plaintext token either,
// only SHA-256 digests.
type State struct {
	Version       int           `json:"version"`
	DeviceID      string        `json:"device_id"`
	Issued        uint64        `json:"issued"`
	CooldownUntil *time.Time    `json:"cooldown_until,omitempty"`
	Rejected      int           `json:"rejected_proofs,omitempty"`
	Grants        []StoredGrant `json:"grants"`
}

// StoredGrant is one hashed token with the metadata needed to keep eviction
// order and expiry meaningful after a restart.
type StoredGrant struct {
	ID      string    `json:"id"`
	Name    string    `json:"name"`
	Hash    string    `json:"hash"`
	Expires time.Time `json:"expires"`
	Issued  uint64    `json:"issued"`
}

// Export returns a copy of the current, unexpired token table in issue order.
func (m *Manager) Export() State {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.expire(m.now())
	return m.exportLocked()
}

func (m *Manager) exportLocked() State {
	now := m.now()
	state := State{
		Version:  stateVersion,
		DeviceID: m.deviceID,
		Issued:   m.issued,
		Rejected: m.rejected,
		Grants:   make([]StoredGrant, 0, len(m.grants)),
	}
	if now.Before(m.blocked) {
		blocked := m.blocked.UTC()
		state.CooldownUntil = &blocked
	}
	for _, g := range m.grants {
		state.Grants = append(state.Grants, StoredGrant{
			ID:      g.id,
			Name:    g.name,
			Hash:    hex.EncodeToString(g.hash[:]),
			Expires: g.expires.UTC(),
			Issued:  g.issued,
		})
	}
	sort.Slice(state.Grants, func(i, j int) bool { return state.Grants[i].Issued < state.Grants[j].Issued })
	return state
}

// Restore replaces the token table and rate-limiter state with a validated
// State. Validation is all-or-nothing: a single malformed grant or out-of-range
// cooldown timestamp refuses the whole state and leaves the current table
// untouched. Expired grants are dropped, the PIN is not restored, and a token
// that was revoked before the export cannot come back.
func (m *Manager) Restore(state State) error {
	if state.Version != stateVersion || state.DeviceID != m.deviceID {
		return ErrState
	}
	if state.Rejected < 0 || len(state.Grants) > m.maxTokens {
		return ErrState
	}
	now := m.now()
	var blocked time.Time
	if state.CooldownUntil != nil {
		if state.CooldownUntil.IsZero() || state.CooldownUntil.After(now.Add(m.cooldown)) {
			return ErrState
		}
		if now.Before(*state.CooldownUntil) {
			blocked = state.CooldownUntil.UTC()
		}
	}
	next := make(map[string]*grant, len(state.Grants))
	issued := uint64(0)
	for _, item := range state.Grants {
		if !idPattern.MatchString(item.ID) || !hex64.MatchString(item.Hash) ||
			!pairingName.MatchString(item.Name) || item.Issued == 0 || item.Issued > state.Issued {
			return ErrState
		}
		if _, duplicate := next[item.ID]; duplicate {
			return ErrState
		}
		raw, err := hex.DecodeString(item.Hash)
		if err != nil || len(raw) != sha256.Size {
			return ErrState
		}
		if !now.Before(item.Expires) {
			continue
		}
		var digest [32]byte
		copy(digest[:], raw)
		next[item.ID] = &grant{id: item.ID, name: item.Name, hash: digest, expires: item.Expires.UTC(), issued: item.Issued}
		if item.Issued > issued {
			issued = item.Issued
		}
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	m.grants = next
	m.issued = state.Issued
	m.rejected = state.Rejected
	m.blocked = blocked
	return nil
}

// MarshalPEM encodes the certificate and its PKCS#8 private key. The result is a
// device secret: store it owner-only and never commit it.
func (i *Identity) MarshalPEM() ([]byte, error) {
	key, err := x509.MarshalPKCS8PrivateKey(i.certificate.PrivateKey)
	if err != nil {
		return nil, err
	}
	if len(i.certificate.Certificate) != 1 {
		return nil, ErrKey
	}
	out := pem.EncodeToMemory(&pem.Block{Type: certificatePEM, Bytes: i.certificate.Certificate[0]})
	out = append(out, pem.EncodeToMemory(&pem.Block{Type: privateKeyPEM, Bytes: key})...)
	return out, nil
}

// ParseIdentity rebuilds an identity from MarshalPEM output. Material whose
// certificate name, key type or key pair does not match deviceID is refused.
func ParseIdentity(deviceID string, data []byte) (*Identity, error) {
	if !devicePattern.MatchString(deviceID) {
		return nil, ErrDevice
	}
	var certificate, key []byte
	remaining := data
	for {
		var block *pem.Block
		block, remaining = pem.Decode(remaining)
		if block == nil {
			break
		}
		switch block.Type {
		case certificatePEM:
			if certificate != nil {
				return nil, ErrKey
			}
			certificate = block.Bytes
		case privateKeyPEM:
			if key != nil {
				return nil, ErrKey
			}
			key = block.Bytes
		default:
			return nil, ErrKey
		}
	}
	if len(bytes.TrimSpace(remaining)) != 0 || certificate == nil || key == nil {
		return nil, ErrKey
	}
	leaf, err := x509.ParseCertificate(certificate)
	if err != nil {
		return nil, ErrKey
	}
	parsed, err := x509.ParsePKCS8PrivateKey(key)
	if err != nil {
		return nil, ErrKey
	}
	private, ok := parsed.(*ecdsa.PrivateKey)
	if !ok || private.Curve != elliptic.P256() {
		return nil, ErrKey
	}
	if !private.PublicKey.Equal(leaf.PublicKey) {
		return nil, ErrKey
	}
	if leaf.Subject.CommonName != "lithe-"+deviceID || len(leaf.DNSNames) == 0 || leaf.DNSNames[0] != deviceID+".local" {
		return nil, ErrDevice
	}
	sum := sha256.Sum256(certificate)
	return &Identity{
		deviceID:    deviceID,
		certificate: tls.Certificate{Certificate: [][]byte{certificate}, PrivateKey: private, Leaf: leaf},
		leaf:        leaf,
		fingerprint: hex.EncodeToString(sum[:]),
	}, nil
}
