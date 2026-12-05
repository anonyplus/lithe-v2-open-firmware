package recovery

import (
	"bytes"
	"net"
	"strconv"
	"strings"
	"time"
)

// WatchdogAction describes the action the hardware watchdog supervisor should take.
type WatchdogAction uint8

const (
	WatchdogPet WatchdogAction = iota
	WatchdogSoftRejoin
	WatchdogStarve
)

func (a WatchdogAction) String() string {
	switch a {
	case WatchdogPet:
		return "pet"
	case WatchdogSoftRejoin:
		return "soft-rejoin"
	case WatchdogStarve:
		return "starve"
	default:
		return "unknown"
	}
}

// WatchdogPolicy defines timings for soft Wi-Fi recovery and hardware watchdog reset.
type WatchdogPolicy struct {
	BootGraceSec    int
	SoftRejoinAfter time.Duration
	HardResetAfter  time.Duration
}

// DefaultWatchdogPolicy returns the ceiling-speaker production watchdog thresholds.
func DefaultWatchdogPolicy() WatchdogPolicy {
	return WatchdogPolicy{
		BootGraceSec:    150,
		SoftRejoinAfter: 45 * time.Second,
		HardResetAfter:  90 * time.Second,
	}
}

// WatchdogConfig holds paths and timings for the hardware watchdog runner.
type WatchdogConfig struct {
	DevicePath         string
	LastRebootLogPath  string
	WpaConfPath        string
	NetworkManagerPath string
	Interface          string
	HealthInterval     time.Duration
	CheckTimeout       time.Duration
	RejoinTimeout      time.Duration
	Policy             WatchdogPolicy
}

// DefaultWatchdogConfig returns the standard paths and intervals for speaker runtime.
func DefaultWatchdogConfig() WatchdogConfig {
	return WatchdogConfig{
		DevicePath:         "/dev/watchdog",
		LastRebootLogPath:  "/system/chrome/rw/last-watchdog-reboot.log",
		WpaConfPath:        "/system/chrome/rw/wpa.conf",
		NetworkManagerPath: "/system/chrome/rw/runtime/network-manager.sh",
		Interface:          "wlan0",
		HealthInterval:     15 * time.Second,
		CheckTimeout:       5 * time.Second,
		RejoinTimeout:      30 * time.Second,
		Policy:             DefaultWatchdogPolicy(),
	}
}

// EvaluateHealth decides whether the supervisor should keep petting /dev/watchdog,
// trigger a one-shot Wi-Fi soft rejoin, or stop petting to allow a hardware reset.
func (p WatchdogPolicy) EvaluateHealth(now, lastHealthy time.Time, uptimeSec int, wpaConfigured, apActive bool) WatchdogAction {
	if !wpaConfigured || apActive || lastHealthy.IsZero() || !now.After(lastHealthy) {
		return WatchdogPet
	}
	unhealthyFor := now.Sub(lastHealthy)
	if unhealthyFor >= p.HardResetAfter && uptimeSec >= p.BootGraceSec {
		return WatchdogStarve
	}
	if unhealthyFor >= p.SoftRejoinAfter {
		return WatchdogSoftRejoin
	}
	return WatchdogPet
}

// ComputePetInterval computes a bounded keepalive interval from the hardware timeout.
func ComputePetInterval(timeoutSec int) time.Duration {
	if timeoutSec <= 0 {
		timeoutSec = 10
	}
	interval := time.Duration(timeoutSec/3) * time.Second
	if interval < time.Second {
		return time.Second
	}
	if interval > 5*time.Second {
		return 5 * time.Second
	}
	return interval
}

// ParseProcNetRouteGateway extracts the default IPv4 gateway for iface from /proc/net/route.
func ParseProcNetRouteGateway(routeData []byte, iface string) (string, bool) {
	lines := bytes.Split(routeData, []byte{'\n'})
	for idx, raw := range lines {
		if idx == 0 {
			continue
		}
		fields := strings.Fields(string(raw))
		if len(fields) < 8 {
			continue
		}
		if iface != "" && fields[0] != iface {
			continue
		}
		if fields[1] != "00000000" || fields[7] != "00000000" {
			continue
		}
		flags, err := strconv.ParseUint(fields[3], 16, 32)
		if err != nil || (flags&0x2) == 0 {
			continue
		}
		gwVal, err := strconv.ParseUint(fields[2], 16, 32)
		if err != nil || gwVal == 0 {
			continue
		}
		ip := net.IPv4(byte(gwVal), byte(gwVal>>8), byte(gwVal>>16), byte(gwVal>>24))
		return ip.String(), true
	}
	return "", false
}

// ParseProcUptime extracts integer boot uptime seconds from /proc/uptime.
func ParseProcUptime(uptimeData []byte) (int, bool) {
	fields := strings.Fields(string(uptimeData))
	if len(fields) == 0 {
		return 0, false
	}
	whole := strings.SplitN(fields[0], ".", 2)[0]
	sec, err := strconv.Atoi(whole)
	if err != nil || sec < 0 {
		return 0, false
	}
	return sec, true
}
