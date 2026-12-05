package aes67

import (
	"context"
	"errors"
	"sync"
	"time"

	"speakerplatform/internal/pcm"
	"speakerplatform/internal/playback"
	"speakerplatform/internal/source"
)

var (
	ErrNoActivePage     = errors.New("no active intercom paging session")
	ErrPageAlreadyActive = errors.New("an intercom paging session is already in progress")
	ErrInvalidCaller    = errors.New("invalid intercom caller identifier")
	ErrInvalidSessionID = errors.New("invalid intercom session ID")
)

// DuckMode selects how background user audio is attenuated during an announcement or intercom page.
type DuckMode uint8

const (
	// DuckAttenuate lowers background audio by -18 dB (GainDucked).
	DuckAttenuate DuckMode = iota
	// DuckMute temporarily mutes background audio to 0 gain (GainMuted) while keeping the session alive.
	DuckMute
)

// PageOptions configures ducking/mute, session keepalive, and priority tier for a page.
type PageOptions struct {
	DuckMode       DuckMode
	KeepAliveUsers bool
	Priority       source.Priority
}

// IntercomSession represents an ongoing priority voice/announcement broadcast.
type IntercomSession struct {
	ID             string          `json:"id"`
	Caller         string          `json:"caller"`
	Targets        []string        `json:"targets"`
	StartedAt      time.Time       `json:"started_at"`
	Lease          source.Ticket   `json:"lease,omitempty"`
	Preempted      *source.Session `json:"preempted,omitempty"`
	DuckMode       DuckMode        `json:"duck_mode"`
	KeepAliveUsers bool            `json:"keep_alive_users"`
}

// Ducker controls volume ducking and restoration on a background audio pipeline.
type Ducker interface {
	StartDuck(targetGain uint16, rampFrames uint32)
	RestoreDuck(rampFrames uint32)
}

// IntercomCoordinator manages priority paging, audio ingress, ducking coordination,
// and smooth background music restoration.
type IntercomCoordinator struct {
	mu         sync.Mutex
	producer   *Producer
	controller *playback.Controller
	current    *IntercomSession
	ducker     Ducker
	rampFrames uint32
}

// NewIntercomCoordinator initializes a coordinator with the given AES67 producer and playback controller.
func NewIntercomCoordinator(producer *Producer, controller *playback.Controller) (*IntercomCoordinator, error) {
	if producer == nil || controller == nil {
		return nil, errors.New("producer and controller are required")
	}
	return &IntercomCoordinator{
		producer:   producer,
		controller: controller,
		rampFrames: 480, // 10 ms at 48 kHz for smooth click-free gain transitions
	}, nil
}

// SetBackgroundDucker registers a ducker target for background music streams.
func (ic *IntercomCoordinator) SetBackgroundDucker(d Ducker) {
	ic.mu.Lock()
	defer ic.mu.Unlock()
	ic.ducker = d
}

// ActiveSession returns the current active intercom session if any.
func (ic *IntercomCoordinator) ActiveSession() (*IntercomSession, bool) {
	ic.mu.Lock()
	defer ic.mu.Unlock()
	if ic.current == nil {
		return nil, false
	}
	cpy := *ic.current
	return &cpy, true
}

// StartPage initiates priority voice paging with default -18 dB ducking.
func (ic *IntercomCoordinator) StartPage(ctx context.Context, sessionID, caller string, targets []string, deadline time.Time) (*IntercomSession, error) {
	return ic.StartPageWithOptions(ctx, sessionID, caller, targets, deadline, PageOptions{DuckMode: DuckAttenuate})
}

// StartPageWithOptions initiates priority voice paging with explicit duck/mute and keepalive options.
// When opts.KeepAliveUsers is true, the active user session (AirPlay/BT/Cast) is kept alive without
// sending a TEARDOWN/Stop, and its PCM pipeline is smoothly muted/ducked instead.
func (ic *IntercomCoordinator) StartPageWithOptions(ctx context.Context, sessionID, caller string, targets []string, deadline time.Time, opts PageOptions) (*IntercomSession, error) {
	if len(sessionID) == 0 || len(sessionID) > 64 {
		return nil, ErrInvalidSessionID
	}
	if len(caller) == 0 || len(caller) > 64 {
		return nil, ErrInvalidCaller
	}

	ic.mu.Lock()
	defer ic.mu.Unlock()

	if ic.current != nil {
		return nil, ErrPageAlreadyActive
	}

	var preempted *source.Session
	var lease source.Ticket

	if !opts.KeepAliveUsers {
		// Capture active background music session before taking over
		snapBefore := ic.controller.Snapshot()
		if snapBefore.Policy.Active != nil && snapBefore.Policy.Active.Session.Source != source.Announcement {
			s := snapBefore.Policy.Active.Session
			preempted = &s
		}

		prio := opts.Priority
		if prio == 0 {
			prio = source.AnnouncementPriority
		}

		// Build announcement source session with configured priority
		announcement := source.Session{
			Source:   source.Announcement,
			ID:       sessionID,
			Owner:    caller,
			Priority: prio,
			Trusted:  true,
		}

		// Select Announcement source on playback controller with takeover=true
		snap, err := ic.controller.Select(ctx, announcement, true, deadline)
		if err != nil {
			return nil, err
		}
		if snap.Active == nil {
			return nil, errors.New("failed to acquire announcement source lease")
		}
		lease = snap.Active.Ticket
	}

	// Smoothly attenuate or mute background audio without dropping the user's stream
	if ic.ducker != nil {
		targetGain := pcm.GainDucked
		if opts.DuckMode == DuckMute {
			targetGain = pcm.GainMuted
		}
		ic.ducker.StartDuck(targetGain, ic.rampFrames)
	}

	sess := &IntercomSession{
		ID:             sessionID,
		Caller:         caller,
		Targets:        append([]string(nil), targets...),
		StartedAt:      time.Now().UTC(),
		Lease:          lease,
		Preempted:      preempted,
		DuckMode:       opts.DuckMode,
		KeepAliveUsers: opts.KeepAliveUsers,
	}

	ic.current = sess
	return sess, nil
}

// IngestRTP passes an incoming live voice RTP packet to the producer.
func (ic *IntercomCoordinator) IngestRTP(ctx context.Context, pkt *Packet) error {
	ic.mu.Lock()
	active := ic.current != nil
	ic.mu.Unlock()

	if !active {
		return ErrNoActivePage
	}

	return ic.producer.IngestPacket(ctx, pkt)
}

// EndPage finishes the announcement. Background music is smoothly restored to
// unity gain and, if the background session was preempted rather than kept alive,
// it is automatically re-selected.
func (ic *IntercomCoordinator) EndPage(ctx context.Context, sessionID string, deadline time.Time) error {
	ic.mu.Lock()
	if ic.current == nil || ic.current.ID != sessionID {
		ic.mu.Unlock()
		return ErrNoActivePage
	}
	lease := ic.current.Lease
	preempted := ic.current.Preempted
	keepAlive := ic.current.KeepAliveUsers
	ic.current = nil
	ducker := ic.ducker
	rampFrames := ic.rampFrames
	ic.mu.Unlock()

	// Smoothly ramp background music gain back up to unity (1.0)
	if ducker != nil {
		ducker.RestoreDuck(rampFrames)
	}

	if keepAlive {
		return nil
	}

	// Release the announcement lease on the playback controller
	_, err := ic.controller.Release(ctx, lease, deadline)
	if err != nil {
		return err
	}

	// If background music was preempted by this announcement, seamlessly resume it!
	if preempted != nil {
		_, _ = ic.controller.Select(ctx, *preempted, true, deadline)
	}
	return nil
}
