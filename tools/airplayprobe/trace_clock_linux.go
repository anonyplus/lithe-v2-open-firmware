//go:build linux

package main

import (
	"syscall"
	"unsafe"
)

func rawTraceClock() uint64 {
	const clockMonotonicRaw = 4
	var stamp syscall.Timespec
	_, _, errno := syscall.RawSyscall(syscall.SYS_CLOCK_GETTIME, clockMonotonicRaw, uintptr(unsafe.Pointer(&stamp)), 0)
	if errno != 0 || stamp.Sec < 0 || stamp.Nsec < 0 || stamp.Nsec >= 1_000_000_000 {
		return 0
	}
	return uint64(stamp.Sec)*1_000_000_000 + uint64(stamp.Nsec)
}
