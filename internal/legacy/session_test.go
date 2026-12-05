package legacy

import (
	"errors"
	"testing"
	"time"
)

var trebleReply = []byte{0, 4, 0, 9, 1, 2}

func armed(t *testing.T, generation uint64) (*Session, Ticket, time.Time) {
	t.Helper()
	now := time.Unix(1000, 0)
	s, err := NewSession(generation)
	if err != nil {
		t.Fatal(err)
	}
	ticket, err := s.Begin("treble", now.Add(time.Second), now)
	if err != nil {
		t.Fatal(err)
	}
	return s, ticket, now
}

func TestSessionEveryFragmentBoundaryYieldsObservationOnly(t *testing.T) {
	for split := 0; split <= len(trebleReply); split++ {
		s, ticket, now := armed(t, 1)
		a, err := s.Feed(ticket, trebleReply[:split], now)
		if err != nil {
			t.Fatal(err)
		}
		if a == nil {
			a, err = s.Feed(ticket, trebleReply[split:], now)
			if err != nil {
				t.Fatal(err)
			}
		}
		if a == nil || a.Value != 2 || a.Field != "treble" || a.CommandConfirmed || a.Evidence != "field_match_only" {
			t.Fatalf("split %d: %+v", split, a)
		}
		if _, err := s.Begin("treble", now.Add(time.Second), now); !errors.Is(err, ErrSessionSealed) {
			t.Fatal("same-field reuse could misattribute a duplicate reply", err)
		}
		if got, err := s.Feed(ticket, trebleReply, now); got != nil || !errors.Is(err, ErrTicket) {
			t.Fatal("duplicate produced another observation", got, err)
		}
	}
}

func TestSessionRejectsLateReplyAtDeadlineAndAfterPartialTimeout(t *testing.T) {
	for _, prefix := range []int{0, 3} {
		s, ticket, now := armed(t, 3)
		if prefix > 0 {
			_, _ = s.Feed(ticket, trebleReply[:prefix], now)
		}
		if got, err := s.Feed(ticket, trebleReply[prefix:], now.Add(time.Second)); got != nil || !errors.Is(err, ErrReplyDeadline) {
			t.Fatalf("deadline accepted: %+v %v", got, err)
		}
		if _, err := s.Begin("treble", now.Add(2*time.Second), now.Add(time.Second)); !errors.Is(err, ErrSessionSealed) {
			t.Fatal("timeout session reused", err)
		}
	}
}

func TestSessionOldGenerationCannotCompleteOrCancelNewExchange(t *testing.T) {
	old, ticket, now := armed(t, 5)
	_, _ = old.Feed(ticket, trebleReply[:3], now)
	if err := old.Abandon(ticket); err != nil {
		t.Fatal(err)
	}
	current, currentTicket, _ := armed(t, 6)
	if got, err := current.Feed(ticket, trebleReply, now); got != nil || !errors.Is(err, ErrTicket) {
		t.Fatal("old callback accepted", got, err)
	}
	if err := current.Abandon(ticket); !errors.Is(err, ErrTicket) {
		t.Fatal(err)
	}
	if got, err := current.Feed(currentTicket, trebleReply, now); got == nil || err != nil || got.CommandConfirmed {
		t.Fatal("current observation lost or falsely confirmed", got, err)
	}
	// Identical old wire bytes relabeled with a new local ticket are inherently
	// indistinguishable. The result above MUST remain an observation, not proof
	// that a command in the new generation was executed.
}

func TestSessionSealsOnEchoWrongFieldCorruptionAndExtraFrames(t *testing.T) {
	echo, _ := Getter("treble")
	for _, data := range [][]byte{
		echo, {0, 4, 0, 9, 3, 2}, {0, 4, 0, 9, 1, 7}, {255, 255}, make([]byte, 4097),
		append(append([]byte{}, trebleReply...), trebleReply...),
		append(append([]byte{}, trebleReply...), 0),
	} {
		s, ticket, now := armed(t, 9)
		if got, err := s.Feed(ticket, data, now); got != nil || !errors.Is(err, ErrAmbiguous) {
			t.Fatalf("bad bytes accepted %x: %+v %v", data[:min(len(data), 12)], got, err)
		}
		if got, err := s.Feed(ticket, trebleReply, now); got != nil || !errors.Is(err, ErrTicket) {
			t.Fatal("contaminated session recovered silently", got, err)
		}
	}
}
