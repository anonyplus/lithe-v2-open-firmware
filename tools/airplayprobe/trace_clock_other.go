//go:build !linux

package main

func rawTraceClock() uint64 { return 0 }
