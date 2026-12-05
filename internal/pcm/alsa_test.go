package pcm

import (
	"context"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"strings"
	"testing"
	"time"
)

// TestHelperALSAAdapter acts as a mock C ALSA adapter child process when invoked
// by TestALSADriver* via os.Args[0] -test.run=TestHelperALSAAdapter -- <sock> <device> [mode].
func TestHelperALSAAdapter(t *testing.T) {
	if os.Getenv("SPS_HELPER_ALSA_ADAPTER") != "1" {
		return
	}
	var args []string
	for i, a := range os.Args {
		if a == "--" {
			args = os.Args[i+1:]
			break
		}
	}
	if len(args) < 2 {
		fmt.Fprintln(os.Stderr, "helper: missing args")
		os.Exit(64)
	}
	sockPath := args[0]
	device := args[1]
	timed := len(args) >= 3 && (args[2] == "timed" || args[2] == "timed_uncorrected")

	if os.Getenv("SPS_HELPER_ALSA_REFUSE_CONNECT") == "1" {
		fmt.Fprintf(os.Stderr, "PCM_DEVICE refused device=%s\n", device)
		os.Exit(64)
	}

	conn, err := net.Dial("unix", sockPath)
	if err != nil {
		fmt.Fprintf(os.Stderr, "helper dial error: %v\n", err)
		os.Exit(71)
	}
	defer conn.Close()

	version := uint16(1)
	hdrLen := HeaderBytes
	if timed {
		version = 2
		hdrLen = scheduledHeaderBytes
	}

	var active bool
	var generation uint64
	var frames uint64
	hdr := make([]byte, hdrLen)
	body := make([]byte, MaxWirePayload)

	for {
		if _, err := io.ReadFull(conn, hdr[:HeaderBytes]); err != nil {
			if errors.Is(err, io.EOF) {
				os.Exit(0)
			}
			os.Exit(2)
		}
		if timed {
			if _, err := io.ReadFull(conn, hdr[HeaderBytes:scheduledHeaderBytes]); err != nil {
				os.Exit(2)
			}
		}
		if string(hdr[0:4]) != "PCM1" || binary.LittleEndian.Uint16(hdr[4:6]) != version {
			os.Exit(3)
		}
		op := Operation(binary.LittleEndian.Uint16(hdr[6:8]))
		nextGen := binary.LittleEndian.Uint64(hdr[16:24])
		first := binary.LittleEndian.Uint64(hdr[48:56])
		count := binary.LittleEndian.Uint32(hdr[56:60])
		dataBytes := binary.LittleEndian.Uint32(hdr[60:64])

		if dataBytes > 0 {
			if _, err := io.ReadFull(conn, body[:dataBytes]); err != nil {
				os.Exit(2)
			}
		}

		effect := Rejected
		switch op {
		case VerifyIdle:
			if active {
				effect = Unknown
			} else {
				effect = Idle
			}
		case Open:
			if !active && nextGen > generation && first == 0 {
				active = true
				generation = nextGen
				frames = 0
				effect = Accepted
			}
		case Write:
			if active && nextGen == generation && first == frames {
				if os.Getenv("SPS_HELPER_ALSA_XRUN") == "1" {
					fmt.Fprintln(os.Stderr, "PCM_ALSA_XRUN phase=write state=XRUN")
					os.Exit(10)
				}
				frames += uint64(count)
				effect = Accepted
			}
		case Release:
			if active && nextGen == generation && first == frames {
				if os.Getenv("SPS_HELPER_ALSA_REJECT_RELEASE") == "1" {
					effect = Unknown
				} else {
					active = false
					effect = Released
					fmt.Fprintf(os.Stderr, "PCM_DEVICE device=%s frames=%d released=1\n", device, frames)
				}
			}
		}

		copy(hdr[0:4], "PCMR")
		binary.LittleEndian.PutUint16(hdr[60:62], uint16(effect))
		binary.LittleEndian.PutUint16(hdr[62:64], 0)
		if _, err := conn.Write(hdr); err != nil {
			os.Exit(2)
		}
	}
}

func TestValidateALSADevice(t *testing.T) {
	valid := []string{"hw:0,0", "hw:0,1", "hw:1,0", "hw:31,31", "lab-file", "lab-full"}
	for _, dev := range valid {
		if err := ValidateALSADevice(dev); err != nil {
			t.Errorf("expected %q to be valid, got %v", dev, err)
		}
	}

	invalid := []string{"", "default", "plughw:0,0", "hw:0", "hw:32,0", "hw:0,32", "hw:-1,0", "hw:0,0,0", "hw:0,0;rm"}
	for _, dev := range invalid {
		if err := ValidateALSADevice(dev); !errors.Is(err, ErrALSAConfig) {
			t.Errorf("expected ErrALSAConfig for %q, got %v", dev, err)
		}
	}
}

func helperALSAConfig(t *testing.T, device string, timed bool, extraEnv ...string) ALSAConfig {
	t.Helper()
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	env := append([]string{"SPS_HELPER_ALSA_ADAPTER=1"}, extraEnv...)
	return ALSAConfig{
		Device:         device,
		AdapterBinary:  exe,
		AdapterArgs:    []string{"-test.run=^TestHelperALSAAdapter$", "--"},
		AdapterEnv:     env,
		Timed:          timed,
		StartupTimeout: 3 * time.Second,
	}
}

func TestALSADriverLifecycleUntimedAndTimed(t *testing.T) {
	for _, timed := range []bool{false, true} {
		name := "untimed_v1"
		if timed {
			name = "timed_v2"
		}
		t.Run(name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()

			drv, err := NewALSADriver(ctx, helperALSAConfig(t, "hw:0,0", timed))
			if err != nil {
				t.Fatalf("NewALSADriver failed: %v", err)
			}
			defer drv.Close()

			if drv.Device() != "hw:0,0" || drv.Timed() != timed {
				t.Fatalf("unexpected driver metadata: device=%s timed=%v", drv.Device(), drv.Timed())
			}

			eng, err := New(drv, Limits{OperationTimeout: 2 * time.Second})
			if err != nil {
				t.Fatalf("pcm.New failed: %v", err)
			}
			defer eng.Close(ctx)

			snap, err := eng.VerifyIdle(ctx)
			if err != nil || snap.Phase != "idle" || !snap.OutputReleased {
				t.Fatalf("VerifyIdle failed: %+v %v", snap, err)
			}

			opened, err := eng.Open(ctx, stereo)
			if err != nil || opened.Phase != "streaming" {
				t.Fatalf("Open failed: %+v %v", opened, err)
			}

			samples := make([]byte, 512*4)
			for i := range samples {
				samples[i] = byte(i & 0xff)
			}
			var timing Timing
			if timed {
				timing = Timing{Clock: ClockMonotonicRaw, PlayTimeNS: 500_000_000}
			}
			written, err := eng.WriteTimed(ctx, opened.Token, samples, timing)
			if err != nil || written.AcceptedFrames != 512 {
				t.Fatalf("WriteTimed failed: %+v %v", written, err)
			}

			if _, err := eng.EndProducer(ctx, opened.Token); err != nil {
				t.Fatalf("EndProducer failed: %v", err)
			}

			released, err := eng.Release(ctx, opened.Token)
			if err != nil || !released.OutputReleased || released.Phase != "idle" {
				t.Fatalf("Release failed: %+v %v", released, err)
			}

			_ = drv.Close()
			if !strings.Contains(drv.Log(), "PCM_DEVICE device=hw:0,0 frames=512 released=1") {
				t.Fatalf("expected release receipt in adapter stderr log, got %q", drv.Log())
			}
		})
	}
}

func TestALSADriverFailsClosedOnXRUNAndRefusedConnect(t *testing.T) {
	t.Run("refused_connect", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		cfg := helperALSAConfig(t, "hw:0,0", false, "SPS_HELPER_ALSA_REFUSE_CONNECT=1")
		cfg.StartupTimeout = 500 * time.Millisecond
		_, err := NewALSADriver(ctx, cfg)
		if !errors.Is(err, ErrALSAStart) {
			t.Fatalf("expected ErrALSAStart, got %v", err)
		}
	})

	t.Run("xrun_retires_stream", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		drv, err := NewALSADriver(ctx, helperALSAConfig(t, "hw:0,0", false, "SPS_HELPER_ALSA_XRUN=1"))
		if err != nil {
			t.Fatalf("NewALSADriver failed: %v", err)
		}
		defer drv.Close()

		eng, err := New(drv, Limits{OperationTimeout: 2 * time.Second})
		if err != nil {
			t.Fatal(err)
		}
		defer eng.Close(ctx)

		_, _ = eng.VerifyIdle(ctx)
		opened, err := eng.Open(ctx, stereo)
		if err != nil {
			t.Fatal(err)
		}
		snap, err := eng.Write(ctx, opened.Token, make([]byte, 512*4))
		if err == nil || snap.Phase != "unknown" || snap.OutputReleased {
			t.Fatalf("expected XRUN to fence output as unknown, got %+v %v", snap, err)
		}

		// VerifyIdle must respawn the exited adapter child and recover idle state.
		recovered, err := eng.VerifyIdle(ctx)
		if err != nil || recovered.Phase != "idle" || !recovered.OutputReleased {
			t.Fatalf("expected VerifyIdle to respawn adapter and recover idle, got %+v err=%v", recovered, err)
		}
	})

	_ = hex.EncodeToString
}
