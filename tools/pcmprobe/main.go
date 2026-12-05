// pcmprobe runs the project's C null-output fixture in an isolated Linux lab.
// It is not connected to speakerd, a receiver or a physical PCM driver.
package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"hash/fnv"
	"io"
	"net"
	"os"
	"strings"
	"time"

	"speakerplatform/internal/pcm"
)

type check struct {
	Name        string       `json:"name"`
	Format      pcm.Format   `json:"format"`
	Frames      uint64       `json:"frames"`
	BeforeClose pcm.Snapshot `json:"before_close"`
	ChildExit   int          `json:"child_exit"`
	SampleHash  string       `json:"sample_hash,omitempty"`
}
type report struct {
	Scope     string          `json:"scope"`
	Checks    []check         `json:"checks"`
	Handovers []handoverCheck `json:"handovers"`
	Error     string          `json:"error,omitempty"`
}

func digest(path string) (string, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return "", err
	}
	h := sha256.Sum256(b)
	return hex.EncodeToString(h[:]), nil
}

type fragments struct{ reader *bytes.Reader }

func (f fragments) Read(p []byte) (int, error) {
	if len(p) > 13 {
		p = p[:13]
	}
	return f.reader.Read(p)
}

func runCase(name, mode string, format pcm.Format) (out check, err error) {
	out.Name = name
	out.Format = format
	connection, err := startPeer(mode)
	if err != nil {
		return out, err
	}
	defer connection.close()
	engine, supervisor := connection.engine, connection.supervisor
	if _, err = engine.VerifyIdle(context.Background()); err != nil {
		return out, err
	}
	started, err := engine.Open(context.Background(), format)
	if err != nil {
		return out, err
	}
	payload := make([]byte, 8192*format.FrameBytes())
	for i := range payload {
		payload[i] = byte((i*17 + 3) % 251)
	}
	out.Frames, err = engine.CopyPCM(context.Background(), started.Token, io.NopCloser(fragments{bytes.NewReader(payload)}))
	if mode == "exit_after_write" || mode == "truncate_reply" {
		if err == nil || engine.Snapshot().Phase != "unknown" || engine.Snapshot().OutputReleased {
			return out, errors.New("child EOF became release")
		}
	} else {
		if err != nil || out.Frames != 8192 || !engine.Snapshot().ProducerEnded || engine.Snapshot().OutputReleased {
			return out, errors.New("producer EOF/drain contract failed")
		}
		_, releaseErr := engine.Release(context.Background(), started.Token)
		if mode == "reject_release" {
			if !errors.Is(releaseErr, pcm.ErrEvidence) || engine.Snapshot().OutputReleased || engine.Snapshot().Phase != "unknown" {
				return out, errors.New("refused drain became release")
			}
		} else if releaseErr != nil || !engine.Snapshot().OutputReleased {
			return out, errors.New("valid drain not observed")
		}
	}
	out.BeforeClose = engine.Snapshot()
	if mode != "normal" {
		if _, openErr := engine.Open(context.Background(), format); !errors.Is(openErr, pcm.ErrUnknown) {
			return out, errors.New("uncertain session admitted replacement")
		}
	}
	if err = engine.Close(context.Background()); err != nil {
		return out, err
	}
	end := time.Now().Add(2 * time.Second)
	for supervisor.Snapshot().ExitedAt == nil {
		if time.Now().After(end) {
			return out, errors.New("C fixture failed to exit")
		}
		time.Sleep(10 * time.Millisecond)
	}
	snapshot := supervisor.Snapshot()
	if snapshot.ExitCode == nil {
		return out, errors.New("C exit status absent")
	}
	out.ChildExit = *snapshot.ExitCode
	wantExit := 0
	if mode == "exit_after_write" {
		wantExit = 7
	}
	if mode == "truncate_reply" {
		wantExit = 8
	}
	if out.ChildExit != wantExit {
		return out, fmt.Errorf("C exit mismatch: %d", out.ChildExit)
	}
	log := string(supervisor.LogTail())
	if mode == "normal" {
		var frames uint64
		var sampleHash uint64
		if _, err = fmt.Sscanf(log, "PCM_FIXTURE frames=%d hash=%x released=1", &frames, &sampleHash); err != nil {
			return out, errors.New("C sample receipt absent")
		}
		hash := fnv.New64a()
		_, _ = hash.Write(payload)
		if frames != out.Frames || sampleHash != hash.Sum64() {
			return out, errors.New("C frame/sample digest mismatch")
		}
		out.SampleHash = fmt.Sprintf("%016x", sampleHash)
	} else if strings.Contains(log, "released=1") {
		return out, errors.New("failure fixture emitted release")
	}
	return out, nil
}
func run(r *report) error {
	interfaces, err := net.Interfaces()
	if err != nil {
		return err
	}
	if len(interfaces) != 1 || interfaces[0].Name != "lo" {
		return errors.New("isolated network-none container required")
	}
	cases := []struct {
		name, mode string
		format     pcm.Format
	}{
		{"s16le", "normal", pcm.Format{Rate: 44100, Channels: 2, Encoding: pcm.S16LE}},
		{"s24le", "normal", pcm.Format{Rate: 48000, Channels: 2, Encoding: pcm.S24LE}},
		{"s32le", "normal", pcm.Format{Rate: 96000, Channels: 2, Encoding: pcm.S32LE}},
		{"drain_refused", "reject_release", pcm.Format{Rate: 44100, Channels: 2, Encoding: pcm.S16LE}},
		{"producer_process_died", "exit_after_write", pcm.Format{Rate: 44100, Channels: 2, Encoding: pcm.S16LE}},
		{"truncated_adapter_reply", "truncate_reply", pcm.Format{Rate: 44100, Channels: 2, Encoding: pcm.S16LE}},
	}
	for _, c := range cases {
		out, err := runCase(c.name, c.mode, c.format)
		if err != nil {
			return fmt.Errorf("%s: %w", c.name, err)
		}
		r.Checks = append(r.Checks, out)
	}
	for _, name := range []string{"handover", "refused_drain", "lost_callback_recovery", "early_loss"} {
		out, err := handoverCase(name)
		if err != nil {
			return fmt.Errorf("source %s: %w", name, err)
		}
		r.Handovers = append(r.Handovers, out)
	}
	return nil
}
func main() {
	r := report{Scope: "ARM Go/C private-socket PCM fixture only; null output, synthetic samples, no receiver/hardware/timing"}
	if err := run(&r); err != nil {
		r.Error = err.Error()
	}
	_ = json.NewEncoder(os.Stdout).Encode(r)
	if r.Error != "" {
		os.Exit(1)
	}
}
