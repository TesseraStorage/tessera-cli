//go:build windows

package main

import (
	"strings"

	"golang.org/x/sys/windows"
)

func pathIsMounted(mountpoint string) (bool, error) {
	drive := windowsDrive(mountpoint)
	if len(drive) == 2 && drive[1] == ':' {
		mask, err := windows.GetLogicalDrives()
		if err != nil {
			return false, err
		}
		letter := drive[0]
		if letter >= 'a' && letter <= 'z' {
			letter -= 'a' - 'A'
		}
		if letter < 'A' || letter > 'Z' {
			return false, nil
		}
		bit := uint32(1) << (letter - 'A')
		return mask&bit != 0, nil
	}

	for _, cand := range mountPathCandidates(mountpoint) {
		p, err := windows.UTF16PtrFromString(cand)
		if err != nil {
			continue
		}
		var vol [windows.MAX_PATH + 1]uint16
		if err := windows.GetVolumeNameForVolumeMountPoint(p, &vol[0], uint32(len(vol))); err == nil {
			name := windows.UTF16ToString(vol[:])
			if strings.TrimSpace(name) != "" {
				return true, nil
			}
		}
	}
	return false, nil
}
