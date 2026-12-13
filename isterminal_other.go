//go:build !linux

package main

import "os"

// isTerminal reports whether f is an interactive terminal. Best-effort on
// non-Linux platforms: treat a character device that is not /dev/null-like as
// a terminal. (A true portable check needs golang.org/x/term; kept stdlib-only
// here since the prompt paths are conveniences, not correctness-critical.)
func isTerminal(f *os.File) bool {
	fi, err := f.Stat()
	if err != nil {
		return false
	}
	return fi.Mode()&os.ModeCharDevice != 0
}
