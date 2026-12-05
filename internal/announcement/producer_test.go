package announcement_test

import (
	"context"
	"encoding/binary"
	"errors"
	"math"
	"testing"
	"time"

	"speakerplatform/internal/announcement"
	"speakerplatform/internal/pcm"
	"speakerplatform/internal/playback"
	"speakerplatform/internal/receiver"
	"speakerplatform/internal/source"
)

// makeWAV builds a mono 16-bit PCM WAV of the requested length. Tests need real
// WAV audio now that the producer validates every payload it plays.
func makeWAV(sampleRate, frames int) []byte {
	data := make([]byte, frames*2)
	for i := 0; i < frames; i++ {
		v := int16(10000 * math.Sin(2*math.Pi*440*float64(i)/float64(sampleRate)))
		binary.LittleEndian.PutUint16(data[i*2:], uint16(v))
	}
	buf := make([]byte, 44+len(data))
	copy(buf[0:4], "RIFF")
	binary.LittleEndian.PutUint32(buf[4:8], uint32(36+len(data)))
	copy(buf[8:12], "WAVE")
	copy(buf[12:16], "fmt ")
	binary.LittleEndian.PutUint32(buf[16:20], 16)
	binary.LittleEndian.PutUint16(buf[20:22], 1)
	binary.LittleEndian.PutUint16(buf[22:24], 1)
	binary.LittleEndian.PutUint32(buf[24:28], uint32(sampleRate))
	binary.LittleEndian.PutUint32(buf[28:32], uint32(sampleRate*2))
	binary.LittleEndian.PutUint16(buf[32:34], 2)
	binary.LittleEndian.PutUint16(buf[34:36], 16)
	copy(buf[36:40], "data")
	binary.LittleEndian.PutUint32(buf[40:44], uint32(len(data)))
	copy(buf[44:], data)
	return buf
}

type rig struct {
	prod    *announcement.Producer
	ctrl    *playback.Controller
	out     *pcm.NullDriver
	format  pcm.Format
	cleanup func()
}

func newRig(t *testing.T) *rig {
	t.Helper()
	out := pcm.NewNullDriver()
	engine, err := pcm.New(out, pcm.Limits{})
	if err != nil {
		t.Fatal(err)
	}
	prod, err := announcement.NewProducer()
	if err != nil {
		t.Fatal(err)
	}
	format := pcm.Format{Rate: 44100, Channels: 2, Encoding: pcm.S16LE}
	ctrl, err := playback.New("boot_announce_test", engine, []playback.Registration{
		{Source: source.Announcement, Format: format, Producer: prod, Scope: "lab_candidate"},
	})
	if err != nil {
		t.Fatal(err)
	}
	return &rig{
		prod:   prod,
		ctrl:   ctrl,
		out:    out,
		format: format,
		cleanup: func() {
			ctx, cancel := context.WithTimeout(context.Background(), time.Second)
			defer cancel()
			_ = engine.Close(ctx)
		},
	}
}

func (r *rig) reconcile(t *testing.T) {
	t.Helper()
	if _, err := r.ctrl.Reconcile(context.Background(), time.Now().Add(time.Second)); err != nil {
		t.Fatalf("ctrl.Reconcile failed: %v", err)
	}
}

func (r *rig) selectSession(t *testing.T, sessionID string, priority source.Priority) source.Snapshot {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	snap, err := r.ctrl.Select(ctx, source.Session{
		Source:   source.Announcement,
		ID:       sessionID,
		Owner:    "webcontrol",
		Priority: priority,
		Trusted:  true,
	}, true, time.Now().Add(2*time.Second))
	if err != nil {
		t.Fatalf("ctrl.Select(%s) failed: %v", sessionID, err)
	}
	if snap.Active == nil || snap.Active.Session.Source != source.Announcement {
		t.Fatalf("expected announcement active, got %+v", snap.Active)
	}
	return snap
}

// TestAnnouncementProducerDecodesAndDeliversPCM covers the token contract: the
// bytes registered under the session's token are the bytes that play.
func TestAnnouncementProducerDecodesAndDeliversPCM(t *testing.T) {
	r := newRig(t)
	defer r.cleanup()

	const token = "9f1c2b3a4d5e6f70"
	if err := r.prod.PutAsset(token, makeWAV(44100, 44100/5)); err != nil {
		t.Fatalf("PutAsset: %v", err)
	}
	if !r.prod.HasAsset(token) {
		t.Fatal("expected token asset to be registered")
	}
	idle, err := r.prod.Idle(context.Background())
	if err != nil || !idle {
		t.Fatalf("expected producer idle initially, got idle=%v err=%v", idle, err)
	}
	r.reconcile(t)

	snap := r.selectSession(t, "notify-"+token+"-3", source.AnnouncementPriority)

	time.Sleep(60 * time.Millisecond)
	if frames := r.prod.FramesDelivered(); frames == 0 {
		t.Fatal("expected non-zero PCM frames delivered to input")
	}
	if r.out.TotalBytes() == 0 {
		t.Fatal("expected output driver to receive PCM bytes")
	}

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	relSnap, err := r.ctrl.Release(ctx, snap.Active.Ticket, time.Now().Add(2*time.Second))
	if err != nil {
		t.Fatalf("ctrl.Release failed: %v", err)
	}
	if relSnap.Active != nil || relSnap.Phase != "idle" {
		t.Fatalf("expected idle phase after release, got %+v", relSnap)
	}
	if idle, err = r.prod.Idle(context.Background()); err != nil || !idle {
		t.Fatalf("expected producer idle after release, got idle=%v err=%v", idle, err)
	}
}

// TestAnnouncementNaturalEndReleasesOutput is the regression test for an
// announcement that plays to completion: output ownership must be released, or
// every later source stays blocked behind a finished session.
func TestAnnouncementNaturalEndReleasesOutput(t *testing.T) {
	r := newRig(t)
	defer r.cleanup()

	const (
		first  = "1111111111111111"
		second = "2222222222222222"
	)
	// ~30 ms of audio: short enough that delivery finishes on its own.
	if err := r.prod.PutAsset(first, makeWAV(44100, 1323)); err != nil {
		t.Fatal(err)
	}
	if err := r.prod.PutAsset(second, makeWAV(44100, 1323)); err != nil {
		t.Fatal(err)
	}

	ended := make(chan error, 1)
	r.prod.SetSessionEndHandler(func(lease source.Ticket, handle playback.Handle) {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		snap, err := r.ctrl.ReleaseEnded(ctx, lease, handle, time.Now().Add(4*time.Second))
		if err == nil && (snap.Active != nil || !snap.OutputKnown) {
			err = errors.New("release ended without verified idle output")
		}
		ended <- err
	})

	r.reconcile(t)
	r.selectSession(t, "notify-"+first+"-3", source.AnnouncementPriority)

	select {
	case err := <-ended:
		if err != nil {
			t.Fatalf("natural completion did not release output: %v", err)
		}
	case <-time.After(6 * time.Second):
		t.Fatal("announcement end handler never ran")
	}

	if idle, err := r.prod.Idle(context.Background()); err != nil || !idle {
		t.Fatalf("expected producer idle after natural end, got idle=%v err=%v", idle, err)
	}
	if snap := r.ctrl.Snapshot(); snap.Binding != nil {
		t.Fatalf("expected no retained binding after natural end, got %+v", snap.Binding)
	}

	// The important effect: a following announcement is admitted again.
	r.selectSession(t, "notify-"+second+"-3", source.AnnouncementPriority)
	select {
	case err := <-ended:
		if err != nil {
			t.Fatalf("second announcement did not release output: %v", err)
		}
	case <-time.After(6 * time.Second):
		t.Fatal("second announcement end handler never ran")
	}
}

// TestAnnouncementUnknownSessionIsNotAdmitted is the regression test for name
// guessing: a session with no registered audio must not start, must not claim
// output, and must not leave the pipeline degraded.
func TestAnnouncementUnknownSessionIsNotAdmitted(t *testing.T) {
	r := newRig(t)
	defer r.cleanup()
	r.reconcile(t)

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	snap, err := r.ctrl.Select(ctx, source.Session{
		Source:   source.Announcement,
		ID:       "notify-doorbell-not-registered-3",
		Owner:    "webcontrol",
		Priority: source.AnnouncementPriority,
		Trusted:  true,
	}, true, time.Now().Add(2*time.Second))
	if err != nil {
		t.Fatalf("select of an unknown announcement returned a transport error: %v", err)
	}
	if snap.Active != nil {
		t.Fatalf("unknown announcement must not become active, got %+v", snap.Active)
	}
	if snap.OutputKnown {
		t.Fatal("a rejected announcement must not claim known output")
	}
	if idle, err := r.prod.Idle(context.Background()); err != nil || !idle {
		t.Fatalf("rejected session must leave the producer idle, got idle=%v err=%v", idle, err)
	}
	if _, err := r.ctrl.Reconcile(context.Background(), time.Now().Add(2*time.Second)); err != nil {
		t.Fatalf("reconcile after rejected announcement failed: %v", err)
	}
}

// TestStopOnlyReportsConfirmedExit covers the false-success defect: Stop must not
// claim a release it could not observe.
func TestStopOnlyReportsConfirmedExit(t *testing.T) {
	r := newRig(t)
	defer r.cleanup()

	const token = "abcdefabcdefabcd"
	if err := r.prod.PutAsset(token, makeWAV(44100, 44100)); err != nil {
		t.Fatal(err)
	}
	r.reconcile(t)
	snap := r.selectSession(t, "notify-"+token+"-3", source.AnnouncementPriority)
	ticket := snap.Active.Ticket

	wrong := playback.Handle{
		Process: receiver.Token{
			ID:         "announcement_player",
			Instance:   "0123456789abcdef0123456789abcdef",
			Generation: 1,
		},
		Session: "announce_does_not_exist",
	}
	if stopped, err := r.prod.Stop(context.Background(), wrong); err != nil || stopped.Stopped {
		t.Fatalf("Stop with an unknown handle must report Stopped=false, got %+v err=%v", stopped, err)
	}

	if _, err := r.ctrl.Release(context.Background(), ticket, time.Now().Add(2*time.Second)); err != nil {
		t.Fatalf("release failed: %v", err)
	}

	// A released producer has nothing left to stop, and must say so rather than
	// echoing success for a handle it no longer owns.
	if stopped, err := r.prod.Stop(context.Background(), wrong); err != nil || stopped.Stopped {
		t.Fatalf("Stop after release must report Stopped=false, got %+v err=%v", stopped, err)
	}
}

func TestPutAssetValidatesTokenSizeAndFormat(t *testing.T) {
	prod, err := announcement.NewProducer()
	if err != nil {
		t.Fatal(err)
	}
	valid := makeWAV(44100, 441)

	if err := prod.PutAsset("", valid); !errors.Is(err, announcement.ErrInputName) {
		t.Fatalf("expected empty token rejection, got %v", err)
	}
	if err := prod.PutAsset("bad token!", valid); !errors.Is(err, announcement.ErrInputName) {
		t.Fatalf("expected token character rejection, got %v", err)
	}
	if err := prod.PutAsset("oversized", make([]byte, announcement.MaxAssetBytes+1)); !errors.Is(err, announcement.ErrAssetTooLarge) {
		t.Fatalf("expected oversized rejection, got %v", err)
	}
	if err := prod.PutAsset("notwav", []byte("RIFF0000WAVE not really audio")); !errors.Is(err, announcement.ErrInvalidWAV) {
		t.Fatalf("expected invalid WAV rejection, got %v", err)
	}
	if err := prod.PutAsset("ok", valid); err != nil {
		t.Fatalf("expected valid asset acceptance, got %v", err)
	}
}

// TestDecodeWAVHandlesOddChunkPadding covers RIFF word alignment: an odd-sized
// chunk before the data chunk must not shift the sample payload by one byte.
func TestDecodeWAVHandlesOddChunkPadding(t *testing.T) {
	base := makeWAV(48000, 480)
	const listChunk = 8 + 3 + 1 // "LIST" id+size, 3 data bytes, 1 pad byte

	odd := make([]byte, 0, len(base)+listChunk)
	odd = append(odd, base[:36]...) // RIFF header + fmt chunk
	var header [8]byte
	copy(header[0:4], "LIST")
	binary.LittleEndian.PutUint32(header[4:8], 3)
	odd = append(odd, header[:]...)
	odd = append(odd, 'a', 'b', 'c', 0) // value + pad byte
	odd = append(odd, base[36:]...)
	binary.LittleEndian.PutUint32(odd[4:8], uint32(len(odd)-8))

	pcmData, rate, channels, err := announcement.DecodeWAV(odd)
	if err != nil {
		t.Fatalf("DecodeWAV with odd chunk: %v", err)
	}
	if rate != 48000 || channels != 1 {
		t.Fatalf("unexpected format: rate=%d channels=%d", rate, channels)
	}
	_, wantRate, _, err := announcement.DecodeWAV(base)
	if err != nil || wantRate != rate {
		t.Fatalf("baseline decode mismatch: rate=%d err=%v", wantRate, err)
	}
	if len(pcmData) != 480*2 {
		t.Fatalf("expected 960 PCM bytes, got %d", len(pcmData))
	}
}

func TestDecodeWAVRejectsCorruptHeader(t *testing.T) {
	_, _, _, err := announcement.DecodeWAV([]byte("short"))
	if err == nil {
		t.Fatal("expected error decoding truncated WAV data")
	}
	_, _, _, err = announcement.DecodeWAV([]byte("NOT_RIFF_CORRUPT_HEADER_OF_SUFFICIENT_LENGTH_1234567890"))
	if err == nil {
		t.Fatal("expected error decoding non-RIFF data")
	}
}

func TestAnnouncementScalePCMAndVolumePercent(t *testing.T) {
	raw := make([]byte, 4)
	pos := int16(10000)
	neg := int16(-10000)
	binary.LittleEndian.PutUint16(raw[0:2], uint16(pos))
	binary.LittleEndian.PutUint16(raw[2:4], uint16(neg))

	half := announcement.ScalePCM(raw, 50)
	s0 := int16(binary.LittleEndian.Uint16(half[0:2]))
	s1 := int16(binary.LittleEndian.Uint16(half[2:4]))
	if s0 != 5000 || s1 != -5000 {
		t.Fatalf("expected (5000, -5000) at 50%%, got (%d, %d)", s0, s1)
	}

	muted := announcement.ScalePCM(raw, 0)
	if binary.LittleEndian.Uint16(muted[0:2]) != 0 || binary.LittleEndian.Uint16(muted[2:4]) != 0 {
		t.Fatalf("expected silence at 0%%, got %v", muted)
	}

	prod, err := announcement.NewProducer()
	if err != nil {
		t.Fatal(err)
	}
	if prod.VolumePercent() != 100 {
		t.Fatalf("expected default 100%%, got %d", prod.VolumePercent())
	}
	prod.SetVolumePercent(65)
	if prod.VolumePercent() != 65 {
		t.Fatalf("expected 65%%, got %d", prod.VolumePercent())
	}
}
