//go:build linux

package main

import (
	"os"
	"syscall"
	"unsafe"
)

// isTerminal reports whether f is an interactive terminal (true tty), not
// merely a character device like /dev/null.
func isTerminal(f *os.File) bool {
	var termios [64]byte
	_, _, errno := syscall.Syscall6(syscall.SYS_IOCTL, f.Fd(),
		syscall.TCGETS, uintptr(unsafe.Pointer(&termios[0])), 0, 0, 0)
	return errno == 0
}
