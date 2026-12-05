package bluetooth

import (
	"context"
	"errors"
	"fmt"
	"sync"
)

type sinkListener func(context.Context, func()) error

// RunSink starts the SDP/AVDTP listener and HCI pairing responder before
// publishing the speaker. Either service exiting withdraws discoverability
// and cancels the other. Radio configuration stays outside the listeners.
func RunSink(ctx context.Context, serveAudio, servePairing func(context.Context, func()) error, discoverable func(bool) error) error {
	child, cancel := context.WithCancel(ctx)
	defer cancel()
	if err := discoverable(false); err != nil {
		return fmt.Errorf("prepare radio: %w", err)
	}
	ready := make(chan struct{}, 2)
	exits := make(chan error, 2)
	var listeners sync.WaitGroup
	for _, listener := range []struct {
		name  string
		serve sinkListener
	}{{"A2DP", serveAudio}, {"pairing", servePairing}} {
		listeners.Go(func() {
			err := listener.serve(child, func() { ready <- struct{}{} })
			if err == nil {
				err = errors.New("listener stopped")
			}
			exits <- fmt.Errorf("%s: %w", listener.name, err)
		})
	}
	defer func() {
		cancel()
		listeners.Wait()
	}()
	for range 2 {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case err := <-exits:
			return err
		case <-ready:
		}
	}
	// A task may have published readiness and then failed before the other
	// finished binding. Avoid publishing in that case.
	select {
	case err := <-exits:
		return err
	default:
	}
	if err := child.Err(); err != nil {
		return err
	}
	if err := discoverable(true); err != nil {
		return errors.Join(fmt.Errorf("publish radio: %w", err), discoverable(false))
	}

	select {
	case <-ctx.Done():
		return errors.Join(ctx.Err(), discoverable(false))
	case err := <-exits:
		return errors.Join(err, discoverable(false))
	}
}
