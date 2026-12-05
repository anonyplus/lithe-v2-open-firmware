//go:build linux

package main

import (
	"time"

	"speakerplatform/internal/bridge"
)

type linuxOTAPort struct {
	port   *bridge.UARTPort
	stream interface {
		Read([]byte) (int, error)
		SetDeadline(time.Time) error
		Close() error
	}
}

func openOTAPort(path string) (otaPort, error) {
	p, err := bridge.OpenUART(path)
	if err != nil {
		return nil, err
	}
	return &linuxOTAPort{
		port:   p,
		stream: p.NewExchangeStream(),
	}, nil
}

func (l *linuxOTAPort) Drain() {
	l.port.Drain()
}

func (l *linuxOTAPort) WriteAll(data []byte, timeout time.Duration) error {
	return l.port.WriteAll(data, timeout)
}

func (l *linuxOTAPort) ReadByteTimeout(timeout time.Duration) (byte, error) {
	_ = l.stream.SetDeadline(time.Now().Add(timeout))
	var b [1]byte
	_, err := l.stream.Read(b[:])
	if err != nil {
		return 0, err
	}
	return b[0], nil
}

func (l *linuxOTAPort) Close() error {
	_ = l.stream.Close()
	return l.port.Close()
}
