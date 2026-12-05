// runtimeprobe is a trusted-code-only development harness. It checks an exact
// simulated speakerd child plus in-process loopback TLS. It is not a hardware
// adapter, production TLS design, benchmark, or old-kernel compatibility proof.
package main

import (
	"bufio"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"time"

	"speakerplatform/internal/control"
	"speakerplatform/internal/httpapi"
)

func check(err error) {
	if err != nil {
		panic(err)
	}
}

func request(client *http.Client, token, method, url, body string, status int) map[string]any {
	r, err := http.NewRequest(method, url, strings.NewReader(body))
	check(err)
	r.Header.Set("Authorization", "Bearer "+token)
	if body != "" {
		r.Header.Set("Content-Type", "application/json")
	}
	resp, err := client.Do(r)
	check(err)
	defer resp.Body.Close()
	if resp.StatusCode != status {
		panic(fmt.Sprintf("unexpected status %d wanted %d", resp.StatusCode, status))
	}
	var result map[string]any
	check(json.NewDecoder(io.LimitReader(resp.Body, 65536)).Decode(&result))
	return result
}

func procStatus(pid int) map[string]string {
	data, err := os.ReadFile(fmt.Sprintf("/proc/%d/status", pid))
	if err != nil {
		return map[string]string{"unavailable": "true"}
	}
	result := map[string]string{}
	for _, line := range strings.Split(string(data), "\n") {
		key, value, ok := strings.Cut(line, ":")
		if ok && (key == "VmRSS" || key == "VmHWM" || key == "Threads") {
			result[key] = strings.TrimSpace(value)
		}
	}
	if entries, err := os.ReadDir(fmt.Sprintf("/proc/%d/fd", pid)); err == nil {
		result["OpenFDs"] = strconv.Itoa(len(entries))
	}
	return result
}

func main() {
	executable := flag.String("speakerd", "", "path to the trusted simulated executable")
	emulator := flag.String("emulator", "", "optional trusted qemu-arm executable")
	simulateSources := flag.Bool("simulate-sources", false, "exercise the source model through the executable API")
	bridgeMode := flag.String("bridge-mode", "none", "simulated bridge profile: none, inner, outer, or stock-mcu")
	forceStop := flag.Bool("force-stop", false, "kill the trusted child and verify loopback cleanup")
	attach := flag.String("attach", "", "test an already running SIMULATED loopback URL; token from SPEAKER_DEV_TOKEN, no child launch")
	flag.Parse()
	if *attach != "" {
		check(runAttached(*attach, *bridgeMode, *simulateSources))
		return
	}
	if *executable == "" {
		panic("speakerd path required")
	}
	switch *bridgeMode {
	case "none", "inner", "outer", "stock-mcu":
	default:
		panic("invalid bridge mode")
	}
	secret := make([]byte, 32)
	_, err := rand.Read(secret)
	check(err)
	token := hex.EncodeToString(secret)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	args := []string{"-listen", "127.0.0.1:0", "-bridge-mode", *bridgeMode}
	if *simulateSources {
		args = append(args, "-simulate-sources")
	}
	program := *executable
	if *emulator != "" {
		program = *emulator
		args = append([]string{"-cpu", "cortex-a9", *executable}, args...)
	}
	child := exec.CommandContext(ctx, program, args...)
	child.Env = append(os.Environ(), "SPEAKER_DEV_TOKEN="+token)
	stdout, err := child.StdoutPipe()
	check(err)
	child.Stderr = os.Stderr
	check(child.Start())
	defer func() {
		if child.ProcessState == nil {
			_ = child.Process.Kill()
			_ = child.Wait()
		}
	}()
	startup, err := bufio.NewReader(stdout).ReadString('\n')
	check(err)
	const prefix = "simulated backend; hardware_connected=false; listening="
	if !strings.HasPrefix(startup, prefix) {
		panic("unexpected child identity")
	}
	address := strings.TrimSpace(strings.TrimPrefix(startup, prefix))
	check(httpapi.ValidateListen(address))
	base := "http://" + address
	client := &http.Client{Timeout: 5 * time.Second}
	idle := procStatus(child.Process.Pid)
	snapshot := request(client, token, "GET", base+"/v1/state", "", 200)
	if snapshot["backend"] != "simulated" || snapshot["hardware_connected"] != false || snapshot["schema_version"] != control.SchemaVersion {
		panic("invalid simulation state")
	}
	policy := snapshot["source"].(map[string]any)["policy"].(map[string]any)
	if policy["phase"] != "unknown" || policy["output_known"] != false || policy["active"] != nil {
		panic("unobserved source policy claimed output")
	}
	capabilities := request(client, token, "GET", base+"/v1/capabilities", "", 200)
	if capabilities["source_control"].(map[string]any)["available"] != *simulateSources {
		panic("source capability disagrees with explicit simulation mode")
	}
	settingChecks := settingsFlow(client, token, base, *bridgeMode)
	var sourceChecks []string
	if *simulateSources {
		sourceChecks = sourceFlow(client, token, base)
	}
	request(client, token, "GET", base+"/v1/schema", "", 200)
	// Exercise the actual executable's streaming path as well as command polling.
	req, err := http.NewRequest("GET", base+"/v1/events", nil)
	check(err)
	req.Header.Set("Authorization", "Bearer "+token)
	stream, err := client.Do(req)
	check(err)
	reader := bufio.NewReader(stream.Body)
	seen := false
	for !seen {
		line, err := reader.ReadString('\n')
		check(err)
		seen = strings.HasPrefix(line, "data: ")
	}
	check(stream.Body.Close())
	commandOutcome, fresh, provenance := "confirmed", true, "simulated_readback"
	if *bridgeMode != "none" {
		commandOutcome, fresh, provenance = "outcome_unknown", false, "simulated_legacy_field_observation"
	}
	var durations []float64
	for i := 0; i < 50; i++ {
		id := "runtime_" + strconv.Itoa(i)
		value := i % 7
		start := time.Now()
		request(client, token, "POST", base+"/v1/commands", fmt.Sprintf(`{"id":%q,"field":"treble","value":%d}`, id, value), 202)
		for {
			command := request(client, token, "GET", base+"/v1/commands/"+id, "", 200)
			if command["status"] == commandOutcome {
				break
			}
			if command["status"] != "accepted" && command["status"] != "running" {
				panic("unexpected command outcome in simulation")
			}
			if time.Since(start) > 3*time.Second {
				panic("command polling timeout")
			}
			time.Sleep(time.Millisecond)
		}
		durations = append(durations, float64(time.Since(start).Microseconds())/1000)
		state := request(client, token, "GET", base+"/v1/state", "", 200)
		setting := state["settings"].(map[string]any)["treble"].(map[string]any)
		if setting["reported"] != float64(value) || setting["fresh"] != fresh || setting["provenance"] != provenance {
			panic("unexpected setting observation in simulation")
		}
	}
	loaded := procStatus(child.Process.Pid)
	// Verify standard-library TLS independently; speakerd remains loopback HTTP.
	engine, err := control.New(&control.Simulated{}, 2)
	check(err)
	handler, err := httpapi.Handler(engine, token)
	check(err)
	tlsServer := httptest.NewTLSServer(handler)
	tlsClient := tlsServer.Client()
	tlsClient.Timeout = 5 * time.Second
	request(tlsClient, token, "GET", tlsServer.URL+"/v1/state", "", 200)
	tlsServer.Close()
	engine.Close()
	stopCheck := "interrupt_exit_zero"
	if *forceStop {
		check(child.Process.Kill())
		if err := child.Wait(); err == nil || child.ProcessState.Success() {
			panic("forced stop did not produce a failed child exit")
		}
		stopCheck = "forced_stop_child_exited"
	} else {
		check(child.Process.Signal(os.Interrupt))
		check(child.Wait())
	}
	conn, err := net.DialTimeout("tcp", address, time.Second)
	if err == nil {
		_ = conn.Close()
		panic("loopback listener remained reachable after child exit")
	}
	kernelRelease, _ := os.ReadFile("/proc/sys/kernel/osrelease")
	resourceScope := "Child metrics describe its current execution environment; guest metrics are not speaker budgets."
	if *emulator != "" {
		resourceScope = "Child RSS and CPU include the QEMU user-mode process; these are not speaker budgets."
	}
	checks := []string{
		"exact_executable_start", "authenticated_state_schema", "source_policy_unknown_and_control_unavailable",
		"sse_snapshot", "50_serial_simulated_commands", "reported_field_and_freshness",
		"loopback_tls_verified", stopCheck, "loopback_closed_after_exit",
	}
	sort.Float64s(durations)
	var memory runtime.MemStats
	runtime.ReadMemStats(&memory)
	record := map[string]any{
		"settings_checks":           settingChecks,
		"source_client_checks":      sourceChecks,
		"source_simulation_enabled": *simulateSources,
		"scope":                     "trusted simulated service under the current execution environment",
		"go_version":                runtime.Version(), "goarch": runtime.GOARCH, "goos": runtime.GOOS,
		"kernel_release": strings.TrimSpace(string(kernelRelease)),
		"bridge_mode":    *bridgeMode, "command_outcome": commandOutcome, "observation_fresh": fresh,
		"checks":          checks,
		"command_wall_ms": map[string]any{"count": len(durations), "p50": durations[24], "p95": durations[47], "p99": durations[49]},
		"child_proc_idle": idle, "child_proc_after_commands": loaded,
		"child_process_cpu_ms":      float64((child.ProcessState.UserTime() + child.ProcessState.SystemTime()).Microseconds()) / 1000,
		"probe_go_heap_alloc_bytes": memory.HeapAlloc,
		"hardware_connected":        false, "production_tls_implemented": false,
		"resource_interpretation": resourceScope,
	}
	check(json.NewEncoder(os.Stdout).Encode(record))
}
