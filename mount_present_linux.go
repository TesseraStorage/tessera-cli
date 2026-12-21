//go:build linux

package main

import (
	"bufio"
	"os"
	"strconv"
	"strings"
)

func pathIsMounted(mountpoint string) (bool, error) {
	listed, err := linuxMountPoints()
	if err != nil {
		return false, err
	}
	return mountPathListed(mountpoint, listed), nil
}

func linuxMountPoints() ([]string, error) {
	if pts, err := readMountinfo("/proc/self/mountinfo"); err == nil {
		return pts, nil
	}
	return readProcMounts("/proc/mounts")
}

func readMountinfo(path string) ([]string, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()

	var out []string
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		fields := strings.Fields(sc.Text())
		// mountinfo: id parent major:minor root mountpoint ...
		if len(fields) < 5 {
			continue
		}
		out = append(out, unescapeMountField(fields[4]))
	}
	return out, sc.Err()
}

func readProcMounts(path string) ([]string, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()

	var out []string
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		fields := strings.Fields(sc.Text())
		if len(fields) < 2 {
			continue
		}
		out = append(out, unescapeMountField(fields[1]))
	}
	return out, sc.Err()
}

func unescapeMountField(s string) string {
	if !strings.Contains(s, `\`) {
		return s
	}
	var b strings.Builder
	b.Grow(len(s))
	for i := 0; i < len(s); i++ {
		if s[i] == '\\' && i+3 < len(s) {
			n, err := strconv.ParseUint(s[i+1:i+4], 8, 8)
			if err == nil {
				b.WriteByte(byte(n))
				i += 3
				continue
			}
		}
		b.WriteByte(s[i])
	}
	return b.String()
}
