//go:build !linux

package bluetooth

// ConfigureHCIRadio is a no-op on non-Linux hosts.
func ConfigureHCIRadio(_ uint16, _ string, _ bool) error {
	return nil
}
