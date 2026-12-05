package control

import (
	"context"
	"errors"
	"strings"
	"time"

	"speakerplatform/internal/source"
)

var ErrSourceUnavailable = errors.New("source control unavailable: no receiver adapter")

type SourceOperation string

const (
	SelectSource    SourceOperation = "select"
	ReleaseSource   SourceOperation = "release"
	ReconcileSource SourceOperation = "reconcile"
)

// SourceRequest has no client-supplied owner, priority or trusted flag. The
// development admission path assigns a fixed authenticated local principal.
type SourceRequest struct {
	ID        string
	Operation SourceOperation
	Source    source.Source
	SessionID string
	Takeover  bool
	Lease     source.Ticket
	Timeout   time.Duration
}

type SourceCommand struct {
	ID         string           `json:"id"`
	Operation  SourceOperation  `json:"operation"`
	Source     source.Source    `json:"source,omitempty"`
	SessionID  string           `json:"session_id,omitempty"`
	Takeover   bool             `json:"takeover"`
	Lease      *source.Ticket   `json:"lease,omitempty"`
	Status     string           `json:"status"`
	Evidence   string           `json:"evidence"`
	Error      string           `json:"error,omitempty"`
	AcceptedAt time.Time        `json:"accepted_at"`
	ExpiresAt  time.Time        `json:"expires_at"`
	FinishedAt *time.Time       `json:"finished_at,omitempty"`
	Policy     *source.Snapshot `json:"policy,omitempty"`
	request    SourceRequest
	deadline   time.Time
}

func (c SourceCommand) clone() SourceCommand {
	if c.Lease != nil {
		v := *c.Lease
		c.Lease = &v
	}
	if c.FinishedAt != nil {
		v := *c.FinishedAt
		c.FinishedAt = &v
	}
	if c.Policy != nil {
		v := c.Policy.Clone()
		c.Policy = &v
	}
	return c
}

type SourceCapability struct {
	Available bool            `json:"available"`
	Mode      string          `json:"mode"`
	Reason    string          `json:"reason"`
	Sources   []source.Source `json:"sources"`
}

func (e *Engine) SourceCapability() SourceCapability {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.sourceRunner == nil {
		return SourceCapability{Mode: "unavailable", Reason: "no_receiver_adapter", Sources: []source.Source{}}
	}
	return SourceCapability{Available: !e.closed, Mode: "simulated", Reason: "simulated_only", Sources: []source.Source{source.AirPlay, source.Cast, source.Spotify, source.Bluetooth, source.AUX, source.Announcement}}
}

func validateSourceRequest(r SourceRequest) error {
	if !validID.MatchString(r.ID) || r.Timeout < 50*time.Millisecond || r.Timeout > 15*time.Second {
		return errors.New("id or source timeout is invalid")
	}
	switch r.Operation {
	case SelectSource:
		if !validID.MatchString(r.SessionID) || r.Lease != (source.Ticket{}) {
			return errors.New("select requires a session_id and no lease")
		}
		switch r.Source {
		case source.AirPlay, source.Cast, source.Spotify, source.Bluetooth, source.AUX, source.Announcement:
		default:
			return errors.New("unsupported source")
		}
	case ReleaseSource:
		if !validID.MatchString(r.Lease.BootID) || r.Lease.Sequence == 0 || r.Source != "" || r.SessionID != "" || r.Takeover {
			return errors.New("release requires only the current lease")
		}
	case ReconcileSource:
		if r.Source != "" || r.SessionID != "" || r.Takeover || r.Lease != (source.Ticket{}) {
			return errors.New("reconcile accepts no source, session, takeover or lease")
		}
	default:
		return errors.New("unsupported source operation")
	}
	return nil
}

func (e *Engine) SubmitSource(r SourceRequest) (SourceCommand, bool, error) {
	if err := validateSourceRequest(r); err != nil {
		return SourceCommand{}, false, err
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.closed {
		return SourceCommand{}, false, ErrClosed
	}
	if _, exists := e.commands[r.ID]; exists {
		return SourceCommand{}, false, ErrConflict
	}
	if old, exists := e.sourceCommands[r.ID]; exists {
		// Expiry is fixed by the first acceptance; retry cannot extend it.
		oldRequest, newRequest := old.request, r
		oldRequest.Timeout, newRequest.Timeout = 0, 0
		if oldRequest != newRequest {
			return SourceCommand{}, false, ErrConflict
		}
		return old.clone(), true, nil
	}
	if e.sourceRunner == nil {
		return SourceCommand{}, false, ErrSourceUnavailable
	}
	if len(e.queue) == cap(e.queue) {
		return SourceCommand{}, false, ErrBusy
	}
	if len(e.sourceCommands) >= 128 {
		removed := false
		for i, id := range e.sourceOrder {
			if terminal(e.sourceCommands[id].Status) {
				delete(e.sourceCommands, id)
				e.sourceOrder = append(e.sourceOrder[:i], e.sourceOrder[i+1:]...)
				removed = true
				break
			}
		}
		if !removed {
			return SourceCommand{}, false, ErrBusy
		}
	}
	now := time.Now()
	c := SourceCommand{ID: r.ID, Operation: r.Operation, Source: r.Source, SessionID: r.SessionID, Takeover: r.Takeover, Status: "accepted", Evidence: "simulated_only", AcceptedAt: now.UTC(), ExpiresAt: now.Add(r.Timeout).UTC(), request: r, deadline: now.Add(r.Timeout)}
	if r.Operation == ReleaseSource {
		lease := r.Lease
		c.Lease = &lease
	}
	e.sourceCommands[r.ID] = c
	e.sourceOrder = append(e.sourceOrder, r.ID)
	e.queue <- r.ID
	e.emitSourceCommandLocked(c)
	return c.clone(), false, nil
}

func (e *Engine) SourceCommand(id string) (SourceCommand, bool) {
	e.mu.Lock()
	defer e.mu.Unlock()
	c, ok := e.sourceCommands[id]
	return c.clone(), ok
}

func (e *Engine) emitSourceCommandLocked(c SourceCommand) {
	copy := c.clone()
	e.emitEventLocked("source_command", nil, &copy)
}

func (e *Engine) finishSourceLocked(c SourceCommand, status, message string, policy *source.Snapshot) {
	now := time.Now().UTC()
	c.Status = status
	c.Error = message
	c.FinishedAt = &now
	if policy != nil {
		copy := policy.Clone()
		c.Policy = &copy
	}
	e.sourceCommands[c.ID] = c
	e.emitSourceCommandLocked(c)
}

func (e *Engine) onSourceChange(policy source.Snapshot) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.closed || e.sourceRunner == nil || policy.Revision <= e.sourceSnapshot.Revision {
		return
	}
	e.sourceSnapshot = policy.Clone()
	if policy.OutputKnown {
		e.sourceReported = "none"
		if policy.Active != nil {
			e.sourceReported = string(policy.Active.Session.Source)
		}
		e.sourceFresh = true
		e.sourceObservedAt = time.Now().UTC()
		e.sourceProvenance = "simulated_output_ownership"
	} else {
		e.sourceFresh = false
	}
	e.emitEventLocked("source", nil, nil)
}

// ReceiverOwnerLost is the adapter-facing lifecycle entry, fenced by the exact
// current lease. It is not an HTTP callback or a substitute for output release.
func (e *Engine) ReceiverOwnerLost(lease source.Ticket) error {
	e.mu.Lock()
	if e.closed {
		e.mu.Unlock()
		return ErrClosed
	}
	runner := e.sourceRunner
	e.mu.Unlock()
	if runner == nil {
		return ErrSourceUnavailable
	}
	return runner.OwnerLost(lease)
}

func (e *Engine) runSource(id string) {
	e.mu.Lock()
	c := e.sourceCommands[id]
	if e.closed {
		e.mu.Unlock()
		return
	}
	if !time.Now().Before(c.deadline) {
		e.finishSourceLocked(c, "expired_before_dispatch", "deadline elapsed before source dispatch", nil)
		e.mu.Unlock()
		return
	}
	if c.Operation == SelectSource {
		if err := e.checkAdmissionLocked(c.Source); err != nil {
			e.finishSourceLocked(c, "failed", err.Error(), nil)
			e.mu.Unlock()
			return
		}
		if c.Source == source.Announcement {
			if ok, checked := e.announcementAssetLocked(c.SessionID); checked && !ok {
				e.finishSourceLocked(c, "failed", "announcement audio is not registered for this session", nil)
				e.mu.Unlock()
				return
			}
		}
	}
	c.Status = "running"
	e.sourceCommands[id] = c
	e.emitSourceCommandLocked(c)
	e.mu.Unlock()
	ctx, cancel := context.WithDeadline(e.ctx, c.deadline)
	defer cancel()
	var policy source.Snapshot
	var err error
	switch c.Operation {
	case ReconcileSource:
		policy, err = e.sourceRunner.Reconcile(ctx, c.deadline)
	case SelectSource:
		// Bearer authentication currently admits one development principal.
		// Announcements acquire higher priority than casual user playback, and
		// emergency sirens acquire EmergencyPriority so they preempt chimes.
		prio := source.User
		if c.Source == source.Announcement {
			prio = source.AnnouncementPriority
			if strings.HasPrefix(c.SessionID, "ptt-") || strings.HasPrefix(c.SessionID, "phone-ptt-") {
				prio = source.PhonePTTPriority
			} else if isEmergencyAnnouncementSession(c.SessionID) {
				prio = source.EmergencyPriority
			}
		}
		session := source.Session{Source: c.Source, ID: c.SessionID, Owner: "development-client", Priority: prio, Trusted: true}
		policy, err = e.sourceRunner.Select(ctx, session, c.Takeover, c.deadline)
	case ReleaseSource:
		policy, err = e.sourceRunner.Release(ctx, *c.Lease, c.deadline)
	}
	status, message := "confirmed", "modeled source lifecycle completed; simulated only"
	if policy.Outcome == "outcome_unknown" && (err == nil || source.MayHaveEffect(err)) {
		status, message = "outcome_unknown", "source operation or output ownership is uncertain"
	} else if err != nil || policy.Outcome != "completed" {
		status, message = "failed", "source request was rejected or not applied"
		if errors.Is(err, source.ErrBusy) {
			message = "source or executor is busy"
		}
		if errors.Is(err, source.ErrPriority) {
			message = "higher-priority source owns output"
		}
		if errors.Is(err, source.ErrUnobserved) {
			message = "output ownership must be reconciled first"
		}
		if errors.Is(err, source.ErrStale) {
			message = "lease no longer belongs to the current source"
		}
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	e.finishSourceLocked(c, status, message, &policy)
}

func isEmergencyAnnouncementSession(sessionID string) bool {
	lower := strings.ToLower(strings.TrimSpace(sessionID))
	return lower == "siren" ||
		strings.HasPrefix(lower, "siren-") ||
		(strings.HasPrefix(lower, "notify-") && strings.HasSuffix(lower, "-1"))
}
