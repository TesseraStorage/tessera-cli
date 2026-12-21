//go:build windows

package main

import (
	"strings"

	"golang.org/x/sys/windows"
)

func pathIsMounted(mountpoint string) (bool, error) {
	if drive, ok := windowsDriveRoot(mountpoint); ok {
		mask, err := windows.GetLogicalDrives()
		if err != nil {
			return false, err
		}
		letter := drive[0]
		bit := uint32(1) << (letter - 'A')
		return mask&bit != 0, nil
	}

	for _, cand := range mountPathCandidates(mountpoint) {
		volPath := cand
		if !strings.HasSuffix(volPath, `\`) {
			volPath += `\`
		}
		p, err := windows.UTF16PtrFromString(volPath)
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

// windowsDriveRoot reports whether mountpoint is a drive letter or drive root
// such as Z, Z:, or Z:\. A subdirectory on C: is not itself a mountpoint.
func windowsDriveRoot(mountpoint string) (string, bool) {
	m := strings.TrimSpace(mountpoint)
	if m == "" {
		return "", false
	}
	if len(m) == 1 {
		c := m[0]
		if (c >= 'A' && c <= 'Z') || (c >= 'a' && c <= 'z') {
			return strings.ToUpper(m) + ":", true
		}
		return "", false
	}
	if m[1] != ':' {
		return "", false
	}
	c := m[0]
	if !((c >= 'A' && c <= 'Z') || (c >= 'a' && c <= 'z')) {
		return "", false
	}
	rest := strings.TrimRight(m[2:], `/\`)
	if rest != "" {
		return "", false
	}
	return strings.ToUpper(m[:2]), true
}
