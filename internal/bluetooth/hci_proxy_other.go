//go:build !linux

package bluetooth

import (
	"context"
	"errors"
)

// RunHCIProxy is only supported on Linux.
func RunHCIProxy(_ context.Context, _ uint16, _ string) error {
	return errors.New("bt-hci-proxy requires linux")
}
