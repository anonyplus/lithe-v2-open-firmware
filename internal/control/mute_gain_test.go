package control

import "testing"

func TestAnnouncementOutputDoesNotInheritMusicLevels(t *testing.T) {
	regular := DefaultChannelAudioState()
	left, right := 0, 17
	regular, _ = regular.Apply(HardwareAudioUpdate{LeftVolume: &left, RightVolume: &right}, false)
	before := regular
	page := announcementChannels(regular, 1, 35)
	if page.LeftVolume != 35 || page.RightVolume != 35 || !page.ChannelsLinked || regular != before {
		t.Fatalf("page=%+v music=%+v", page, regular)
	}
	page = announcementChannels(regular, 3, 42)
	if page.LeftVolume != 0 || page.RightVolume != 42 || page.OutputMode != 3 {
		t.Fatalf("right-only page=%+v", page)
	}
}

func TestMuteSurvivesOutputAndGainRefreshWithoutLosingLevels(t *testing.T) {
	s := DefaultChannelAudioState()
	left, right := 25, 60
	s, _ = s.Apply(HardwareAudioUpdate{LeftVolume: &left, RightVolume: &right}, false)
	muted := true
	s, p := s.Apply(HardwareAudioUpdate{Muted: &muted}, false)
	if p.LeftReg != 0 || p.RightReg != 0 || s.LeftVolume != 25 || s.RightVolume != 60 {
		t.Fatalf("mute altered stored levels or left an output active: %+v %+v", s, p)
	}
	for _, mode := range []int{0, 2, 3, 1} {
		s, p = s.SwitchOutputMode(mode, false)
		if p.LeftReg != 0 || p.RightReg != 0 {
			t.Fatalf("mode %d unmuted output: %+v", mode, p)
		}
		if q := s.GainPlan(true); q.LeftReg != 0 || q.RightReg != 0 {
			t.Fatal("quiet/EQ refresh unmuted output")
		}
	}
	muted = false
	s, p = s.Apply(HardwareAudioUpdate{Muted: &muted}, false)
	if s.LeftVolume != 25 || s.RightVolume != 60 || p.LeftReg == 0 || p.RightReg == 0 {
		t.Fatalf("unmute failed to restore independent levels: %+v %+v", s, p)
	}
}
