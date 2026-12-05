//go:build !linux

package control

import "errors"

// OpenUARTBridge is only supported on Linux targets with /dev/ttyS* UARTs.
func OpenUARTBridge(string) (*UARTBridge, error) {
	return nil, errors.New("physical UART bridge is only supported on Linux")
}

type UARTBridge struct{ SimulatedBridge }

func (b *UARTBridge) Close() error { return nil }
