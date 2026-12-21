//go:build darwin

package main

import (
	"os/exec"
	"strings"

	"golang.org/x/sys/unix"
)

func pathIsMounted(mountpoint string) (bool, error) {
	if listed, err := darwinMountPoints(); err == nil {
		return mountPathListed(mountpoint, listed), nil
	}
	return darwinStatfsIsMountpoint(mountpoint)
}

func darwinMountPoints() ([]string, error) {
	out, err := exec.Command("mount").CombinedOutput()
	if err != nil {
		return nil, err
	}
	var pts []string
	for _, line := range strings.Split(string(out), "\n") {
		if mp := parseDarwinMountLine(line); mp != "" {
			pts = append(pts, mp)
		}
	}
	return pts, nil
}

func parseDarwinMountLine(line string) string {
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

func darwinStatfsIsMountpoint(mountpoint string) (bool, error) {
	for _, cand := range mountPathCandidates(mountpoint) {
		var st unix.Statfs_t
		if err := unix.Statfs(cand, &st); err != nil {
			continue
		}
		mnt := unix.ByteSliceToString(st.Mntonname[:])
		if mountPathListed(cand, []string{mnt}) {
			return true, nil
		}
	}
	return false, nil
}
