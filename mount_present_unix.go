//go:build unix && !linux && !darwin

package main

import (
	"os"
	"os/exec"
	"strings"
)

func pathIsMounted(mountpoint string) (bool, error) {
	if _, err := os.Stat("/proc/mounts"); err == nil {
		listed, err := readProcMounts("/proc/mounts")
		if err != nil {
			return false, err
		}
		return mountPathListed(mountpoint, listed), nil
	}
	out, err := exec.Command("mount").CombinedOutput()
	if err != nil {
		return false, err
	}
	var pts []string
	for _, line := range strings.Split(string(out), "\n") {
		fields := strings.Fields(line)
		if len(fields) >= 3 && fields[1] == "on" {
			pts = append(pts, fields[2])
			continue
		}
		if mp := parseGenericMountLine(line); mp != "" {
			pts = append(pts, mp)
		}
	}
	return mountPathListed(mountpoint, pts), nil
}

func parseGenericMountLine(line string) string {
	const sep = " on "
	i := strings.Index(line, sep)
	if i < 0 {
		return ""
	}
	rest := line[i+len(sep):]
	if j := strings.LastIndex(rest, " ("); j >= 0 {
		rest = rest[:j]
	}
	return strings.TrimSpace(rest)
}

func readProcMounts(path string) ([]string, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var out []string
	for _, line := range strings.Split(string(data), "\n") {
		fields := strings.Fields(line)
		if len(fields) < 2 {
			continue
		}
		out = append(out, fields[1])
	}
	return out, nil
}
