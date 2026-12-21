package main

import (
	"path/filepath"
	"runtime"
	"strings"
)

// mountPresent reports whether mountpoint is currently a kernel mount.
// Tests may replace this to simulate a still-attached mount.
var mountPresent = pathIsMounted

// unmountOS detaches a kernel mount. Tests may replace this to force a
// detach failure while the mount is still present.
var unmountOS = osUnmount

func mountPathCandidates(p string) []string {
	if p == "" {
		return nil
	}
	var out []string
	add := func(s string) {
		s = strings.TrimRight(s, `/\`)
		if s == "" {
			s = string(filepath.Separator)
		}
		s = filepath.Clean(s)
		for _, existing := range out {
			if mountPathsEqual(existing, s) {
				return
			}
		}
		out = append(out, s)
	}
	add(p)
	if abs, err := filepath.Abs(p); err == nil {
		add(abs)
		if resolved, err := filepath.EvalSymlinks(abs); err == nil {
			add(resolved)
		}
	}
	return out
}

func mountPathsEqual(a, b string) bool {
	a = filepath.Clean(a)
	b = filepath.Clean(b)
	if runtime.GOOS == "windows" {
		return strings.EqualFold(a, b)
	}
	return a == b
}

func mountPathListed(mountpoint string, listed []string) bool {
	cands := mountPathCandidates(mountpoint)
	if len(cands) == 0 {
		return false
	}
	for _, entry := range listed {
		entryCands := mountPathCandidates(entry)
		if len(entryCands) == 0 {
			entryCands = []string{filepath.Clean(entry)}
		}
		for _, cand := range cands {
			for _, listedCand := range entryCands {
				if mountPathsEqual(cand, listedCand) {
					return true
				}
			}
		}
	}
	return false
}

func anyMountPresent(paths ...string) (bool, error) {
	var firstErr error
	checked := false
	seen := map[string]bool{}
	for _, p := range paths {
		if p == "" || seen[p] {
			continue
		}
		seen[p] = true
		ok, err := mountPresent(p)
		if err != nil {
			if firstErr == nil {
				firstErr = err
			}
			continue
		}
		checked = true
		if ok {
			return true, nil
		}
	}
	if !checked && firstErr != nil {
		return false, firstErr
	}
	return false, nil
}

func detachTrackedMount(protocol, mountpoint string, aliases ...string) error {
	paths := append([]string{mountpoint}, aliases...)
	present, err := anyMountPresent(paths...)
	if err == nil && !present {
		return nil
	}
	if protocol == "" {
		protocol = "auto"
	}
	detachErr := unmountOS(protocol, mountpoint)
	if detachErr == nil {
		return nil
	}
	still, checkErr := anyMountPresent(paths...)
	if checkErr == nil && !still {
		return nil
	}
	return detachErr
}
