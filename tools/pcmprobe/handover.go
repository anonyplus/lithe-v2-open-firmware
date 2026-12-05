package main

import (
	"context"
	"errors"
	"fmt"
	"hash/fnv"
	"strings"
	"sync"
	"time"

	"speakerplatform/internal/pcm"
	"speakerplatform/internal/playback"
	"speakerplatform/internal/receiver"
	"speakerplatform/internal/source"
)

// These are synthetic registered producer hooks inside this Go process, not
// native Shairport/Cast sessions. The output peer is the real ARM C fixture.
type labProducer struct {
	mu           sync.Mutex
	id, instance string
	active       bool
	starts       uint64
	handle       playback.Handle
	lease        source.Ticket
	input        *playback.Input
	payload      []byte
	loss         func(source.Ticket, playback.Handle) error
	earlyLoss    bool
	stopExit     bool
}

func (p *labProducer) Idle(context.Context) (bool, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	return !p.active, nil
}
func (p *labProducer) Start(ctx context.Context, r playback.StartRequest) (playback.Started, error) {
	p.mu.Lock()
	p.starts++
	p.handle = playback.Handle{Process: receiver.Token{ID: p.id, Instance: p.instance, Generation: 1}, Session: fmt.Sprintf("session_%d", p.starts)}
	p.lease = r.Lease
	p.input = r.Input
	p.active = true
	h := p.handle
	p.mu.Unlock()
	if err := r.Input.Write(ctx, p.payload); err != nil {
		return playback.Started{Lease: r.Lease, Handle: h}, err
	}
	if p.earlyLoss {
		if err := p.loss(r.Lease, h); err != nil {
			return playback.Started{}, err
		}
	}
	return playback.Started{Lease: r.Lease, Handle: h, Format: r.Format, Routed: true}, nil
}
func (p *labProducer) Stop(_ context.Context, h playback.Handle) (playback.Stopped, error) {
	p.mu.Lock()
	if h != p.handle {
		p.mu.Unlock()
		return playback.Stopped{}, errors.New("fixture handle mismatch")
	}
	lease := p.lease
	p.active = false
	p.mu.Unlock()
	if p.stopExit {
		if err := p.loss(lease, h); err != nil {
			return playback.Stopped{}, err
		}
	}
	return playback.Stopped{Handle: h, Stopped: true}, nil
}
func candidateSession(id string, kind source.Source) source.Session {
	return source.Session{Source: kind, ID: id, Owner: "lab_candidate", Trusted: true, Priority: source.User}
}

type handoverCheck struct {
	Name                  string            `json:"name"`
	Scope                 string            `json:"scope"`
	State                 playback.Snapshot `json:"state"`
	CReleaseReceipts      int               `json:"c_release_receipts"`
	StaleCallbackRejected bool              `json:"stale_callback_rejected"`
}

func handoverCase(name string) (out handoverCheck, err error) {
	out.Name = name
	out.Scope = "synthetic producer/session hooks; actual ARM C null output only"
	mode := "normal"
	if name == "refused_drain" {
		mode = "reject_release"
	}
	connection, err := startPeer(mode)
	if err != nil {
		return out, err
	}
	defer connection.close()
	format := pcm.Format{Rate: 44100, Channels: 2, Encoding: pcm.S16LE}
	one := &labProducer{id: "airplay_fixture", instance: connection.engine.Snapshot().Token.Instance, stopExit: true, payload: make([]byte, 512*4)}
	two := &labProducer{id: "announcement_fixture", instance: one.instance, payload: make([]byte, 512*4)}
	for i := range one.payload {
		one.payload[i] = byte(i*3 + 7)
		two.payload[i] = byte(i*5 + 9)
	}
	c, err := playback.New("pcm_source_lab", connection.engine, []playback.Registration{{Source: source.AirPlay, Format: format, Producer: one, Scope: "lab_candidate"}, {Source: source.Announcement, Format: format, Producer: two, Scope: "lab_candidate"}})
	if err != nil {
		return out, err
	}
	one.loss = c.ObserveLost
	two.loss = c.ObserveLost
	if name == "early_loss" {
		one.earlyLoss = true
	}
	if _, err = c.Reconcile(context.Background(), time.Now().Add(5*time.Second)); err != nil {
		return out, err
	}
	first, selectErr := c.Select(context.Background(), candidateSession("one", source.AirPlay), false, time.Now().Add(5*time.Second))
	if name == "early_loss" {
		if selectErr == nil || first.OutputKnown || first.Active != nil {
			return out, errors.New("early loss was overwritten by Start")
		}
		if _, err = c.RecoverOwned(context.Background(), one.lease, time.Now().Add(5*time.Second)); err != nil {
			return out, err
		}
	} else {
		if selectErr != nil || first.Active == nil || !first.OutputKnown {
			return out, errors.New("fixture source did not acquire")
		}
		if name == "lost_callback_recovery" {
			if err = c.ObserveLost(one.lease, one.handle); err != nil {
				return out, err
			}
			if c.Snapshot().Policy.OutputKnown || c.Snapshot().PCM.OutputReleased {
				return out, errors.New("loss callback became release")
			}
			if _, err = c.RecoverOwned(context.Background(), one.lease, time.Now().Add(5*time.Second)); err != nil {
				return out, err
			}
		}
		second, err := c.Select(context.Background(), candidateSession("two", source.Announcement), name != "lost_callback_recovery", time.Now().Add(5*time.Second))
		if err != nil {
			return out, err
		}
		if name == "refused_drain" {
			if second.OutputKnown || two.starts != 0 || c.Snapshot().PCM.OutputReleased {
				return out, errors.New("refused C drain admitted replacement")
			}
		} else {
			if !second.OutputKnown || second.Active == nil || second.Active.Session.Source != source.Announcement {
				return out, errors.New("replacement not established")
			}
			if err = one.input.Write(context.Background(), []byte{1, 2, 3, 4}); !errors.Is(err, pcm.ErrClosed) {
				return out, errors.New("old ingress still writable")
			}
			out.StaleCallbackRejected = errors.Is(c.ObserveLost(one.lease, one.handle), source.ErrStale)
			if !out.StaleCallbackRejected || !c.Snapshot().Policy.OutputKnown {
				return out, errors.New("stale callback cleared replacement")
			}
			if _, err = c.Release(context.Background(), second.Active.Ticket, time.Now().Add(5*time.Second)); err != nil {
				return out, err
			}
		}
	}
	out.State = c.Snapshot()
	exit, log, err := connection.finish()
	if err != nil {
		return out, err
	}
	if exit != 0 {
		return out, fmt.Errorf("C fixture exit %d", exit)
	}
	var hashes []uint64
	for _, line := range strings.Split(strings.TrimSpace(log), "\n") {
		if line == "" {
			continue
		}
		var frames, hash uint64
		if _, err = fmt.Sscanf(line, "PCM_FIXTURE frames=%d hash=%x released=1", &frames, &hash); err != nil || frames != 512 {
			return out, errors.New("source C receipt malformed")
		}
		hashes = append(hashes, hash)
	}
	wanted := 2
	if name == "early_loss" {
		wanted = 1
	}
	if name == "refused_drain" {
		wanted = 0
	}
	if len(hashes) != wanted {
		return out, errors.New("source C release count mismatch")
	}
	for i, hash := range hashes {
		data := one.payload
		if i == 1 {
			data = two.payload
		}
		expected := fnv.New64a()
		_, _ = expected.Write(data)
		if hash != expected.Sum64() {
			return out, errors.New("source C samples differ")
		}
	}
	out.CReleaseReceipts = len(hashes)
	return out, nil
}
