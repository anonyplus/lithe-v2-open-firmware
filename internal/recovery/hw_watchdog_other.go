//go:build !linux

package recovery

import (
	"context"
	"errors"
	"log"
)

// RunHardwareWatchdog is only supported on Linux devices exposing /dev/watchdog.
func RunHardwareWatchdog(_ context.Context, _ WatchdogConfig, _ *log.Logger) error {
	return errors.New("hardware watchdog is only supported on linux")
}
