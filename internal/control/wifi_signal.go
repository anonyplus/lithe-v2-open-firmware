package control

import (
	"os"
	"runtime"
	"strconv"
	"strings"
)

// WifiSignal describes live Linux wireless link metrics read from /proc/net/wireless.
type WifiSignal struct {
	RSSIDbm     int
	NoiseDbm    int
	LinkQuality int
	SignalPct   int
}

// ReadWifiSignal reads live Wi-Fi signal metrics for iface (e.g. "wlan0") on Linux.
func ReadWifiSignal(iface string) (WifiSignal, bool) {
	if runtime.GOOS != "linux" {
		return WifiSignal{}, false
	}
	raw, err := os.ReadFile("/proc/net/wireless")
	if err != nil {
		return WifiSignal{}, false
	}
	return ParseProcNetWireless(string(raw), iface)
}

// ParseProcNetWireless parses a /proc/net/wireless dump for the given interface name.
func ParseProcNetWireless(raw, iface string) (WifiSignal, bool) {
	prefix := strings.TrimSpace(iface) + ":"
	if prefix == ":" {
		return WifiSignal{}, false
	}
	for _, line := range strings.Split(raw, "\n") {
		trimmed := strings.TrimSpace(line)
		if !strings.HasPrefix(trimmed, prefix) {
			continue
		}
		rest := strings.TrimSpace(strings.TrimPrefix(trimmed, prefix))
		fields := strings.Fields(rest)
		// Columns after "<iface>:": status link level noise ...
		if len(fields) < 4 {
			return WifiSignal{}, false
		}
		linkVal, ok1 := parseWirelessInt(fields[1])
		rssiVal, ok2 := parseWirelessInt(fields[2])
		noiseVal, ok3 := parseWirelessInt(fields[3])
		if !ok1 || !ok2 || rssiVal <= -200 {
			return WifiSignal{}, false
		}
		if !ok3 {
			noiseVal = -95
		}
		// Map typical -90..-50 dBm indoor RSSI to 0..100%.
		pct := (rssiVal + 90) * 100 / 40
		if pct < 0 {
			pct = 0
		} else if pct > 100 {
			pct = 100
		}
		return WifiSignal{
			RSSIDbm:     rssiVal,
			NoiseDbm:    noiseVal,
			LinkQuality: linkVal,
			SignalPct:   pct,
		}, true
	}
	return WifiSignal{}, false
}

func parseWirelessInt(tok string) (int, bool) {
	clean := strings.TrimRight(strings.TrimSpace(tok), ".")
	if clean == "" {
		return 0, false
	}
	v, err := strconv.Atoi(clean)
	if err != nil {
		return 0, false
	}
	return v, true
}
