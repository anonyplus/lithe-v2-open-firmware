package bluetooth

import (
	"context"
	"errors"
	"testing"
	"time"
)

func TestRunSinkWaitsForBothServicesAndWithdrawsOnFailure(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	pairingReady := make(chan struct{})
	failAudio := make(chan struct{})
	audioReady := make(chan struct{})
	scan := make(chan bool, 3)
	done := make(chan error, 1)
	failure := errors.New("lost audio listener")
	go func() {
		done <- RunSink(ctx,
			func(ctx context.Context, ready func()) error {
				ready()
				close(audioReady)
				select {
				case <-failAudio:
					return failure
				case <-ctx.Done():
					return ctx.Err()
				}
			},
			func(ctx context.Context, ready func()) error {
				select {
				case <-pairingReady:
					ready()
				case <-ctx.Done():
				}
				<-ctx.Done()
				return ctx.Err()
			},
			func(enabled bool) error { scan <- enabled; return nil },
		)
	}()
	expectScan := func(want bool) {
		t.Helper()
		select {
		case got := <-scan:
			if got != want {
				t.Fatalf("discoverable = %t, want %t", got, want)
			}
		case <-ctx.Done():
			t.Fatal("timed out waiting for radio state")
		}
	}
	expectScan(false)
	<-audioReady
	select {
	case <-scan:
		t.Fatal("radio was advertised before pairing bound")
	default:
	}
	close(pairingReady)
	expectScan(true)
	close(failAudio)
	expectScan(false)
	if err := <-done; !errors.Is(err, failure) {
		t.Fatalf("listener failure not reported: %v", err)
	}
}

func TestRunSinkDoesNotAdvertiseWhenPairingCannotBind(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	failure := errors.New("HCI socket unavailable")
	var advertised bool
	err := RunSink(ctx,
		func(ctx context.Context, ready func()) error {
			ready()
			<-ctx.Done()
			return ctx.Err()
		},
		func(context.Context, func()) error { return failure },
		func(enabled bool) error { advertised = advertised || enabled; return nil },
	)
	if advertised || !errors.Is(err, failure) {
		t.Fatalf("advertised = %t, error = %v", advertised, err)
	}
}
