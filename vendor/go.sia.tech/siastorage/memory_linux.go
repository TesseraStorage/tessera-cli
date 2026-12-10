//go:build linux

package siastorage

import (
	"math"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"golang.org/x/sys/unix"
)

const (
	cgroupV2Root = "/sys/fs/cgroup"
	cgroupV1Root = "/sys/fs/cgroup/memory"
)

func systemMemory() uint64 {
	physical := physicalMemory()
	if physical == 0 {

		return 0
	}

	if limit := cgroupMemoryLimit(); limit > 0 && limit < physical {
		return limit
	}
	return physical
}

func physicalMemory() uint64 {
	var info unix.Sysinfo_t
	if err := unix.Sysinfo(&info); err != nil {
		return 0
	}
	unit := uint64(info.Unit)
	if unit == 0 {
		unit = 1
	}
	total := uint64(info.Totalram)
	if total > math.MaxUint64/unit {
		return math.MaxUint64
	}
	return total * unit
}

func cgroupMemoryLimit() uint64 {
	data, err := os.ReadFile("/proc/self/cgroup")
	if err != nil {
		return 0
	}
	v2Path, v1Path := cgroupPaths(string(data))

	var limit uint64
	for _, filename := range []string{
		filepath.Join(cgroupV2Root, "memory.max"),
		cgroupFile(cgroupV2Root, v2Path, "memory.max"),
		filepath.Join(cgroupV1Root, "memory.limit_in_bytes"),
		cgroupFile(cgroupV1Root, v1Path, "memory.limit_in_bytes"),
	} {
		if l := readMemoryLimit(filename); l > 0 && (limit == 0 || l < limit) {
			limit = l
		}
	}
	return limit
}

func cgroupPaths(data string) (v2, v1 string) {
	for line := range strings.Lines(data) {

		parts := strings.SplitN(strings.TrimSpace(line), ":", 3)
		if len(parts) != 3 {
			continue
		}
		switch {
		case parts[0] == "0" && parts[1] == "":
			v2 = parts[2]
		case commaListContains(parts[1], "memory"):
			v1 = parts[2]
		}
	}
	return v2, v1
}

func cgroupFile(root, cgroupPath, name string) string {
	if cgroupPath == "" {
		return ""
	}
	filename := filepath.Join(root, cgroupPath, name)

	if !strings.HasPrefix(filename, root+"/") {
		return ""
	}
	return filename
}

func readMemoryLimit(filename string) uint64 {
	if filename == "" {
		return 0
	}
	data, err := os.ReadFile(filename)
	if err != nil {
		return 0
	}
	limit, err := strconv.ParseUint(strings.TrimSpace(string(data)), 10, 64)
	if err != nil {
		return 0
	}
	return limit
}

func commaListContains(list, value string) bool {
	for item := range strings.SplitSeq(list, ",") {
		if item == value {
			return true
		}
	}
	return false
}
