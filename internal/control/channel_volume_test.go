package control

import "testing"

func TestDigitalPlaybackLevelCurve(t *testing.T) {
	cases := []struct {
		pct   int
		night bool
		want  int
	}{
		{0, false, 0},
		{-5, false, 0},
		{1, false, 7},
		{25, false, 69},
		{50, false, 83},
		{80, false, 92},
		{100, false, 96},
		{150, false, 96},
		{0, true, 0},
		{50, true, 71},
		{80, true, 80},
		{100, true, 84},
	}
	for _, tc := range cases {
		if got := DigitalPlaybackLevel(tc.pct, tc.night); got != tc.want {
			t.Errorf("DigitalPlaybackLevel(%d, night=%t) = %d, want %d", tc.pct, tc.night, got, tc.want)
		}
	}
}

func TestChannelAudioStateAllFourModesAndZeroSilence(t *testing.T) {
	st := DefaultChannelAudioState()

	// 1. Linked Stereo: Master sets both sides.
	v25 := 25
	st, plan := st.Apply(HardwareAudioUpdate{Volume: &v25}, false)
	if !st.ChannelsLinked || st.Volume != 25 || st.LeftVolume != 25 || st.RightVolume != 25 {
		t.Fatalf("expected linked stereo 25/25/25, got %+v", st)
	}
	if plan.MCUVolume != 25 || plan.LeftReg != 96 || plan.RightReg != 96 {
		t.Fatalf("unexpected linked plan: %+v", plan)
	}

	// 2. Independent Stereo: moving Left unlinks and setting Left=0 mutes Left only.
	l0 := 0
	st, plan = st.Apply(HardwareAudioUpdate{LeftVolume: &l0}, false)
	if st.ChannelsLinked || st.LeftVolume != 0 || st.RightVolume != 25 {
		t.Fatalf("expected unlinked 0/25, got %+v", st)
	}
	if plan.MCUVolume != 25 || plan.LeftReg != 0 || plan.RightReg != 96 {
		t.Fatalf("expected L=0 R=96 MCU=25 for Left=0 Right=25, got %+v", plan)
	}
	r80 := 80
	st, plan = st.Apply(HardwareAudioUpdate{RightVolume: &r80}, false)
	if st.ChannelsLinked || st.LeftVolume != 0 || st.RightVolume != 80 {
		t.Fatalf("expected unlinked 0/80, got %+v", st)
	}
	if plan.MCUVolume != 80 || plan.LeftReg != 0 || plan.RightReg != 96 {
		t.Fatalf("expected L=0 R=96 MCU=80 for Left=0 Right=80, got %+v", plan)
	}

	// Master volume writes while unlinked must leave independent L/R levels alone.
	v50 := 50
	st, _ = st.Apply(HardwareAudioUpdate{Volume: &v50}, false)
	if st.LeftVolume != 0 || st.RightVolume != 80 || st.ChannelsLinked {
		t.Fatalf("expected unlinked L/R unchanged on Master write, got %+v", st)
	}

	// 3. Mono mode saves unlinked stereo state and returning to Stereo restores it.
	st, plan = st.SwitchOutputMode(0, false)
	if st.OutputMode != 0 || plan.LeftReg != 96 || plan.RightReg != 96 {
		t.Fatalf("expected Mono mode with equal L/R regs, got st=%+v plan=%+v", st, plan)
	}
	st, _ = st.Apply(HardwareAudioUpdate{Volume: &v50}, false)
	st, plan = st.SwitchOutputMode(1, false)
	if st.ChannelsLinked || st.LeftVolume != 0 || st.RightVolume != 80 || plan.LeftReg != 0 || plan.RightReg != 96 || plan.MCUVolume != 80 {
		t.Fatalf("expected Stereo restore of unlinked 0/80, got st=%+v plan=%+v", st, plan)
	}

	// 4. Left-only & Right-only physically mute the inactive side.
	st, plan = st.SwitchOutputMode(2, false)
	v60 := 60
	st, plan = st.Apply(HardwareAudioUpdate{Volume: &v60}, false)
	if st.OutputMode != 2 || plan.MCUVolume != 60 || plan.LeftReg != 96 || plan.RightReg != 0 {
		t.Fatalf("expected Left-only MCU=60 L=96 R=0, got st=%+v plan=%+v", st, plan)
	}
	st, plan = st.SwitchOutputMode(3, false)
	if st.OutputMode != 3 || plan.MCUVolume != 60 || plan.LeftReg != 0 || plan.RightReg != 96 {
		t.Fatalf("expected Right-only MCU=60 L=0 R=96, got st=%+v plan=%+v", st, plan)
	}

	// Returning to Stereo then clicking Link L/R sets average (0+80)/2 = 40.
	st, _ = st.SwitchOutputMode(1, false)
	link := true
	st, plan = st.Apply(HardwareAudioUpdate{ChannelsLinked: &link}, false)
	if !st.ChannelsLinked || st.Volume != 40 || st.LeftVolume != 40 || st.RightVolume != 40 {
		t.Fatalf("expected Link L/R average 40/40/40, got %+v", st)
	}
	if plan.MCUVolume != 40 || plan.LeftReg != 96 || plan.RightReg != 96 {
		t.Fatalf("unexpected linked average plan: %+v", plan)
	}
}

func TestComputeDSPEQBandsLoudAndNight(t *testing.T) {
	loudBands, boost, drc := ComputeDSPEQBands(0, 0, 0, 0, true, false)
	wantLoud := [5]int{20, 19, 18, 18, 18} // +6 across all bands + +12dB boost
	if loudBands != wantLoud || boost != "2" || drc != "0" {
		t.Fatalf("unexpected Loudness DSP: bands=%v boost=%s drc=%s", loudBands, boost, drc)
	}
	nightBands, boostN, drcN := ComputeDSPEQBands(0, 0, 0, 0, true, true)
	wantNight := [5]int{8, 7, 6, 6, 6} // -6 across all bands + 0dB boost + DRC on
	if nightBands != wantNight || boostN != "0" || drcN != "1" {
		t.Fatalf("unexpected Night DSP: bands=%v boost=%s drc=%s", nightBands, boostN, drcN)
	}
}
