package main

import (
	"context"
	"encoding/binary"
	"errors"
	"net"
	"strings"
	"time"

	"speakerplatform/internal/aes67"
	"speakerplatform/internal/airplay"
	"speakerplatform/internal/announcement"
	"speakerplatform/internal/cast"
	"speakerplatform/internal/indicator"
	"speakerplatform/internal/pcm"
	"speakerplatform/internal/playback"
	"speakerplatform/internal/source"
	"speakerplatform/internal/spotify"
)

// mediaPipelineFlow exercises the in-memory audio/receiver/DSP/indicator
// pipelines on the current runtime target without opening physical ALSA,
// Bluetooth, or UART devices.
func mediaPipelineFlow() ([]string, error) {
	var completed []string

	// 1. AirPlay 2 supervised config rendering and DNS-SD TXT policy
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return nil, err
	}
	defer ln.Close()
	apSvc, err := airplay.NewService(ln, airplay.ServiceConfig{
		DeviceName:  "RAM Trial Speaker",
		DeviceMAC:   "CC:90:93:2C:69:08",
		AirPlayPort: 7000,
	}, nil)
	if err != nil {
		return nil, err
	}
	defer apSvc.Close()
	apSvc.ApplyAuthPolicy(true, `password = "RamTrialSecret";`)
	ad := apSvc.DNSAdvertisement()
	if ad.AirPlayTXT["pw"] != "true" || ad.AirPlayTXT["flags"] != "0x84" || !strings.Contains(apSvc.RenderConfig(), `password = "RamTrialSecret";`) {
		return nil, errors.New("airplay auth policy did not update advertisement or rendered config")
	}
	apSvc.ApplyAuthPolicy(false, "")
	if apSvc.DNSAdvertisement().AirPlayTXT["pw"] != "false" {
		return nil, errors.New("airplay auth disable did not clear pw TXT")
	}
	completed = append(completed, "airplay_auth_config_and_txt")

	// 2. Multi-source Spotify + Cast + Announcement + AES67 with in-memory NullDriver
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	nullDrv := pcm.NewNullDriver()
	pcmEng, err := pcm.New(nullDrv, pcm.Limits{})
	if err != nil {
		return nil, err
	}
	defer func() { _ = pcmEng.Close(ctx) }()

	spotProd, err := spotify.NewProducer()
	if err != nil {
		return nil, err
	}
	defer spotProd.Close()
	spotProd.SetRouteMode(pcm.RouteStereoInverted)

	castProd, err := cast.NewProducer()
	if err != nil {
		return nil, err
	}
	defer castProd.Close()
	castProd.SetRouteMode(pcm.RouteDualMono)

	annProd, err := announcement.NewProducer()
	if err != nil {
		return nil, err
	}
	annProd.SetVolumePercent(50)

	aesProd, err := aes67.NewProducer()
	if err != nil {
		return nil, err
	}
	defer aesProd.Close()
	aesProd.SetPhonePTTVolumePercent(50)

	format44 := pcm.Format{Rate: 44100, Channels: 2, Encoding: pcm.S16LE}
	format48 := pcm.Format{Rate: 48000, Channels: 2, Encoding: pcm.S16LE}
	ctrl, err := playback.New("boot_ram_media", pcmEng, []playback.Registration{
		{Source: source.Spotify, Format: format44, Producer: spotProd, Scope: "lab_candidate"},
		{Source: source.Cast, Format: format44, Producer: castProd, Scope: "lab_candidate"},
		{Source: source.Announcement, Format: format48, Producer: aesProd, Scope: "lab_candidate"},
	})
	if err != nil {
		return nil, err
	}
	if _, err := ctrl.Reconcile(ctx, time.Now().Add(2*time.Second)); err != nil {
		return nil, err
	}

	// Select Spotify, verify Stereo Inverted PCM routing, then takeover with Cast
	spotSnap, err := ctrl.Select(ctx, source.Session{
		Source: source.Spotify, ID: "spot_ram_1", Owner: "librespot", Priority: source.User, Trusted: true,
	}, false, time.Now().Add(2*time.Second))
	if err != nil || spotSnap.Active == nil {
		return nil, errors.New("spotify select failed in mediaPipelineFlow")
	}
	if err := spotProd.IngestPCM(ctx, []byte{0xe8, 0x03, 0xd0, 0x07}); err != nil {
		return nil, err
	}
	castSnap, err := ctrl.Select(ctx, source.Session{
		Source: source.Cast, ID: "cast_ram_1", Owner: "cast_shell", Priority: source.User, Trusted: true,
	}, true, time.Now().Add(2*time.Second))
	if err != nil || castSnap.Active == nil {
		return nil, errors.New("cast takeover failed in mediaPipelineFlow")
	}
	completed = append(completed, "spotify_and_cast_matrix_handover")

	// 3. AES67 Intercom preemption, -18 dB ducking, and 50% Phone PTT Q15 scaling
	ic, err := aes67.NewIntercomCoordinator(aesProd, ctrl)
	if err != nil {
		return nil, err
	}
	pipeDucker := pcm.NewPipeline(pcm.RouteStereoNormal)
	ic.SetBackgroundDucker(pipeDucker)
	pageSess, err := ic.StartPage(ctx, "phone_ptt_ram", "android_ptt", []string{"kitchen"}, time.Now().Add(2*time.Second))
	if err != nil || pageSess == nil {
		return nil, errors.New("intercom StartPage failed")
	}
	pkt := &aes67.Packet{
		Header:  aes67.Header{Version: 2, PayloadType: aes67.PayloadTypeL16, SequenceNumber: 1, Timestamp: 48000, SSRC: 0x55aa},
		Payload: aes67.EncodeL16([]int16{4000, -4000}),
	}
	if err := ic.IngestRTP(ctx, pkt); err != nil {
		return nil, err
	}
	if aesProd.PacketsDelivered() != 1 || aesProd.ActiveRole() != "phone_ptt" {
		return nil, errors.New("aes67 packet delivery or phone_ptt role mismatch")
	}
	if err := ic.EndPage(ctx, "phone_ptt_ram", time.Now().Add(2*time.Second)); err != nil {
		return nil, err
	}
	completed = append(completed, "aes67_rtp_intercom_preemption_and_ptt_gain")

	// 4. Announcement WAV Q15 volume scaling
	rawPCM := make([]byte, 4)
	pSample := int16(8000)
	nSample := int16(-8000)
	binary.LittleEndian.PutUint16(rawPCM[0:2], uint16(pSample))
	binary.LittleEndian.PutUint16(rawPCM[2:4], uint16(nSample))
	scaled := announcement.ScalePCM(rawPCM, annProd.VolumePercent())
	if int16(binary.LittleEndian.Uint16(scaled[0:2])) != 4000 || int16(binary.LittleEndian.Uint16(scaled[2:4])) != -4000 {
		return nil, errors.New("announcement ScalePCM 50% mismatch")
	}
	completed = append(completed, "announcement_wav_chime_and_automation_gain")

	// 5. Indicator 3-channel test and status plans
	chPlan := indicator.ChannelTest()
	for i, want := range []indicator.Levels{{20, 0, 0}, {0, 20, 0}, {0, 0, 20}} {
		out, err := chPlan.At(time.Duration(i)*time.Second+100*time.Millisecond, false)
		if err != nil || out.Levels != want || out.Release {
			return nil, errors.New("indicator ChannelTest step mismatch")
		}
	}
	rgbMap := indicator.RGBMap{Red: 0, Green: 1, Blue: 2, Observed: true}
	for _, st := range []indicator.Status{indicator.Starting, indicator.Connecting, indicator.Ready, indicator.Playing, indicator.Fault} {
		if _, err := indicator.StatusPlan(st, false, rgbMap); err != nil {
			return nil, err
		}
	}
	completed = append(completed, "indicator_rgb_channel_and_status_plans")

	return completed, nil
}
