package aes67

import (
	"context"
	"encoding/binary"
	"errors"
	"net"
	"sync"
	"testing"
	"time"

	"speakerplatform/internal/pcm"
	"speakerplatform/internal/playback"
	"speakerplatform/internal/source"
)

type mockDriver struct {
	mu      sync.Mutex
	active  bool
	written [][]byte
}

func testDeadline() time.Time {
	return time.Now().Add(2 * time.Second)
}

func (m *mockDriver) Exchange(_ context.Context, r pcm.Request) (pcm.Reply, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	reply := pcm.Reply{
		Operation:  r.Operation,
		Sequence:   r.Sequence,
		Token:      r.Token,
		Format:     r.Format,
		FirstFrame: r.FirstFrame,
		Frames:     r.Frames,
		Effect:     pcm.Accepted,
	}

	switch r.Operation {
	case pcm.VerifyIdle:
		if m.active {
			reply.Effect = pcm.Unknown
		} else {
			reply.Effect = pcm.Idle
		}
	case pcm.Open:
		if m.active {
			reply.Effect = pcm.Unknown
		} else {
			m.active = true
		}
	case pcm.Release:
		m.active = false
		reply.Effect = pcm.Released
	case pcm.Write:
		dup := make([]byte, len(r.Data))
		copy(dup, r.Data)
		m.written = append(m.written, dup)
	}

	return reply, nil
}

func (m *mockDriver) Close() error { return nil }

func TestUDPPageRetainsFirstAudioAndRestoresAfterTransientMixerFailure(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	prod, err := NewProducer()
	if err != nil {
		t.Fatal(err)
	}
	driver := &mockDriver{}
	engine, err := pcm.New(driver, pcm.Limits{})
	if err != nil {
		t.Fatal(err)
	}
	defer engine.Close(context.Background())
	var restores int
	ctrl, err := playback.New("boot_ptt", engine, []playback.Registration{{
		Source: source.Announcement, Format: pcm.Format{Rate: 48000, Channels: 2, Encoding: pcm.S16LE},
		Producer: prod, Scope: "lab_candidate",
		PrepareOutput: func(_ context.Context, session source.Session) (func() error, error) {
			if session.Owner != "phone_ptt" {
				return nil, errors.New("unexpected page owner")
			}
			return func() error {
				restores++
				if restores == 1 {
					return errors.New("temporary mixer error")
				}
				return nil
			}, nil
		},
	}})
	if err != nil {
		t.Fatal(err)
	}
	prod.Attach(ctrl)
	events := make(chan bool, 2)
	prod.SetOnActive(func(active bool) { events <- active })
	receiver, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { done <- prod.ServeUDP(ctx, receiver) }()
	defer func() {
		_ = receiver.Close()
		<-done
	}()
	if _, err := ctrl.Reconcile(ctx, testDeadline()); err != nil {
		t.Fatal(err)
	}
	sender, err := net.DialUDP("udp4", nil, receiver.LocalAddr().(*net.UDPAddr))
	if err != nil {
		t.Fatal(err)
	}
	defer sender.Close()
	packet, err := (&Packet{Header: Header{
		Version: 2, PayloadType: PayloadTypeL16, SequenceNumber: 1, SSRC: 0x41503250,
	}, Payload: EncodeL16([]int16{1000, 2000})}).Marshal()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := sender.Write(packet); err != nil {
		t.Fatal(err)
	}
	for _, wanted := range []bool{true, false} {
		select {
		case got := <-events:
			if got != wanted {
				t.Fatalf("receiver suspended=%v, want %v", got, wanted)
			}
		case <-ctx.Done():
			t.Fatalf("timed out waiting for receiver suspended=%v", wanted)
		}
	}
	if restores != 2 || !ctrl.Snapshot().Policy.OutputKnown || ctrl.Snapshot().Binding != nil {
		t.Fatalf("restore attempts=%d, output=%+v", restores, ctrl.Snapshot())
	}
	driver.mu.Lock()
	defer driver.mu.Unlock()
	if len(driver.written) != 1 || binary.LittleEndian.Uint16(driver.written[0]) != 1000 {
		t.Fatalf("first packet was lost or changed: %v", driver.written)
	}
}

func TestAES67ProducerLifecycle(t *testing.T) {
	prod, err := NewProducer()
	if err != nil {
		t.Fatalf("NewProducer failed: %v", err)
	}

	ctx := context.Background()
	idle, err := prod.Idle(ctx)
	if err != nil || !idle {
		t.Fatalf("expected idle=true initially, got %v, %v", idle, err)
	}

	driver := &mockDriver{}
	engine, err := pcm.New(driver, pcm.Limits{MaxPacketBytes: 4096, QueueDepth: 16, OperationTimeout: time.Second})
	if err != nil {
		t.Fatalf("pcm.New failed: %v", err)
	}
	defer func() { _ = engine.Close(ctx) }()

	validFormat := pcm.Format{Rate: 48000, Channels: 2, Encoding: pcm.S16LE}
	reg := []playback.Registration{
		{
			Source:   source.Announcement,
			Format:   validFormat,
			Producer: prod,
			Scope:    "lab_candidate",
		},
	}

	ctrl, err := playback.New("boot_aes67", engine, reg)
	if err != nil {
		t.Fatalf("playback.New failed: %v", err)
	}

	snap := ctrl.Snapshot()
	if snap.Scope != "lab_candidate" {
		t.Fatalf("expected lab_candidate scope")
	}

	// Test invalid format rejection in Start
	badFormat := pcm.Format{Rate: 44100, Channels: 2, Encoding: pcm.S16LE}
	_, err = prod.Start(ctx, playback.StartRequest{
		Format: badFormat,
		Input:  nil,
	})
	if err == nil {
		t.Fatalf("expected error for 44.1kHz on AES67 producer, got nil")
	}

	// Verify routing mode get/set
	prod.SetRouteMode(pcm.RouteStereoInverted)
	if prod.RouteMode() != pcm.RouteStereoInverted {
		t.Fatalf("expected RouteStereoInverted, got %v", prod.RouteMode())
	}
}

func TestAES67ProducerIngestAndMatrix(t *testing.T) {
	prod, err := NewProducer()
	if err != nil {
		t.Fatalf("NewProducer failed: %v", err)
	}

	driver := &mockDriver{}
	engine, err := pcm.New(driver, pcm.Limits{MaxPacketBytes: 4096, QueueDepth: 16, OperationTimeout: time.Second})
	if err != nil {
		t.Fatalf("pcm.New failed: %v", err)
	}
	ctx := context.Background()
	defer func() { _ = engine.Close(ctx) }()

	validFormat := pcm.Format{Rate: 48000, Channels: 2, Encoding: pcm.S16LE}
	reg := []playback.Registration{
		{
			Source:   source.Announcement,
			Format:   validFormat,
			Producer: prod,
			Scope:    "lab_candidate",
		},
	}

	ctrl, err := playback.New("boot_aes67", engine, reg)
	if err != nil {
		t.Fatalf("playback.New failed: %v", err)
	}

	if _, err := ctrl.Reconcile(ctx, testDeadline()); err != nil {
		t.Fatalf("Reconcile failed: %v", err)
	}

	// Select Announcement session
	announcementSession := source.Session{
		Source:   source.Announcement,
		ID:       "doorbell_chime",
		Owner:    "intercom",
		Priority: source.AnnouncementPriority,
		Trusted:  true,
	}

	snap, err := ctrl.Select(ctx, announcementSession, true, testDeadline())
	if err != nil || snap.Active == nil {
		t.Fatalf("failed to select announcement session: %v", err)
	}

	// Producer should now be active
	idle, _ := prod.Idle(ctx)
	if idle {
		t.Fatalf("expected active producer (idle=false)")
	}

	// Set routing mode to inverted (L/R swap)
	prod.SetRouteMode(pcm.RouteStereoInverted)

	// Send an RTP packet containing L=1000, R=2000
	samples := []int16{1000, 2000}
	pkt := &Packet{
		Header: Header{
			Version:        2,
			PayloadType:    PayloadTypeL16,
			SequenceNumber: 1,
			Timestamp:      48000,
			SSRC:           0x1234,
		},
		Payload: EncodeL16(samples),
	}

	if err := prod.IngestPacket(ctx, pkt); err != nil {
		t.Fatalf("IngestPacket failed: %v", err)
	}

	if prod.PacketsDelivered() != 1 {
		t.Fatalf("expected 1 packet delivered, got %d", prod.PacketsDelivered())
	}

	// Inspect samples received by the mock driver
	driver.mu.Lock()
	if len(driver.written) != 1 {
		t.Fatalf("expected 1 write to mock driver, got %d", len(driver.written))
	}
	writtenBytes := driver.written[0]
	driver.mu.Unlock()

	// Inverted mode swaps L and R: channel 0 should be 2000, channel 1 should be 1000
	ch0 := int16(binary.LittleEndian.Uint16(writtenBytes[0:2]))
	ch1 := int16(binary.LittleEndian.Uint16(writtenBytes[2:4]))
	if ch0 != 2000 || ch1 != 1000 {
		t.Fatalf("expected inverted audio (2000, 1000), got (%d, %d)", ch0, ch1)
	}

	// Release session
	if snap.Active != nil {
		_, _ = ctrl.Release(ctx, snap.Active.Ticket, testDeadline())
	}
}

func TestAES67ProducerVolumeRolesAndScaling(t *testing.T) {
	prod, err := NewProducer()
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	driver := &mockDriver{}
	engine, err := pcm.New(driver, pcm.Limits{MaxPacketBytes: 4096, QueueDepth: 16, OperationTimeout: time.Second})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = engine.Close(ctx) }()

	validFormat := pcm.Format{Rate: 48000, Channels: 2, Encoding: pcm.S16LE}
	ctrl, err := playback.New("boot_aes67_vol", engine, []playback.Registration{
		{Source: source.Announcement, Format: validFormat, Producer: prod, Scope: "lab_candidate"},
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := ctrl.Reconcile(ctx, testDeadline()); err != nil {
		t.Fatal(err)
	}

	prod.SetMicVolumePercent(80)
	prod.SetPhonePTTVolumePercent(50)

	snap, err := ctrl.Select(ctx, source.Session{
		Source:   source.Announcement,
		ID:       "phone_ptt_page_1",
		Owner:    "android_ptt",
		Priority: source.AnnouncementPriority,
		Trusted:  true,
	}, true, testDeadline())
	if err != nil {
		t.Fatal(err)
	}
	if prod.ActiveRole() != "phone_ptt" {
		t.Fatalf("expected activeRole=phone_ptt, got %s", prod.ActiveRole())
	}

	pkt := &Packet{
		Header:  Header{Version: 2, PayloadType: PayloadTypeL16, SequenceNumber: 10, Timestamp: 48000, SSRC: 0x99},
		Payload: EncodeL16([]int16{2000, -2000}),
	}
	if err := prod.IngestPacket(ctx, pkt); err != nil {
		t.Fatal(err)
	}

	driver.mu.Lock()
	written := driver.written[0]
	driver.mu.Unlock()
	ch0 := int16(binary.LittleEndian.Uint16(written[0:2]))
	ch1 := int16(binary.LittleEndian.Uint16(written[2:4]))
	if ch0 != 1000 || ch1 != -1000 {
		t.Fatalf("expected PTT 50%% scaled (1000, -1000), got (%d, %d)", ch0, ch1)
	}

	if snap.Active != nil {
		_, _ = ctrl.Release(ctx, snap.Active.Ticket, testDeadline())
	}
}

func TestAES67ProducerPLCSizesMatchesLastPacketAndPhonePTTPrerollSyncsOnMarker(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	prod, err := NewProducer()
	if err != nil {
		t.Fatal(err)
	}
	driver := &mockDriver{}
	engine, err := pcm.New(driver, pcm.Limits{MaxPacketBytes: 4096, QueueDepth: 16, OperationTimeout: time.Second})
	if err != nil {
		t.Fatal(err)
	}
	defer engine.Close(context.Background())

	ctrl, err := playback.New("boot_ptt_sync", engine, []playback.Registration{{
		Source: source.Announcement, Format: pcm.Format{Rate: 48000, Channels: 2, Encoding: pcm.S16LE},
		Producer: prod, Scope: "lab_candidate",
	}})
	if err != nil {
		t.Fatal(err)
	}
	prod.Attach(ctrl)
	if _, err := ctrl.Reconcile(ctx, testDeadline()); err != nil {
		t.Fatal(err)
	}

	// Verify PLC packet size follows decoded frame count (e.g. 704 samples = 1408 bytes)
	snap, err := ctrl.Select(ctx, source.Session{
		Source: source.Announcement, ID: "aes67-ptt-plc", Owner: "phone_ptt", Priority: source.PhonePTTPriority, Trusted: true,
	}, true, testDeadline())
	if err != nil {
		t.Fatal(err)
	}
	samples352 := make([]int16, 704)
	samples352[0] = 500
	if err := prod.IngestPacket(ctx, &Packet{
		Header:  Header{Version: 2, PayloadType: PayloadTypeL16, SequenceNumber: 1, SSRC: 0x41503250},
		Payload: EncodeL16(samples352),
	}); err != nil {
		t.Fatal(err)
	}
	// Missing seq=2, send seq=3 -> skip after threshold writes 1408-byte PLC silence, then seq=3
	for seq := uint16(3); seq <= 6; seq++ {
		if err := prod.IngestPacket(ctx, &Packet{
			Header:  Header{Version: 2, PayloadType: PayloadTypeL16, SequenceNumber: seq, SSRC: 0x41503250},
			Payload: EncodeL16(samples352),
		}); err != nil {
			t.Fatal(err)
		}
	}
	driver.mu.Lock()
	wroteSizes := make([]int, len(driver.written))
	for i, w := range driver.written {
		wroteSizes[i] = len(w)
	}
	driver.written = nil
	driver.mu.Unlock()
	for i, sz := range wroteSizes {
		if sz != 1408 {
			t.Fatalf("write %d size=%d, want 1408", i, sz)
		}
	}
	_, _ = ctrl.Release(ctx, snap.Active.Ticket, testDeadline())

	// Verify ServeUDP Phone PTT drops silent Marker=false pre-roll packets and syncs on Marker=true
	receiver, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { done <- prod.ServeUDP(ctx, receiver) }()
	defer func() {
		_ = receiver.Close()
		<-done
	}()

	sender, err := net.DialUDP("udp4", nil, receiver.LocalAddr().(*net.UDPAddr))
	if err != nil {
		t.Fatal(err)
	}
	defer sender.Close()

	silent := make([]int16, 704)
	for seq := uint16(1); seq <= 5; seq++ {
		raw, err := (&Packet{
			Header:  Header{Version: 2, PayloadType: PayloadTypeL16, SequenceNumber: seq, SSRC: 0x41503250, Marker: false},
			Payload: EncodeL16(silent),
		}).Marshal()
		if err != nil {
			t.Fatal(err)
		}
		if _, err := sender.Write(raw); err != nil {
			t.Fatal(err)
		}
	}
	voice := make([]int16, 704)
	voice[0] = 4321
	markerRaw, err := (&Packet{
		Header:  Header{Version: 2, PayloadType: PayloadTypeL16, SequenceNumber: 6, SSRC: 0x41503250, Marker: true},
		Payload: EncodeL16(voice),
	}).Marshal()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := sender.Write(markerRaw); err != nil {
		t.Fatal(err)
	}

	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		driver.mu.Lock()
		n := len(driver.written)
		driver.mu.Unlock()
		if n >= 1 {
			break
		}
		time.Sleep(15 * time.Millisecond)
	}
	driver.mu.Lock()
	defer driver.mu.Unlock()
	if len(driver.written) != 1 || int16(binary.LittleEndian.Uint16(driver.written[0][0:2])) != 4321 {
		t.Fatalf("expected only post-marker packet (4321), got %d writes", len(driver.written))
	}
}

func TestServeUDPRecoversAfterPCMWriteFailureAndResumesReceiver(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	prod, err := NewProducer()
	if err != nil {
		t.Fatal(err)
	}
	base := &mockDriver{}
	var failMu sync.Mutex
	failNext := true
	drv := &interceptMockDriver{
		inner: base,
		onWrite: func() error {
			failMu.Lock()
			defer failMu.Unlock()
			if failNext {
				failNext = false
				base.mu.Lock()
				base.active = false // adapter exited clean
				base.mu.Unlock()
				return context.DeadlineExceeded
			}
			return nil
		},
	}
	engine, err := pcm.New(drv, pcm.Limits{MaxPacketBytes: 4096, QueueDepth: 16, OperationTimeout: time.Second})
	if err != nil {
		t.Fatal(err)
	}
	defer engine.Close(context.Background())

	ctrl, err := playback.New("boot_ptt_recover", engine, []playback.Registration{{
		Source:   source.Announcement,
		Format:   pcm.Format{Rate: 48000, Channels: 2, Encoding: pcm.S16LE},
		Producer: prod,
		Scope:    "lab_candidate",
	}})
	if err != nil {
		t.Fatal(err)
	}
	prod.Attach(ctrl)
	events := make(chan bool, 8)
	prod.SetOnActive(func(active bool) { events <- active })

	receiver, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { done <- prod.ServeUDP(ctx, receiver) }()
	defer func() {
		_ = receiver.Close()
		<-done
	}()

	sender, err := net.DialUDP("udp4", nil, receiver.LocalAddr().(*net.UDPAddr))
	if err != nil {
		t.Fatal(err)
	}
	defer sender.Close()

	// Session 1: Marker packet triggers failing write -> immediate recovery + resumeReceiver.
	voice := make([]int16, 704)
	voice[0] = 1234
	raw1, _ := (&Packet{
		Header:  Header{Version: 2, PayloadType: PayloadTypeL16, SequenceNumber: 1, SSRC: 0x41503250, Marker: true},
		Payload: EncodeL16(voice),
	}).Marshal()
	if _, err := sender.Write(raw1); err != nil {
		t.Fatal(err)
	}

	gotSuspend, gotResume := false, false
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) && (!gotSuspend || !gotResume) {
		select {
		case v := <-events:
			if v {
				gotSuspend = true
			} else {
				gotResume = true
			}
		case <-time.After(20 * time.Millisecond):
		}
	}
	if !gotSuspend || !gotResume {
		t.Fatalf("expected onActive suspend+resume after PCM write failure, got suspend=%v resume=%v", gotSuspend, gotResume)
	}

	// Session 2: Subsequent PTT packet must start cleanly and play audio.
	voice[0] = 5678
	raw2, _ := (&Packet{
		Header:  Header{Version: 2, PayloadType: PayloadTypeL16, SequenceNumber: 10, SSRC: 0x41503250, Marker: true},
		Payload: EncodeL16(voice),
	}).Marshal()
	if _, err := sender.Write(raw2); err != nil {
		t.Fatal(err)
	}

	deadline = time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		base.mu.Lock()
		n := len(base.written)
		base.mu.Unlock()
		if n >= 1 {
			break
		}
		time.Sleep(15 * time.Millisecond)
	}
	base.mu.Lock()
	defer base.mu.Unlock()
	if len(base.written) != 1 || int16(binary.LittleEndian.Uint16(base.written[0][0:2])) != 5678 {
		t.Fatalf("expected recovered playback of 5678, got writes=%d", len(base.written))
	}
}

func TestServeUDPPhonePTTDrainsSlowStartBacklogToLiveEdge(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	prod, err := NewProducer()
	if err != nil {
		t.Fatal(err)
	}
	driver := &mockDriver{}
	engine, err := pcm.New(driver, pcm.Limits{MaxPacketBytes: 4096, QueueDepth: 16, OperationTimeout: time.Second})
	if err != nil {
		t.Fatal(err)
	}
	defer engine.Close(context.Background())

	ctrl, err := playback.New("boot_ptt_drain", engine, []playback.Registration{{
		Source:   source.Announcement,
		Format:   pcm.Format{Rate: 48000, Channels: 2, Encoding: pcm.S16LE},
		Producer: prod,
		Scope:    "lab_candidate",
		PrepareOutput: func(_ context.Context, _ source.Session) (func() error, error) {
			time.Sleep(60 * time.Millisecond) // simulate AirPlay/UART teardown delay
			return func() error { return nil }, nil
		},
	}})
	if err != nil {
		t.Fatal(err)
	}
	prod.Attach(ctrl)

	receiver, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { done <- prod.ServeUDP(ctx, receiver) }()
	defer func() {
		_ = receiver.Close()
		<-done
	}()

	sender, err := net.DialUDP("udp4", nil, receiver.LocalAddr().(*net.UDPAddr))
	if err != nil {
		t.Fatal(err)
	}
	defer sender.Close()

	// Packet 1 (silent pre-roll) initiates startSession which sleeps 60ms.
	silent := make([]int16, 704)
	p1, _ := (&Packet{
		Header:  Header{Version: 2, PayloadType: PayloadTypeL16, SequenceNumber: 1, SSRC: 0x41503250, Marker: false},
		Payload: EncodeL16(silent),
	}).Marshal()
	_, _ = sender.Write(p1)
	time.Sleep(10 * time.Millisecond)

	// While startSession is blocked, send more silence + Marker + 14 live packets (total 15 voice packets).
	for seq := uint16(2); seq <= 5; seq++ {
		raw, _ := (&Packet{
			Header:  Header{Version: 2, PayloadType: PayloadTypeL16, SequenceNumber: seq, SSRC: 0x41503250, Marker: false},
			Payload: EncodeL16(silent),
		}).Marshal()
		_, _ = sender.Write(raw)
	}
	for seq := uint16(10); seq <= 24; seq++ {
		samples := make([]int16, 704)
		samples[0] = int16(seq)
		raw, _ := (&Packet{
			Header:  Header{Version: 2, PayloadType: PayloadTypeL16, SequenceNumber: seq, SSRC: 0x41503250, Marker: seq == 10},
			Payload: EncodeL16(samples),
		}).Marshal()
		_, _ = sender.Write(raw)
	}

	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		driver.mu.Lock()
		n := len(driver.written)
		driver.mu.Unlock()
		if n >= 8 {
			break
		}
		time.Sleep(15 * time.Millisecond)
	}
	driver.mu.Lock()
	defer driver.mu.Unlock()
	if len(driver.written) != 8 {
		t.Fatalf("expected 8 live-edge packets after draining backlog, got %d", len(driver.written))
	}
	firstSample := int16(binary.LittleEndian.Uint16(driver.written[0][0:2]))
	lastSample := int16(binary.LittleEndian.Uint16(driver.written[7][0:2]))
	if firstSample != 17 || lastSample != 24 {
		t.Fatalf("expected newest 8 packets (17..24), got first=%d last=%d", firstSample, lastSample)
	}
}

type interceptMockDriver struct {
	inner   pcm.Driver
	onWrite func() error
}

func (d *interceptMockDriver) Exchange(ctx context.Context, r pcm.Request) (pcm.Reply, error) {
	if r.Operation == pcm.Write && d.onWrite != nil {
		if err := d.onWrite(); err != nil {
			return pcm.Reply{}, err
		}
	}
	return d.inner.Exchange(ctx, r)
}

func (d *interceptMockDriver) Close() error { return d.inner.Close() }
