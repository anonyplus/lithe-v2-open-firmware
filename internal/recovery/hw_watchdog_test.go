package recovery

import (
	"testing"
	"time"
)

func TestEvaluateHealthPolicy(t *testing.T) {
	policy := DefaultWatchdogPolicy()
	base := time.Unix(1_700_000_000, 0)

	cases := []struct {
		name          string
		elapsed       time.Duration
		uptimeSec     int
		wpaConfigured bool
		apActive      bool
		want          WatchdogAction
	}{
		{
			name:          "healthy recent check",
			elapsed:       10 * time.Second,
			uptimeSec:     300,
			wpaConfigured: true,
			want:          WatchdogPet,
		},
		{
			name:          "soft rejoin threshold",
			elapsed:       45 * time.Second,
			uptimeSec:     300,
			wpaConfigured: true,
			want:          WatchdogSoftRejoin,
		},
		{
			name:          "hard reset suppressed inside boot grace",
			elapsed:       120 * time.Second,
			uptimeSec:     120,
			wpaConfigured: true,
			want:          WatchdogSoftRejoin,
		},
		{
			name:          "hard reset triggered past threshold and boot grace",
			elapsed:       90 * time.Second,
			uptimeSec:     150,
			wpaConfigured: true,
			want:          WatchdogStarve,
		},
		{
			name:          "unconfigured wpa never starves or rejoins",
			elapsed:       300 * time.Second,
			uptimeSec:     500,
			wpaConfigured: false,
			want:          WatchdogPet,
		},
		{
			name:          "setup ap active never starves or rejoins",
			elapsed:       300 * time.Second,
			uptimeSec:     500,
			wpaConfigured: true,
			apActive:      true,
			want:          WatchdogPet,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := policy.EvaluateHealth(base.Add(tc.elapsed), base, tc.uptimeSec, tc.wpaConfigured, tc.apActive)
			if got != tc.want {
				t.Fatalf("EvaluateHealth() = %v, want %v", got, tc.want)
			}
		})
	}
}

func TestParseProcNetRouteGateway(t *testing.T) {
	sample := []byte("" +
		"Iface\tDestination\tGateway\tFlags\tRefCnt\tUse\tMetric\tMask\tMTU\tWindow\tIRTT\n" +
		"wlan0\t0032A8C0\t00000000\t0001\t0\t0\t0\t00FFFFFF\t0\t0\t0\n" +
		"wlan0\t00000000\t0132A8C0\t0003\t0\t0\t0\t00000000\t0\t0\t0\n")

	gw, ok := ParseProcNetRouteGateway(sample, "wlan0")
	if !ok {
		t.Fatal("expected gateway for wlan0, got false")
	}
	if gw != "192.168.50.1" {
		t.Fatalf("gateway = %q, want 192.168.50.1", gw)
	}
	if _, ok := ParseProcNetRouteGateway(sample, "eth0"); ok {
		t.Fatal("did not expect gateway for eth0")
	}
}

func TestComputePetInterval(t *testing.T) {
	if got := ComputePetInterval(0); got != 3*time.Second {
		t.Fatalf("ComputePetInterval(0) = %v, want 3s", got)
	}
	if got := ComputePetInterval(2); got != time.Second {
		t.Fatalf("ComputePetInterval(2) = %v, want 1s", got)
	}
	if got := ComputePetInterval(30); got != 5*time.Second {
		t.Fatalf("ComputePetInterval(30) = %v, want 5s", got)
	}
	if got := ComputePetInterval(12); got != 4*time.Second {
		t.Fatalf("ComputePetInterval(12) = %v, want 4s", got)
	}
}

func TestParseProcUptime(t *testing.T) {
	sec, ok := ParseProcUptime([]byte("368.42 1211.09\n"))
	if !ok || sec != 368 {
		t.Fatalf("ParseProcUptime = (%d, %v), want (368, true)", sec, ok)
	}
	if _, ok := ParseProcUptime(nil); ok {
		t.Fatal("expected false for empty /proc/uptime")
	}
}
