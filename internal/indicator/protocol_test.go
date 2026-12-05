package indicator

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"
)

func TestProtocolEncodersAndDecoders(t *testing.T) {
	capReq := EncodeCapabilityRequest()
	if len(capReq) != 5 || capReq[3] != LEDCommandID || capReq[4] != SubCapability {
		t.Fatalf("unexpected cap req: %x", capReq)
	}
	capRep, err := DecodeCapabilityReply([]byte{0x00, 0x08, 0x00, 0x30, 0x01, 0x01, 0x03, 0x64, 0x27, 0x10})
	if err != nil {
		t.Fatalf("DecodeCapabilityReply: %v", err)
	}
	if capRep.Version != "v1" || capRep.Channels != 3 || capRep.MaxLevel != 100 || capRep.MaxLease != 10*time.Second {
		t.Fatalf("unexpected cap reply: %+v", capRep)
	}
	if _, err := DecodeCapabilityReply([]byte{0x00, 0x08, 0x00, 0x30, 0x01, 0x02, 0x03, 0x64, 0x27, 0x10}); !errors.Is(err, ErrMalformedReply) {
		t.Fatalf("expected ErrMalformedReply on unsupported version, got %v", err)
	}

	setReq, err := EncodeSetRequest(Override{
		Levels:   Levels{28, 20, 20},
		Lease:    2 * time.Second,
		Sequence: 7,
	})
	if err != nil {
		t.Fatalf("EncodeSetRequest: %v", err)
	}
	if len(setReq) != 13 || setReq[10] != 28 || setReq[11] != 20 || setReq[12] != 20 {
		t.Fatalf("unexpected set req: %x", setReq)
	}
	setRep, err := DecodeSetReply([]byte{0x00, 0x08, 0x00, 0x30, 0x02, 0x01, 0x00, 0x07, 0x07, 0xD0}, 7)
	if err != nil || !setRep.Accepted || setRep.Remaining != 2*time.Second {
		t.Fatalf("unexpected set reply: %+v err=%v", setRep, err)
	}
	if _, err := DecodeSetReply([]byte{0x00, 0x08, 0x00, 0x30, 0x02, 0x01, 0x00, 0x08, 0x07, 0xD0}, 7); !errors.Is(err, ErrMalformedReply) {
		t.Fatalf("expected ErrMalformedReply on seq mismatch, got %v", err)
	}

	relReq := EncodeReleaseRequest(9)
	if len(relReq) != 7 || relReq[4] != SubRelease || relReq[6] != 9 {
		t.Fatalf("unexpected release req: %x", relReq)
	}
	if err := DecodeReleaseReply([]byte{0x00, 0x06, 0x00, 0x30, 0x03, 0x01, 0x00, 0x09}, 9); err != nil {
		t.Fatalf("DecodeReleaseReply: %v", err)
	}

	readReq := EncodeReadRequest()
	if len(readReq) != 5 || readReq[4] != SubRead {
		t.Fatalf("unexpected read req: %x", readReq)
	}
	readRep, err := DecodeReadReply([]byte{0x00, 0x09, 0x00, 0x30, 0x04, 0x01, 28, 16, 0, 0x05, 0xDC})
	if err != nil || !readRep.OverrideActive || readRep.Levels != (Levels{28, 16, 0}) || readRep.Remaining != 1500*time.Millisecond {
		t.Fatalf("unexpected read reply: %+v err=%v", readRep, err)
	}
}

type fakeActuator struct {
	mu       sync.Mutex
	cap      Capability
	capErr   error
	applied  []Override
	released int
}

func (f *fakeActuator) Capability(context.Context) (Capability, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.cap, f.capErr
}

func (f *fakeActuator) Apply(_ context.Context, o Override) error {
	f.mu.Lock()
	f.applied = append(f.applied, o)
	f.mu.Unlock()
	return nil
}

func (f *fakeActuator) Release(context.Context) error {
	f.mu.Lock()
	f.released++
	f.mu.Unlock()
	return nil
}

func TestControllerUnsupportedIsNoop(t *testing.T) {
	act := &fakeActuator{capErr: errors.New("timeout")}
	ctrl := NewController(act, ObservedRGBMap())
	if err := ctrl.Start(context.Background()); err != nil {
		t.Fatalf("Start failed: %v", err)
	}
	if ctrl.Supported() {
		t.Fatal("expected Supported()=false on unpatched MCU")
	}
	ctrl.SetState(StateAirPlay, false)
	ctrl.Close()
	if len(act.applied) != 0 || act.released != 0 {
		t.Fatalf("expected zero Apply/Release calls on unpatched MCU, got applied=%d released=%d", len(act.applied), act.released)
	}
}

func TestControllerDrivesStatesQuietAndReleases(t *testing.T) {
	act := &fakeActuator{cap: Capability{Version: "v1", Channels: 3, MaxLevel: 100, MaxLease: 10 * time.Second}}
	ctrl := NewController(act, ObservedRGBMap())
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	if err := ctrl.Start(ctx); err != nil {
		t.Fatalf("Start failed: %v", err)
	}
	if !ctrl.Supported() {
		t.Fatal("expected Supported()=true")
	}

	ctrl.SetState(StateAirPlay, false)
	deadline := time.Now().Add(time.Second)
	for time.Now().Before(deadline) {
		act.mu.Lock()
		got := len(act.applied) > 0 && act.applied[len(act.applied)-1].Levels == (Levels{28, 20, 20})
		act.mu.Unlock()
		if got {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	act.mu.Lock()
	if len(act.applied) == 0 || act.applied[len(act.applied)-1].Levels != (Levels{55, 50, 5}) {
		act.mu.Unlock()
		t.Fatalf("expected white AirPlay levels {55,50,5}, got %+v", act.applied)
	}
	act.mu.Unlock()

	ctrl.SetState(StateAirPlay, true)
	deadline = time.Now().Add(time.Second)
	for time.Now().Before(deadline) {
		act.mu.Lock()
		got := len(act.applied) > 0 && act.applied[len(act.applied)-1].Levels == (Levels{})
		act.mu.Unlock()
		if got {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	act.mu.Lock()
	if act.applied[len(act.applied)-1].Levels != (Levels{}) {
		act.mu.Unlock()
		t.Fatalf("expected quiet dark levels {0,0,0}, got %+v", act.applied)
	}
	act.mu.Unlock()

	ctrl.Close()
	act.mu.Lock()
	rel := act.released
	act.mu.Unlock()
	if rel != 1 {
		t.Fatalf("expected Release on Close, got %d", rel)
	}
}
