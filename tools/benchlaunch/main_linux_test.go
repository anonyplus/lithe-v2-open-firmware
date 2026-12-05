package main

import (
	"bufio"
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"strings"
	"syscall"
	"testing"
	"time"
)

func readLine(t *testing.T, ctx context.Context, source io.Reader) string {
	t.Helper()
	lines := make(chan string, 1)
	go func() {
		line, _ := bufio.NewReader(source).ReadString('\n')
		lines <- strings.TrimSpace(line)
	}()
	select {
	case line := <-lines:
		return line
	case <-ctx.Done():
		t.Fatal("launcher did not report startup before the deadline")
		return ""
	}
}

func TestBenchLauncherLifecycle(t *testing.T) {
	launcher, speakerd := os.Getenv("BENCH_TEST_LAUNCHER"), os.Getenv("BENCH_TEST_SPEAKERD")
	if launcher == "" || speakerd == "" {
		t.Skip("set BENCH_TEST_LAUNCHER and BENCH_TEST_SPEAKERD to trusted Linux builds")
	}
	binary, err := os.ReadFile(speakerd)
	if err != nil {
		t.Fatal(err)
	}
	digest := fmt.Sprintf("%x", sha256.Sum256(binary))
	const token = "local-launcher-fixture-token-32-chars"
	command := func(ctx context.Context, sha, lifetime string) *exec.Cmd {
		cmd := exec.CommandContext(ctx, launcher, "-speakerd", speakerd, "-sha256", sha, "-lifetime", lifetime)
		cmd.Env = append(os.Environ(), "SPEAKER_DEV_TOKEN="+token)
		if os.Geteuid() == 0 {
			cmd.SysProcAttr = &syscall.SysProcAttr{Credential: &syscall.Credential{Uid: 65534, Gid: 65534}}
		}
		return cmd
	}
	t.Run("reject_wrong_digest", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		out, err := command(ctx, strings.Repeat("0", 64), "15s").CombinedOutput()
		if err == nil || !strings.Contains(string(out), "SHA-256 mismatch") || strings.Contains(string(out), "child_pid=") {
			t.Fatalf("wrong digest should refuse launch: %v %s", err, out)
		}
	})
	for _, tc := range []struct {
		name, lifetime string
		signal         os.Signal
		killChild      bool
	}{
		{"interrupt_launcher", "15s", os.Interrupt, false},
		{"expire_lifetime", "3s", nil, false},
		{"kill_launcher", "15s", os.Kill, false},
		{"kill_simulated_child", "15s", nil, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 9*time.Second)
			defer cancel()
			cmd := command(ctx, digest, tc.lifetime)
			out, err := cmd.StdoutPipe()
			if err != nil {
				t.Fatal(err)
			}
			defer out.Close()
			diag, err := cmd.StderrPipe()
			if err != nil {
				t.Fatal(err)
			}
			defer diag.Close()
			if err := cmd.Start(); err != nil {
				t.Fatal(err)
			}
			defer func() {
				if cmd.ProcessState == nil {
					_ = cmd.Process.Kill()
					_ = cmd.Wait()
				}
			}()
			line := readLine(t, ctx, out)
			const prefix = "simulated backend; hardware_connected=false; listening="
			addr, ok := strings.CutPrefix(line, prefix)
			host, _, addrErr := net.SplitHostPort(addr)
			if !ok || addrErr != nil || host != "127.0.0.1" {
				t.Fatalf("unexpected listener: %q", line)
			}
			var pid int
			if _, err := fmt.Sscanf(readLine(t, ctx, diag), "bench child_pid=%d", &pid); err != nil || pid <= 1 {
				t.Fatalf("missing child PID: %v", err)
			}
			req, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://"+addr+"/v1/state", nil)
			if err != nil {
				t.Fatal(err)
			}
			req.Header.Set("Authorization", "Bearer "+token)
			client := &http.Client{Timeout: time.Second}
			response, err := client.Do(req)
			if err != nil {
				t.Fatal(err)
			}
			var state struct {
				Backend           string `json:"backend"`
				HardwareConnected bool   `json:"hardware_connected"`
			}
			decodeErr := json.NewDecoder(response.Body).Decode(&state)
			_ = response.Body.Close()
			client.CloseIdleConnections()
			if response.StatusCode != http.StatusOK || decodeErr != nil || state.Backend != "simulated" || state.HardwareConnected {
				t.Fatalf("unexpected running service: status=%d decode=%v state=%+v", response.StatusCode, decodeErr, state)
			}
			if tc.killChild {
				child, err := os.FindProcess(pid)
				if err != nil {
					t.Fatal(err)
				}
				defer child.Release()
				procStatus, err := os.ReadFile(fmt.Sprintf("/proc/%d/status", pid))
				expectedParent := fmt.Sprintf("PPid:\t%d", cmd.Process.Pid)
				if err != nil || !strings.Contains("\n"+string(procStatus), "\n"+expectedParent+"\n") {
					t.Fatalf("cannot confirm ownership of the simulated child: %v", err)
				}
				if err := child.Kill(); err != nil {
					t.Fatal(err)
				}
			} else if tc.signal != nil {
				if err := cmd.Process.Signal(tc.signal); err != nil {
					t.Fatal(err)
				}
			}
			waitErr := cmd.Wait()
			if tc.killChild {
				if cmd.ProcessState.ExitCode() != 1 || ctx.Err() != nil {
					t.Fatalf("launcher did not report child failure: %v", waitErr)
				}
			} else if tc.signal == os.Kill {
				status := cmd.ProcessState.Sys().(syscall.WaitStatus)
				if waitErr == nil || !status.Signaled() || status.Signal() != syscall.SIGKILL {
					t.Fatalf("launcher did not receive SIGKILL: %v", waitErr)
				}
			} else if waitErr != nil {
				t.Fatalf("launcher failed to stop cleanly: %v", waitErr)
			}
			deadline := time.Now().Add(2 * time.Second)
			for time.Now().Before(deadline) {
				conn, dialErr := net.DialTimeout("tcp", addr, 100*time.Millisecond)
				if conn != nil {
					_ = conn.Close()
				}
				proc, procErr := os.ReadFile(fmt.Sprintf("/proc/%d/stat", pid))
				endName := strings.LastIndex(string(proc), ")")
				zombie := procErr == nil && endName >= 0 && strings.HasPrefix(string(proc[endName+1:]), " Z ")
				if dialErr != nil && (os.IsNotExist(procErr) || zombie) {
					return
				}
				time.Sleep(20 * time.Millisecond)
			}
			t.Fatalf("child %d or its listener survived launcher exit", pid)
		})
	}
}
