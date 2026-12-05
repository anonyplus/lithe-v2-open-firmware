package receiver

import (
	"errors"
	"sort"
	"sync"

	"speakerplatform/internal/source"
)

var ErrRegistration = errors.New("receiver capability registration rejected")

// Capabilities describe a pinned build, with measured evidence kept separate
// from compiled features. A process ready flag is never a playback/PCM claim.
type Capabilities struct {
	ID                     string        `json:"id"`
	Source                 source.Source `json:"source"`
	Role                   string        `json:"role"`
	Version                string        `json:"version"`
	ExecutableSHA256       string        `json:"executable_sha256"`
	CompiledFeatures       []string      `json:"compiled_features"`
	Outputs                []string      `json:"outputs"`
	SharedMemoryVersion    uint16        `json:"shared_memory_version"`
	PauseVerified          bool          `json:"pause_verified"`
	ResumeVerified         bool          `json:"resume_verified"`
	PlaybackVerified       bool          `json:"playback_verified"`
	PhysicalOutputVerified bool          `json:"physical_output_verified"`
	Scope                  string        `json:"scope"`
}

func (c Capabilities) clone() Capabilities {
	c.CompiledFeatures = append([]string{}, c.CompiledFeatures...)
	c.Outputs = append([]string{}, c.Outputs...)
	return c
}

type Entry struct {
	Capabilities Capabilities `json:"capabilities"`
	Process      Snapshot     `json:"process"`
}
type Registry struct {
	mu      sync.Mutex
	entries map[string]Entry
}

func NewRegistry() *Registry { return &Registry{entries: map[string]Entry{}} }

func (r *Registry) Register(c Capabilities, s *Supervisor) error {
	if s == nil || !namePattern.MatchString(c.ID) || c.ID != s.spec.ID || len(c.Version) == 0 || len(c.Version) > 1024 || len(c.CompiledFeatures) > 32 || len(c.Outputs) > 16 || c.Scope != "lab_candidate" || (c.Role != "receiver" && c.Role != "timing") {
		return ErrRegistration
	}
	pinned := c.ExecutableSHA256 == s.spec.SHA256
	for _, asset := range s.spec.Assets {
		if c.ExecutableSHA256 == asset.SHA256 {
			pinned = true
		}
	}
	if !pinned {
		return ErrRegistration
	}
	switch c.Source {
	case source.AirPlay, source.Cast, source.Spotify, source.Bluetooth, source.AUX, source.Announcement:
	default:
		return ErrRegistration
	}
	for _, list := range [][]string{c.CompiledFeatures, c.Outputs} {
		for _, name := range list {
			if !namePattern.MatchString(name) {
				return ErrRegistration
			}
		}
	}
	if (c.PauseVerified || c.ResumeVerified || c.PhysicalOutputVerified) && !c.PlaybackVerified {
		return ErrRegistration
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if len(r.entries) >= 16 {
		return ErrRegistration
	}
	if _, exists := r.entries[c.ID]; exists {
		return ErrRegistration
	}
	r.entries[c.ID] = Entry{Capabilities: c.clone(), Process: s.Snapshot()}
	return nil
}

// Observe admits only this registered supervisor instance and increasing
// revisions/generations. Delayed exit events cannot clear a replacement.
func (r *Registry) Observe(snapshot Snapshot) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	entry, exists := r.entries[snapshot.Token.ID]
	if !exists || snapshot.Token.Instance != entry.Process.Token.Instance || snapshot.Token.Generation < entry.Process.Token.Generation || snapshot.Revision <= entry.Process.Revision {
		return ErrStale
	}
	entry.Process = snapshot.clone()
	r.entries[snapshot.Token.ID] = entry
	return nil
}

func (r *Registry) Snapshot() []Entry {
	r.mu.Lock()
	defer r.mu.Unlock()
	keys := make([]string, 0, len(r.entries))
	for id := range r.entries {
		keys = append(keys, id)
	}
	sort.Strings(keys)
	entries := make([]Entry, 0, len(keys))
	for _, id := range keys {
		e := r.entries[id]
		e.Capabilities = e.Capabilities.clone()
		e.Process = e.Process.clone()
		entries = append(entries, e)
	}
	return entries
}
