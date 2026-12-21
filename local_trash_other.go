//go:build !linux && !darwin && !windows

package main

import "fmt"

func moveToOSTrash(abs string) error {
	return fmt.Errorf("OS trash is not available on this platform")
}
