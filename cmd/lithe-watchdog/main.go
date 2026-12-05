package main

import (
	"context"
	"flag"
	"fmt"
	"log"
	"os"
	"os/signal"
	"syscall"

	"speakerplatform/internal/recovery"
)

func main() {
	cfg := recovery.DefaultWatchdogConfig()
	flag.StringVar(&cfg.DevicePath, "device", cfg.DevicePath, "Hardware watchdog device path")
	flag.StringVar(&cfg.LastRebootLogPath, "last-reboot-log", cfg.LastRebootLogPath, "Log file appended before intentional watchdog starvation")
	flag.StringVar(&cfg.WpaConfPath, "wpa-conf", cfg.WpaConfPath, "WPA supplicant configuration path")
	flag.StringVar(&cfg.NetworkManagerPath, "network-manager", cfg.NetworkManagerPath, "Network manager script path for soft rejoin")
	flag.StringVar(&cfg.Interface, "iface", cfg.Interface, "Primary Wi-Fi interface name")
	flag.DurationVar(&cfg.HealthInterval, "health-interval", cfg.HealthInterval, "Gateway health check interval")
	flag.DurationVar(&cfg.CheckTimeout, "check-timeout", cfg.CheckTimeout, "Gateway probe timeout")
	flag.DurationVar(&cfg.RejoinTimeout, "rejoin-timeout", cfg.RejoinTimeout, "Soft rejoin command timeout")
	flag.Parse()

	logger := log.New(os.Stderr, "", log.LstdFlags)
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	if err := recovery.RunHardwareWatchdog(ctx, cfg, logger); err != nil {
		fmt.Fprintf(os.Stderr, "lithe-watchdog: fatal: %v\n", err)
		os.Exit(1)
	}
}
