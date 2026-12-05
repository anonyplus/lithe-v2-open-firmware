package pcm

import (
	"testing"
)

func TestChannelMatrixRouting(t *testing.T) {
	// Normal: L stays L, R stays R
	p := NewPipeline(RouteStereoNormal)
	samples := []int16{1000, -2000, 3000, -4000}
	p.ProcessS16(samples)
	if samples[0] != 1000 || samples[1] != -2000 || samples[2] != 3000 || samples[3] != -4000 {
		t.Errorf("StereoNormal failed: %v", samples)
	}

	// Inverted: L becomes R, R becomes L
	p.Mode = RouteStereoInverted
	samples = []int16{1000, -2000}
	p.ProcessS16(samples)
	if samples[0] != -2000 || samples[1] != 1000 {
		t.Errorf("StereoInverted failed: %v", samples)
	}

	// Dual Mono: (L+R)/2 on both
	p.Mode = RouteDualMono
	samples = []int16{1000, 3000}
	p.ProcessS16(samples)
	if samples[0] != 2000 || samples[1] != 2000 {
		t.Errorf("DualMono failed: %v", samples)
	}

	// Solo Master: L passed, R muted
	p.Mode = RouteSoloMaster
	samples = []int16{5000, 5000}
	p.ProcessS16(samples)
	if samples[0] != 5000 || samples[1] != 0 {
		t.Errorf("SoloMaster failed: %v", samples)
	}

	// Solo Slave: L muted, R passed
	p.Mode = RouteSoloSlave
	samples = []int16{5000, 5000}
	p.ProcessS16(samples)
	if samples[0] != 0 || samples[1] != 5000 {
		t.Errorf("SoloSlave failed: %v", samples)
	}
}

func TestSmoothDuckingAndRestoration(t *testing.T) {
	p := NewPipeline(RouteStereoNormal)
	samples := make([]int16, 200) // 100 frames
	for i := range samples {
		samples[i] = 10000
	}

	// Duck over 50 frames to GainDucked (4096)
	p.StartDuck(GainDucked, 50)
	if p.State != DuckRampingDown {
		t.Fatalf("expected DuckRampingDown, got %v", p.State)
	}

	p.ProcessS16(samples[:100]) // process 50 frames
	if p.State != DuckActive {
		t.Fatalf("expected DuckActive, got %v", p.State)
	}
	if p.CurrentGain != GainDucked {
		t.Fatalf("expected CurrentGain %v, got %v", GainDucked, p.CurrentGain)
	}

	// Monotonic decreasing
	for f := 0; f < 49; f++ {
		if samples[f*2] < samples[(f+1)*2] {
			t.Errorf("non-monotonic ramp down at frame %d", f)
		}
	}

	// Next 50 frames steady
	p.ProcessS16(samples[100:])
	for f := 50; f < 100; f++ {
		if samples[f*2] < 1245 || samples[f*2] > 1255 {
			t.Errorf("steady duck frame %d not close to 1250: %d", f, samples[f*2])
		}
	}

	// Restore duck over 50 frames
	p.RestoreDuck(50)
	if p.State != DuckRampingUp {
		t.Fatalf("expected DuckRampingUp, got %v", p.State)
	}

	restoreSamples := make([]int16, 102) // 51 frames
	for i := range restoreSamples {
		restoreSamples[i] = 10000
	}

	p.ProcessS16(restoreSamples)
	if p.State != DuckIdle {
		t.Fatalf("expected DuckIdle, got %v", p.State)
	}
	if p.CurrentGain != GainUnity {
		t.Fatalf("expected GainUnity, got %v", p.CurrentGain)
	}
	if restoreSamples[50*2] != 10000 {
		t.Errorf("expected restored sample 10000, got %d", restoreSamples[50*2])
	}
}

func TestSmoothMuteAndRestore(t *testing.T) {
	p := NewPipeline(RouteStereoNormal)
	samples := make([]int16, 40) // 20 frames
	for i := range samples {
		samples[i] = 12000
	}

	p.StartDuck(GainMuted, 10)
	p.ProcessS16(samples[:20]) // 10 frames ramp to 0
	if p.State != DuckActive || p.CurrentGain != GainMuted {
		t.Fatalf("expected DuckActive at GainMuted, got state=%v gain=%v", p.State, p.CurrentGain)
	}
	p.ProcessS16(samples[20:]) // 10 frames muted
	for f := 10; f < 20; f++ {
		if samples[f*2] != 0 || samples[f*2+1] != 0 {
			t.Fatalf("expected full silence while muted at frame %d, got %d,%d", f, samples[f*2], samples[f*2+1])
		}
	}

	p.RestoreDuck(10)
	restore := make([]int16, 22)
	for i := range restore {
		restore[i] = 12000
	}
	p.ProcessS16(restore)
	if p.State != DuckIdle || p.CurrentGain != GainUnity {
		t.Fatalf("expected DuckIdle at GainUnity after restore, got state=%v gain=%v", p.State, p.CurrentGain)
	}
	if restore[10*2] != 12000 {
		t.Fatalf("expected restored unity sample 12000, got %d", restore[10*2])
	}
}
