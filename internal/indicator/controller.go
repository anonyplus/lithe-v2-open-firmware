package indicator

import (
	"context"
	"sync"
	"sync/atomic"
	"time"
)

// Controller drives an MCU LED Actuator according to speaker State and quiet mode.
// If the connected MCU does not advertise LED override capability, Start succeeds
// cleanly as a no-op so unpatched MCUs receive no periodic override traffic.
type Controller struct {
	actuator Actuator
	mapping  RGBMap

	mu        sync.Mutex
	state     State
	quiet     bool
	seq       uint16
	cap       Capability
	supported atomic.Bool
	cancel    context.CancelFunc
	done      chan struct{}
	wake      chan struct{}
}

func NewController(actuator Actuator, mapping RGBMap) *Controller {
	return &Controller{
		actuator: actuator,
		mapping:  mapping,
		state:    StateIdle,
		wake:     make(chan struct{}, 1),
	}
}

func (c *Controller) Supported() bool {
	return c.supported.Load()
}

// Start probes the MCU capability once and, if supported, runs the lease-renewing
// LED drive loop until ctx is cancelled or Close is called.
func (c *Controller) Start(ctx context.Context) error {
	if c == nil || c.actuator == nil || !c.mapping.Valid() {
		return nil
	}
	probeCtx, cancel := context.WithTimeout(ctx, 500*time.Millisecond)
	cap, err := c.actuator.Capability(probeCtx)
	cancel()
	if err != nil || cap.Version == "" || cap.Channels != 3 || cap.MaxLease < MinLease {
		c.supported.Store(false)
		return nil
	}

	c.mu.Lock()
	if c.cancel != nil {
		c.mu.Unlock()
		return nil
	}
	loopCtx, loopCancel := context.WithCancel(ctx)
	done := make(chan struct{})
	c.cap = cap
	c.cancel = loopCancel
	c.done = done
	c.supported.Store(true)
	c.mu.Unlock()

	go c.run(loopCtx, done)
	return nil
}

func (c *Controller) SetState(state State, quiet bool) {
	if c == nil {
		return
	}
	c.mu.Lock()
	changed := c.state != state || c.quiet != quiet
	c.state = state
	c.quiet = quiet
	c.mu.Unlock()
	if changed && c.supported.Load() {
		select {
		case c.wake <- struct{}{}:
		default:
		}
	}
}

func (c *Controller) Close() {
	if c == nil {
		return
	}
	c.mu.Lock()
	cancel := c.cancel
	done := c.done
	c.cancel = nil
	c.done = nil
	c.mu.Unlock()
	if cancel != nil {
		cancel()
		if done != nil {
			<-done
		}
	}
}

func (c *Controller) run(ctx context.Context, done chan struct{}) {
	defer close(done)
	defer func() {
		relCtx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
		_ = c.actuator.Release(relCtx)
		cancel()
	}()

	var (
		lastPlanState State
		lastPlanQuiet bool
		hasPlan       bool
		plan          Plan
		stepIdx       int
		stepStarted   time.Time
		lastSentAt    time.Time
		lastLevels    Levels
		lastLevelsSet bool
	)

	for {
		c.mu.Lock()
		st := c.state
		quiet := c.quiet
		cap := c.cap
		c.mu.Unlock()

		if !hasPlan || st != lastPlanState || quiet != lastPlanQuiet {
			nextPlan, err := StatePlan(st, quiet, c.mapping)
			if err == nil && len(nextPlan.Steps) > 0 {
				plan = nextPlan
				lastPlanState = st
				lastPlanQuiet = quiet
				hasPlan = true
				stepIdx = 0
				stepStarted = time.Now()
				lastLevelsSet = false
			}
		}

		var waitDur = 500 * time.Millisecond
		var waitIndefinitely bool
		if hasPlan {
			now := time.Now()
			for len(plan.Steps) > 1 && now.Sub(stepStarted) >= plan.Steps[stepIdx].Hold {
				stepStarted = stepStarted.Add(plan.Steps[stepIdx].Hold)
				stepIdx = (stepIdx + 1) % len(plan.Steps)
				lastLevelsSet = false
			}
			step := plan.Steps[stepIdx]
			steady := len(plan.Steps) == 1

			lease := 4 * time.Second
			if steady {
				lease = PersistentLease
			} else {
				if cap.MaxLease > 0 && cap.MaxLease < lease {
					lease = cap.MaxLease
				}
				if lease < MinLease {
					lease = MinLease
				}
			}
			renewEvery := lease / 2
			if renewEvery < 100*time.Millisecond {
				renewEvery = 100 * time.Millisecond
			}

			needSend := !lastLevelsSet || step.Levels != lastLevels
			if !steady && now.Sub(lastSentAt) >= renewEvery {
				needSend = true
			}

			if needSend {
				c.mu.Lock()
				c.seq++
				seq := c.seq
				c.mu.Unlock()

				o := Override{Levels: step.Levels, Lease: lease, Sequence: seq}
				if cap.Supports(o) {
					applyCtx, cancel := context.WithTimeout(ctx, 250*time.Millisecond)
					if err := c.actuator.Apply(applyCtx, o); err == nil {
						lastSentAt = time.Now()
						lastLevels = step.Levels
						lastLevelsSet = true
					}
					cancel()
				}
			}

			if steady && lastLevelsSet && step.Levels == lastLevels {
				waitIndefinitely = true
			} else if steady {
				// Retry applying steady colour if MCU was momentarily busy.
				waitDur = 2 * time.Second
			} else {
				waitDur = renewEvery
				remStep := step.Hold - time.Since(stepStarted)
				if remStep < 25*time.Millisecond {
					remStep = 25 * time.Millisecond
				}
				if remStep < waitDur {
					waitDur = remStep
				}
			}
		}

		if waitIndefinitely {
			select {
			case <-ctx.Done():
				return
			case <-c.wake:
			}
			continue
		}

		timer := time.NewTimer(waitDur)
		select {
		case <-ctx.Done():
			timer.Stop()
			return
		case <-c.wake:
			timer.Stop()
		case <-timer.C:
		}
	}
}
