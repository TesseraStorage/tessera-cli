//go:build !windows

package main

import (
	"os"
	"syscall"
)

// processAlive reports whether a pid is alive. Signal 0 performs error
// checking without delivering anything.
func processAlive(pid int) bool {
	if pid <= 0 {
		return false
	}
	proc, err := os.FindProcess(pid)
	if err != nil {
		return false
	}
	return proc.Signal(syscall.Signal(0)) == nil
}
