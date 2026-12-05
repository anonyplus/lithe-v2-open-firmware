// Package source implements the source/output ownership lifecycle. It performs
// no I/O. An adapter must prove the effects it reports; local tickets alone do
// not prove native receiver, PCM or hardware ownership.
package source

import (
	"errors"
	"math"
	"regexp"
	"sync"
	"time"
)

type Source string

const (
	AirPlay      Source = "airplay"
	Cast         Source = "cast"
	Spotify      Source = "spotify"
	Bluetooth    Source = "bluetooth"
	AUX          Source = "aux"
	Announcement Source = "announcement"
)

type Priority uint8

const (
	User                 Priority = 1
	PhonePTTPriority     Priority = 2
	Automation           Priority = 3
	AnnouncementPriority Priority = 4
	DedicatedMicPriority Priority = 4
	EmergencyPriority    Priority = 5
)

var (
	ErrInput         = errors.New("invalid source request")
	ErrBusy          = errors.New("a source or transition already owns output")
	ErrUnobserved    = errors.New("output ownership must be reconciled first")
	ErrPriority      = errors.New("request cannot displace a higher-priority owner")
	ErrStale         = errors.New("callback or lease does not belong to the current operation")
	ErrExpired       = errors.New("source operation deadline elapsed")
	ErrNotDispatched = errors.New("operation was not marked dispatched")
	ErrEvidence      = errors.New("adapter result does not prove the expected effect")
	ErrClock         = errors.New("monotonic time moved backwards")
	ErrExhausted     = errors.New("local ticket space exhausted")
)

var identifier = regexp.MustCompile(`^[A-Za-z0-9_-]{1,64}$`)

// Session identity belongs to one cooperating, authenticated principal. Trusted
// must be set by the future authenticated admission layer, never from raw JSON.
// This package does not authenticate users or identify native Cast/Spotify users.
type Session struct {
	Source   Source   `json:"source"`
	ID       string   `json:"id"`
	Owner    string   `json:"owner"`
	Priority Priority `json:"priority"`
	Trusted  bool     `json:"-"`
}

func (s Session) valid() bool {
	if !s.Trusted || !identifier.MatchString(s.ID) || !identifier.MatchString(s.Owner) {
		return false
	}
	switch s.Source {
	case AirPlay, Cast, Spotify, Bluetooth, AUX, Announcement:
	default:
		return false
	}
	return s.Priority >= User &&
		s.Priority <= EmergencyPriority &&
		((s.Priority != PhonePTTPriority && s.Priority != AnnouncementPriority && s.Priority != EmergencyPriority) || s.Source == Announcement)
}

// Ticket fences callbacks within a boot. The actor must not reuse its boot ID.
type Ticket struct {
	BootID   string `json:"boot_id"`
	Sequence uint64 `json:"sequence"`
}

type Lease struct {
	Ticket  Ticket  `json:"ticket"`
	Session Session `json:"session"`
}

type Operation string

const (
	VerifyIdle Operation = "verify_idle"
	Start      Operation = "start"
	Stop       Operation = "stop"
)

type Action struct {
	Ticket    Ticket    `json:"ticket"`
	Operation Operation `json:"operation"`
	Session   Session   `json:"session"`
	Lease     Ticket    `json:"lease"`
	IssuedAt  time.Time `json:"issued_at"`
	Deadline  time.Time `json:"deadline"`
}

type Effect string

const (
	IdleVerified     Effect = "idle_verified"
	StartedVerified  Effect = "started_verified"
	ReleasedVerified Effect = "released_verified"
	NotApplied       Effect = "not_applied"
	EffectUnknown    Effect = "outcome_unknown"
)

// Reply is a typed adapter assertion, not an unauthenticated receiver message.
// ReleasedVerified requires actual exclusive output release. A process exit,
// disconnect notification or uncorrelated semaphore post is not sufficient.
type Reply struct {
	Effect     Effect
	ObservedAt time.Time
}

type Snapshot struct {
	Revision    uint64   `json:"revision"`
	Phase       string   `json:"phase"`
	OutputKnown bool     `json:"output_known"`
	Active      *Lease   `json:"active"`
	Requested   *Session `json:"requested"`
	Pending     *Action  `json:"pending"`
	Attempted   bool     `json:"attempted"`
	Outcome     string   `json:"outcome"`
}

// Coordinator retains one active lease, one desired session and one pending
// operation. It has no queue, receiver handles, resume tokens or unbounded log.
// It begins unknown: no new receiver may start until idle is explicitly verified.
type Coordinator struct {
	mu          sync.Mutex
	boot        string
	sequence    uint64
	state       Snapshot
	lastTime    time.Time
	attemptedAt time.Time
}

func New(bootID string) (*Coordinator, error) {
	if !identifier.MatchString(bootID) {
		return nil, ErrInput
	}
	return &Coordinator{boot: bootID, state: Snapshot{Phase: "unknown", Outcome: "unobserved"}}, nil
}

func (c *Coordinator) Snapshot() Snapshot {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.state.Clone()
}

func (s Snapshot) Clone() Snapshot {
	if s.Active != nil {
		v := *s.Active
		s.Active = &v
	}
	if s.Requested != nil {
		v := *s.Requested
		s.Requested = &v
	}
	if s.Pending != nil {
		v := *s.Pending
		s.Pending = &v
	}
	return s
}

func (c *Coordinator) clock(now time.Time) error {
	if now.IsZero() || (!c.lastTime.IsZero() && now.Before(c.lastTime)) {
		return ErrClock
	}
	c.lastTime = now
	return nil
}

func (c *Coordinator) restore() {
	c.state.Pending = nil
	c.state.Attempted = false
	if !c.state.OutputKnown {
		c.state.Phase = "unknown"
	} else if c.state.Active != nil {
		c.state.Phase = "active"
	} else {
		c.state.Phase = "idle"
	}
}

func (c *Coordinator) unknown() {
	c.state.Pending = nil
	c.state.Attempted = false
	c.state.OutputKnown = false
	c.state.Phase = "unknown"
	c.state.Outcome = "outcome_unknown"
	c.state.Revision++
}

func (c *Coordinator) expire(now time.Time) bool {
	if c.state.Pending == nil || now.Before(c.state.Pending.Deadline) {
		return false
	}
	if c.state.Attempted {
		c.unknown()
	} else {
		c.restore()
		c.state.Outcome = "expired_before_dispatch"
		c.state.Revision++
	}
	return true
}

func (c *Coordinator) prepare(deadline, now time.Time) error {
	if err := c.clock(now); err != nil {
		return err
	}
	c.expire(now)
	if c.state.Pending != nil {
		return ErrBusy
	}
	if !now.Before(deadline) || deadline.Sub(now) > 15*time.Second {
		return ErrInput
	}
	if c.sequence == math.MaxUint64 {
		return ErrExhausted
	}
	return nil
}

func (c *Coordinator) issue(op Operation, session Session, lease Ticket, deadline, now time.Time) *Action {
	c.sequence++
	a := Action{Ticket: Ticket{c.boot, c.sequence}, Operation: op, Session: session, Lease: lease, IssuedAt: now, Deadline: deadline}
	c.state.Pending = &a
	c.state.Attempted = false
	c.state.Outcome = "in_progress"
	switch op {
	case VerifyIdle:
		c.state.Phase = "verifying"
	case Start:
		c.state.Phase = "starting"
	case Stop:
		c.state.Phase = "releasing"
	}
	c.state.Revision++
	copy := a
	return &copy
}

// Reconcile asks an adapter to verify idle output without changing it. It cannot
// blindly stop/reset an unidentified native owner as a shortcut to idle.
func (c *Coordinator) Reconcile(deadline, now time.Time) (*Action, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if err := c.prepare(deadline, now); err != nil {
		return nil, err
	}
	if c.state.OutputKnown {
		return nil, ErrBusy
	}
	c.state.Requested = nil
	return c.issue(VerifyIdle, Session{}, Ticket{}, deadline, now), nil
}

// Select creates a bounded transition, requiring an explicit takeover of an
// active session. Lower-priority requests never displace higher-priority owners.
// Start is issued only from verified idle, or after verified release of old output.
func (c *Coordinator) Select(session Session, takeover bool, deadline, now time.Time) (*Action, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if !session.valid() {
		return nil, ErrInput
	}
	if err := c.prepare(deadline, now); err != nil {
		return nil, err
	}
	if !c.state.OutputKnown {
		return nil, ErrUnobserved
	}
	if active := c.state.Active; active != nil {
		if active.Session == session {
			copy := session
			c.state.Requested = &copy
			c.state.Outcome = "completed"
			c.state.Revision++
			return nil, nil
		}
		if !takeover {
			return nil, ErrBusy
		}
		if session.Priority < active.Session.Priority {
			return nil, ErrPriority
		}
		copy := session
		c.state.Requested = &copy
		return c.issue(Stop, active.Session, active.Ticket, deadline, now), nil
	}
	copy := session
	c.state.Requested = &copy
	return c.issue(Start, session, Ticket{}, deadline, now), nil
}

// Release requires the current lease, fencing late disconnects from an older
// session even when its source/principal names have since been reused.
func (c *Coordinator) Release(lease Ticket, deadline, now time.Time) (*Action, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.state.Active == nil || c.state.Active.Ticket != lease {
		return nil, ErrStale
	}
	if err := c.prepare(deadline, now); err != nil {
		return nil, err
	}
	if !c.state.OutputKnown {
		return nil, ErrUnobserved
	}
	c.state.Requested = nil
	return c.issue(Stop, c.state.Active.Session, lease, deadline, now), nil
}

func (c *Coordinator) matches(t Ticket) bool {
	return c.state.Pending != nil && c.state.Pending.Ticket == t
}

// Dispatch is called immediately before invoking the adapter. Cancellation after
// this point cannot establish no effect; OutputKnown remains false until evidence.
func (c *Coordinator) Dispatch(t Ticket, now time.Time) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if !c.matches(t) {
		return ErrStale
	}
	if err := c.clock(now); err != nil {
		return err
	}
	if c.expire(now) {
		return ErrExpired
	}
	if c.state.Attempted {
		return ErrBusy
	}
	c.state.Attempted = true
	c.attemptedAt = now
	c.state.OutputKnown = false
	c.state.Revision++
	return nil
}

// Complete consumes exactly one current reply. A stale ticket cannot mutate an
// active transition. Invalid current evidence seals it unknown without retry.
func (c *Coordinator) Complete(t Ticket, reply Reply, now time.Time) (*Action, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if !c.matches(t) {
		return nil, ErrStale
	}
	if err := c.clock(now); err != nil {
		return nil, err
	}
	if c.expire(now) {
		return nil, ErrExpired
	}
	if !c.state.Attempted {
		return nil, ErrNotDispatched
	}
	a := *c.state.Pending
	if reply.ObservedAt.Before(c.attemptedAt) || reply.ObservedAt.After(now) || reply.ObservedAt.IsZero() {
		c.unknown()
		return nil, ErrEvidence
	}
	if reply.Effect == EffectUnknown {
		c.unknown()
		return nil, nil
	}
	if reply.Effect == NotApplied {
		// No effect is a strong adapter assertion. Restore only the state that
		// was known before this operation; unknown reconciliation stays unknown.
		c.state.OutputKnown = a.Operation != VerifyIdle
		c.restore()
		c.state.Outcome = "not_applied"
		c.state.Revision++
		return nil, nil
	}
	expected := map[Operation]Effect{VerifyIdle: IdleVerified, Start: StartedVerified, Stop: ReleasedVerified}[a.Operation]
	if reply.Effect != expected {
		c.unknown()
		return nil, ErrEvidence
	}
	c.state.Pending = nil
	c.state.Attempted = false
	c.state.OutputKnown = true
	if a.Operation == Start {
		c.state.Active = &Lease{Ticket: t, Session: a.Session}
		c.state.Phase = "active"
	} else {
		c.state.Active = nil
		c.state.Phase = "idle"
	}
	c.state.Outcome = "completed"
	c.state.Revision++
	if a.Operation == Stop && c.state.Requested != nil {
		if c.sequence == math.MaxUint64 {
			c.state.Outcome = "ticket_exhausted"
			return nil, ErrExhausted
		}
		return c.issue(Start, *c.state.Requested, Ticket{}, a.Deadline, now), nil
	}
	return nil, nil
}

func (c *Coordinator) Cancel(t Ticket, now time.Time) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if !c.matches(t) {
		return ErrStale
	}
	if err := c.clock(now); err != nil {
		return err
	}
	if c.expire(now) {
		return ErrExpired
	}
	if c.state.Attempted {
		c.unknown()
	} else {
		c.restore()
		c.state.Outcome = "cancelled_before_dispatch"
		c.state.Revision++
	}
	return nil
}

// OwnerLost fences callbacks by the current lease, but deliberately does not
// equate receiver death/disconnect with released PCM/output ownership.
func (c *Coordinator) OwnerLost(lease Ticket, now time.Time) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	// A trusted producer may fail after routing but before Start's reply is
	// consumed. Fence that dispatched ticket too, so a late success cannot
	// create a known active owner after its loss notification.
	if c.state.Pending != nil && c.state.Pending.Operation == Start && c.state.Pending.Ticket == lease && c.state.Attempted {
		if err := c.clock(now); err != nil {
			return err
		}
		c.unknown()
		return nil
	}
	if c.state.Active == nil || c.state.Active.Ticket != lease {
		return ErrStale
	}
	if err := c.clock(now); err != nil {
		return err
	}
	c.unknown()
	return nil
}

func (c *Coordinator) Expire(now time.Time) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if err := c.clock(now); err != nil {
		return err
	}
	c.expire(now)
	return nil
}
