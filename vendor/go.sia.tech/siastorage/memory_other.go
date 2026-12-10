//go:build !linux && !darwin && !dragonfly && !freebsd && !netbsd && !openbsd && !windows

package siastorage

func systemMemory() uint64 { return 0 }
