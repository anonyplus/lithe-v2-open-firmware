package control

import (
	"errors"
	"regexp"
	"strings"
	"sync"
)

// MaxAnnouncementAssetBytes bounds one notification's audio. It matches the
// announcement producer's own limit so the API rejects oversized uploads before
// they reach the PCM path.
const MaxAnnouncementAssetBytes = 2 << 20

var (
	ErrAnnouncementUnavailable = errors.New("announcement audio is unavailable on this device")
	ErrAnnouncementAsset       = errors.New("invalid announcement audio or token")
	announcementToken          = regexp.MustCompile(`^[a-z0-9_-]{1,64}$`)
)

// AnnouncementAssetSink stores validated notification audio under an opaque
// token. The playback producer implements it; the API never chooses the audio
// that a session plays, it only registers the bytes the control plane resolved.
type AnnouncementAssetSink interface {
	PutAsset(token string, wav []byte) error
	HasAsset(token string) bool
}

// SetAnnouncementAssets binds the sink that receives notification audio. Passing
// nil disables the route rather than silently accepting audio nowhere.
func (e *Engine) SetAnnouncementAssets(sink AnnouncementAssetSink) {
	e.mu.Lock()
	e.announcementAssets = sink
	e.mu.Unlock()
}

// PutAnnouncementAsset validates and forwards one notification asset.
func (e *Engine) PutAnnouncementAsset(token string, data []byte) error {
	clean := strings.ToLower(strings.TrimSpace(token))
	if !announcementToken.MatchString(clean) {
		return ErrAnnouncementAsset
	}
	if len(data) == 0 || len(data) > MaxAnnouncementAssetBytes {
		return ErrAnnouncementAsset
	}
	e.mu.Lock()
	if e.closed {
		e.mu.Unlock()
		return ErrClosed
	}
	sink := e.announcementAssets
	e.mu.Unlock()
	if sink == nil {
		return ErrAnnouncementUnavailable
	}
	return sink.PutAsset(clean, data)
}

// simulatedAssets is the bounded in-memory sink used by the simulated backend so
// the asset route is exercised without pretending hardware output exists.
type simulatedAssets struct {
	mu     sync.Mutex
	tokens map[string]int
}

func newSimulatedAssets() *simulatedAssets {
	return &simulatedAssets{tokens: map[string]int{}}
}

func (s *simulatedAssets) PutAsset(token string, wav []byte) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.tokens) >= 16 {
		if _, exists := s.tokens[token]; !exists {
			return ErrAnnouncementAsset
		}
	}
	s.tokens[token] = len(wav)
	return nil
}

func (s *simulatedAssets) HasAsset(token string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	_, ok := s.tokens[token]
	return ok
}

// announcementTokenFromSession extracts the asset token from the session id the
// control plane issues for a notification ("notify-<token>-<priority>").
func announcementTokenFromSession(sessionID string) (string, bool) {
	lower := strings.ToLower(sessionID)
	const prefix = "notify-"
	if !strings.HasPrefix(lower, prefix) {
		return "", false
	}
	rest := lower[len(prefix):]
	cut := strings.LastIndexByte(rest, '-')
	if cut <= 0 {
		return "", false
	}
	return rest[:cut], true
}

// HasAnnouncementAsset reports whether the session's audio is registered. It lets
// a select fail with a clear rejection instead of an unknown-output outcome.
func (e *Engine) HasAnnouncementAsset(sessionID string) (bool, bool) {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.announcementAssetLocked(sessionID)
}

func (e *Engine) announcementAssetLocked(sessionID string) (bool, bool) {
	token, ok := announcementTokenFromSession(sessionID)
	if !ok {
		return true, false // legacy or built-in session id: nothing to check here
	}
	sink := e.announcementAssets
	if sink == nil {
		return false, true
	}
	return sink.HasAsset(token), true
}
