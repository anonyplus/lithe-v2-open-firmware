//go:build !linux

package bluetooth

import "context"

// ServeHCIPairing is a no-op on non-Linux hosts.
func ServeHCIPairing(ctx context.Context, _ uint16, _ string, _ func()) error {
	<-ctx.Done()
	return ctx.Err()
}
