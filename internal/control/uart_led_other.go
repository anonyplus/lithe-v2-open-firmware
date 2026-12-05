//go:build !linux

package control

import "speakerplatform/internal/indicator"

// NewLEDActuator returns nil on non-Linux hosts where physical /dev/ttyS0 is absent.
func NewLEDActuator(_ Backend) indicator.Actuator {
	return nil
}
