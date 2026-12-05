//go:build !linux

package main

import "errors"

func openOTAPort(path string) (otaPort, error) {
	return nil, errors.New("mcu-ota UART transport is only supported on Linux")
}
