// receiverprobe is a fixed-path, isolated upstream lab client. It is not a
// production adapter and is never started by speakerd or an HTTP request.
package main

import (
	"bufio"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"os"
	"os/exec"
	"strings"
	"time"

	"speakerplatform/internal/receiver"
	"speakerplatform/internal/source"
)

type report struct {
	Scope               string           `json:"scope"`
	Ready               []receiver.Entry `json:"ready"`
	Stopped             []receiver.Entry `json:"stopped"`
	SharedMemoryVersion uint16           `json:"shared_memory_version"`
	RTSPStatus          string           `json:"rtsp_status"`
	Error               string           `json:"error,omitempty"`
}

func digest(path string) (string, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return "", err
	}
	h := sha256.Sum256(b)
	return hex.EncodeToString(h[:]), nil
}

func wait(ctx context.Context, check func() bool) error {
	for {
		if check() {
			return nil
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(20 * time.Millisecond):
		}
	}
}

func udpReady() bool {
	b, err := os.ReadFile("/proc/net/udp")
	if err != nil {
		return false
	}
	text := string(b)
	return strings.Contains(text, ":013F ") && strings.Contains(text, ":0140 ") && strings.Contains(text, ":2328 ")
}

func rtsp(ctx context.Context) (string, error) {
	c, err := (&net.Dialer{Timeout: 200 * time.Millisecond}).DialContext(ctx, "tcp", "127.0.0.1:7000")
	if err != nil {
		return "", err
	}
	defer c.Close()
	deadline := time.Now().Add(300 * time.Millisecond)
	if d, ok := ctx.Deadline(); ok && d.Before(deadline) {
		deadline = d
	}
	_ = c.SetDeadline(deadline)
	if _, err = c.Write([]byte("OPTIONS * RTSP/1.0\r\nCSeq: 1\r\n\r\n")); err != nil {
		return "", err
	}
	line, err := bufio.NewReaderSize(c, 4096).ReadSlice('\n')
	if err != nil {
		return "", err
	}
	if strings.TrimSpace(string(line)) != "RTSP/1.0 200 OK" {
		return "", errors.New("unexpected RTSP status")
	}
	return "200", nil
}

func run(r *report) error {
	interfaces, err := net.Interfaces()
	if err != nil {
		return err
	}
	if len(interfaces) != 1 || interfaces[0].Name != "lo" {
		return errors.New("network-none container required")
	}
	qemu := "/usr/bin/qemu-arm"
	qhash, err := digest(qemu)
	if err != nil {
		return err
	}
	registry := receiver.NewRegistry()
	var processes []*receiver.Supervisor
	defer func() {
		for i := len(processes) - 1; i >= 0; i-- {
			ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
			_, stopErr := processes[i].Stop(ctx, processes[i].Snapshot().Token)
			cancel()
			if stopErr != nil && r.Error == "" {
				r.Error = "receiver stop failed"
			}
		}
		r.Stopped = registry.Snapshot()
	}()
	for _, name := range []string{"nqptp", "shairport-sync"} {
		path := "/opt/native/bin/" + name
		sha, err := digest(path)
		if err != nil {
			return err
		}
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		cmd := exec.CommandContext(ctx, qemu, "-cpu", "cortex-a9", path, "-V")
		cmd.Env = []string{}
		version, err := cmd.Output()
		cancel()
		if err != nil {
			return errors.New(name + " version failed")
		}
		if !strings.Contains(string(version), "smi11") {
			return errors.New(name + " build SMI version mismatch")
		}
		args := []string{"-cpu", "cortex-a9", path, "-v"}
		assets := []receiver.PinnedFile{{Path: path, SHA256: sha}}
		role := "timing"
		features := []string{"ptp"}
		outputs := []string{}
		ready := func(ctx context.Context) error { return wait(ctx, udpReady) }
		if name == "shairport-sync" {
			for _, feature := range []string{"AirPlay2", "Avahi", "dummy", "stdout", "pipe", "soxr"} {
				if !strings.Contains(string(version), feature) {
					return errors.New("receiver compiled feature missing")
				}
			}
			role = "receiver"
			features = []string{"airplay2", "avahi", "soxr"}
			outputs = []string{"dummy", "stdout", "pipe"}
			config := "/opt/lab/shairport.conf"
			hash, err := digest(config)
			if err != nil {
				return err
			}
			assets = append(assets, receiver.PinnedFile{Path: config, SHA256: hash})
			args = append(args, "-c", config)
			ready = func(ctx context.Context) error {
				return wait(ctx, func() bool { _, err := rtsp(ctx); return err == nil })
			}
		}
		spec := receiver.Spec{ID: name, Executable: qemu, SHA256: qhash, Args: args, Assets: assets,
			StartupTimeout: 20 * time.Second, StopGrace: time.Second, LogBytes: 65536, Ready: ready}
		s, err := receiver.New(spec, func(snapshot receiver.Snapshot) { _ = registry.Observe(snapshot) })
		if err != nil {
			return err
		}
		caps := receiver.Capabilities{ID: name, Source: source.AirPlay, Role: role, Version: strings.TrimSpace(string(version)),
			ExecutableSHA256: sha, CompiledFeatures: features, Outputs: outputs, SharedMemoryVersion: 11, Scope: "lab_candidate"}
		if err = registry.Register(caps, s); err != nil {
			return err
		}
		processes = append(processes, s)
		if _, err = s.Start(context.Background()); err != nil {
			// Raw child logs stay in this container's private temporary filesystem.
			_ = os.WriteFile("/tmp/"+name+"-supervisor.log", s.LogTail(), 0600)
			return errors.New(name + " supervised startup failed: " + err.Error())
		}
	}
	r.Ready = registry.Snapshot()
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	r.RTSPStatus, err = rtsp(ctx)
	if err != nil {
		return err
	}
	b, err := os.ReadFile("/dev/shm/nqptp-native-probe")
	if err != nil {
		return errors.New("NQPTP shared memory absent")
	}
	if len(b) < 2 {
		return errors.New("NQPTP shared memory truncated")
	}
	r.SharedMemoryVersion = binary.LittleEndian.Uint16(b[:2])
	if r.SharedMemoryVersion != 11 {
		return errors.New("NQPTP shared memory contract mismatch")
	}
	return nil
}

func main() {
	r := report{Scope: "ARM upstream startup, SMI version and local RTSP only; dummy output; no sender/media/physical timing"}
	if err := run(&r); err != nil {
		r.Error = err.Error()
	}
	if err := json.NewEncoder(os.Stdout).Encode(r); err != nil {
		fmt.Fprintln(os.Stderr, "report encoding failed")
		os.Exit(1)
	}
	if r.Error != "" {
		os.Exit(1)
	}
}
