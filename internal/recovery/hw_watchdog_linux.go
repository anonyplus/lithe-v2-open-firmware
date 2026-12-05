//go:build linux

package recovery

import (
	"context"
	"fmt"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"syscall"
	"time"
	"unsafe"
)

const (
	wdiocSetTimeout uintptr = 0xc0045706
	wdiocGetTimeout uintptr = 0x80045707
	desiredTimeout  int32   = 30
	minTimeout      int32   = 20
)

// RunHardwareWatchdog opens /dev/watchdog, monitors Wi-Fi/gateway reachability on a non-blocking
// goroutine, triggers soft Wi-Fi rejoin once per outage, and stops petting if unrecoverable so the SoC resets.
func RunHardwareWatchdog(ctx context.Context, cfg WatchdogConfig, logger *log.Logger) error {
	if logger == nil {
		logger = log.Default()
	}
	if cfg.DevicePath == "" {
		cfg.DevicePath = "/dev/watchdog"
	}
	if cfg.Interface == "" {
		cfg.Interface = "wlan0"
	}
	if cfg.HealthInterval <= 0 {
		cfg.HealthInterval = 15 * time.Second
	}
	if cfg.CheckTimeout <= 0 {
		cfg.CheckTimeout = 5 * time.Second
	}
	if cfg.RejoinTimeout <= 0 {
		cfg.RejoinTimeout = 30 * time.Second
	}

	file, err := os.OpenFile(cfg.DevicePath, os.O_RDWR, 0)
	if err != nil {
		return fmt.Errorf("open %s: %w", cfg.DevicePath, err)
	}

	cleanShutdown := false
	defer func() {
		if cleanShutdown {
			// Magic Close ("V") disarms the kernel hardware watchdog on intentional shutdown.
			if _, werr := file.Write([]byte{'V'}); werr != nil {
				logger.Printf("lithe-watchdog: disarm write 'V' failed: %v", werr)
			}
		}
		_ = file.Close()
	}()

	timeoutSec := configureWatchdogTimeout(file.Fd(), logger)
	petInterval := ComputePetInterval(timeoutSec)
	if _, err := file.Write([]byte{'1'}); err != nil {
		return fmt.Errorf("initial keepalive write to %s: %w", cfg.DevicePath, err)
	}
	logger.Printf("lithe-watchdog: armed %s timeout=%ds pet=%s", cfg.DevicePath, timeoutSec, petInterval)

	startTime := time.Now()
	initialUptime := readProcUptimeFallback(0)

	// Keep time.Now's monotonic reading when sharing the last healthy instant
	// with the petter. A first-boot NTP step must not extend or end the grace period.
	var healthyAt atomic.Pointer[time.Time]
	healthyAt.Store(&startTime)
	markHealthy := func() {
		now := time.Now()
		healthyAt.Store(&now)
	}

	var wpaConfigured atomic.Bool
	var apActive atomic.Bool
	wpaConfigured.Store(isWpaConfigured(cfg.WpaConfPath))
	apActive.Store(isHostapdRunning(ctx))

	var rejoinInFlight atomic.Bool
	var rejoinAttempted atomic.Bool
	var starving atomic.Bool

	checkOnce := func() {
		wpaConf := isWpaConfigured(cfg.WpaConfPath)
		apUp := isHostapdRunning(ctx)
		wpaConfigured.Store(wpaConf)
		apActive.Store(apUp)

		if !wpaConf || apUp {
			markHealthy()
			rejoinAttempted.Store(false)
			return
		}
		if checkGatewayReachable(ctx, cfg) {
			markHealthy()
			rejoinAttempted.Store(false)
			return
		}

		now := time.Now()
		lastHealthy := *healthyAt.Load()
		uptimeSec := currentUptimeSec(startTime, initialUptime)
		action := cfg.Policy.EvaluateHealth(now, lastHealthy, uptimeSec, wpaConf, apUp)
		if action == WatchdogSoftRejoin && !rejoinAttempted.Swap(true) && rejoinInFlight.CompareAndSwap(false, true) {
			logger.Printf("lithe-watchdog: gateway unreachable for %s (uptime=%ds); triggering Wi-Fi rejoin", now.Sub(lastHealthy).Round(time.Second), uptimeSec)
			go func() {
				defer rejoinInFlight.Store(false)
				triggerSoftRejoin(ctx, cfg, logger)
			}()
		}
	}

	// Non-blocking health check goroutine: if the kernel SDIO/network stack enters D-state
	// and stalls this goroutine, the petter below observes lastHealthy aging out and starves the WDT.
	healthDone := make(chan struct{})
	go func() {
		defer close(healthDone)
		ticker := time.NewTicker(cfg.HealthInterval)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				checkOnce()
			}
		}
	}()

	petTicker := time.NewTicker(petInterval)
	defer petTicker.Stop()

	var lastWriteErrLog time.Time
	for {
		select {
		case <-ctx.Done():
			cleanShutdown = true
			<-healthDone
			logger.Printf("lithe-watchdog: clean shutdown; disarming %s", cfg.DevicePath)
			return nil
		case <-petTicker.C:
			now := time.Now()
			lastHealthy := *healthyAt.Load()
			uptimeSec := currentUptimeSec(startTime, initialUptime)
			action := cfg.Policy.EvaluateHealth(now, lastHealthy, uptimeSec, wpaConfigured.Load(), apActive.Load())
			if action == WatchdogStarve {
				if !starving.Swap(true) {
					msg := fmt.Sprintf("lithe-watchdog: Wi-Fi/SDIO unrecoverable for %s at uptime=%ds; stopping keepalive for hardware reset",
						now.Sub(lastHealthy).Round(time.Second), uptimeSec)
					logger.Println(msg)
					recordLastRebootReason(cfg.LastRebootLogPath, msg, logger)
					go syscall.Sync()
				}
				continue
			}
			if starving.Swap(false) {
				logger.Printf("lithe-watchdog: connectivity recovered; resuming keepalive")
			}
			if _, err := file.Write([]byte{'1'}); err != nil {
				if time.Since(lastWriteErrLog) >= 15*time.Second {
					logger.Printf("lithe-watchdog: keepalive write failed: %v", err)
					lastWriteErrLog = time.Now()
				}
			}
		}
	}
}

func configureWatchdogTimeout(fd uintptr, logger *log.Logger) int {
	var cur int32
	_, _, errno := syscall.Syscall(syscall.SYS_IOCTL, fd, wdiocGetTimeout, uintptr(unsafe.Pointer(&cur)))
	if errno == 0 && cur >= minTimeout {
		return int(cur)
	}
	want := desiredTimeout
	_, _, setErr := syscall.Syscall(syscall.SYS_IOCTL, fd, wdiocSetTimeout, uintptr(unsafe.Pointer(&want)))
	if setErr == 0 {
		var after int32
		_, _, reErr := syscall.Syscall(syscall.SYS_IOCTL, fd, wdiocGetTimeout, uintptr(unsafe.Pointer(&after)))
		if reErr == 0 && after > 0 {
			return int(after)
		}
		if want > 0 {
			return int(want)
		}
	}
	if errno == 0 && cur > 0 {
		logger.Printf("lithe-watchdog: WDIOC_SETTIMEOUT(%ds) unsupported (%v); using driver timeout=%ds", desiredTimeout, setErr, cur)
		return int(cur)
	}
	logger.Printf("lithe-watchdog: timeout ioctls unavailable (get=%v set=%v); using conservative 10s cadence", errno, setErr)
	return 10
}

func readProcUptimeFallback(fallback int) int {
	data, err := os.ReadFile("/proc/uptime")
	if err != nil {
		return fallback
	}
	if sec, ok := ParseProcUptime(data); ok {
		return sec
	}
	return fallback
}

func currentUptimeSec(startTime time.Time, initialUptime int) int {
	est := initialUptime + int(time.Since(startTime).Seconds())
	if read := readProcUptimeFallback(-1); read > est {
		return read
	}
	return est
}

func isWpaConfigured(wpaConfPath string) bool {
	if wpaConfPath == "" {
		return false
	}
	info, err := os.Stat(wpaConfPath)
	return err == nil && info.Size() > 0
}

func isHostapdRunning(ctx context.Context) bool {
	cctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	return exec.CommandContext(cctx, "/bin/busybox", "pidof", "hostapd").Run() == nil
}

func checkGatewayReachable(ctx context.Context, cfg WatchdogConfig) bool {
	routeData, err := os.ReadFile("/proc/net/route")
	if err != nil {
		return false
	}
	gw, ok := ParseProcNetRouteGateway(routeData, cfg.Interface)
	if !ok {
		return false
	}

	budget := cfg.CheckTimeout
	half := budget / 2
	if half < time.Second {
		half = budget
	}

	arpCtx, arpCancel := context.WithTimeout(ctx, half)
	arpErr := exec.CommandContext(arpCtx, "/bin/busybox", "arping", "-c", "1", "-w", "2", "-I", cfg.Interface, gw).Run()
	arpCancel()
	if arpErr == nil {
		return true
	}

	pingCtx, pingCancel := context.WithTimeout(ctx, budget-half)
	pingErr := exec.CommandContext(pingCtx, "/bin/busybox", "ping", "-c", "1", "-W", "2", gw).Run()
	pingCancel()
	return pingErr == nil
}

func triggerSoftRejoin(ctx context.Context, cfg WatchdogConfig, logger *log.Logger) {
	if cfg.NetworkManagerPath == "" {
		return
	}
	cctx, cancel := context.WithTimeout(ctx, cfg.RejoinTimeout)
	defer cancel()
	out, err := exec.CommandContext(cctx, "/bin/busybox", "sh", cfg.NetworkManagerPath, "rejoin").CombinedOutput()
	if err != nil {
		logger.Printf("lithe-watchdog: Wi-Fi soft rejoin error: %v (%s)", err, strings.TrimSpace(string(out)))
		return
	}
	logger.Printf("lithe-watchdog: Wi-Fi soft rejoin finished")
}

func recordLastRebootReason(logPath, msg string, logger *log.Logger) {
	if logPath == "" {
		return
	}
	dirPath := filepath.Dir(logPath)
	if err := os.MkdirAll(dirPath, 0o755); err != nil {
		if logger != nil {
			logger.Printf("lithe-watchdog: mkdir %s failed: %v", dirPath, err)
		}
		return
	}
	f, err := os.OpenFile(logPath, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644)
	if err != nil {
		if logger != nil {
			logger.Printf("lithe-watchdog: open %s failed: %v", logPath, err)
		}
		return
	}
	if _, err := fmt.Fprintf(f, "%s %s\n", time.Now().UTC().Format(time.RFC3339), msg); err != nil && logger != nil {
		logger.Printf("lithe-watchdog: write %s failed: %v", logPath, err)
	}
	if err := f.Sync(); err != nil && logger != nil {
		logger.Printf("lithe-watchdog: sync %s failed: %v", logPath, err)
	}
	_ = f.Close()
	if dir, err := os.Open(dirPath); err == nil {
		if serr := dir.Sync(); serr != nil && logger != nil {
			logger.Printf("lithe-watchdog: sync dir %s failed: %v", dirPath, serr)
		}
		_ = dir.Close()
	} else if logger != nil {
		logger.Printf("lithe-watchdog: open dir %s failed: %v", dirPath, err)
	}
}
