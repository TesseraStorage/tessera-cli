package main

import (
	"path"
	"runtime"
	"strings"
	"unicode"
	"unicode/utf8"

	"golang.org/x/text/unicode/norm"
)

// LocalTrashDir is the staging folder used when the OS trash is unavailable.
// It is a reserved .tessera-* namespace and is never synced.
const LocalTrashDir = ".tessera-trash-local"

// reservedSyncPrefixes are Tessera's own remote namespaces. Sync never
// materialises them as user files and never uploads them.
var reservedSyncPrefixes = []string{
	TrashPrefix,
	VersionsPrefix,
	".tessera-thumbs",
	".tessera-folders",
	LocalTrashDir,
}

// nfcPath returns the NFC form of a slash-separated path so macOS NFD names
// and Linux/Windows NFC names compare as the same file.
func nfcPath(p string) string {
	if p == "" || norm.NFC.IsNormalString(p) {
		return p
	}
	return norm.NFC.String(p)
}

// pathKey is the identity used when matching local and remote paths.
// Unicode is normalised to NFC. On case-insensitive filesystems the key is
// also folded so "Readme.txt" and "README.txt" are the same path.
func pathKey(p string) string {
	p = nfcPath(strings.ReplaceAll(p, `\`, "/"))
	if caseInsensitiveFS() {
		return strings.ToLower(p)
	}
	return p
}

func caseInsensitiveFS() bool {
	return runtime.GOOS == "windows" || runtime.GOOS == "darwin"
}

// isReservedSyncPath reports whether a root-relative path belongs to a
// Tessera internal namespace (.tessera-trash, .tessera-versions, .tessera-tmp-*,
// and any other .tessera-* name).
func isReservedSyncPath(rel string) bool {
	rel = strings.Trim(nfcPath(strings.ReplaceAll(rel, `\`, "/")), "/")
	if rel == "" {
		return false
	}
	for _, part := range strings.Split(rel, "/") {
		if isReservedSyncName(part) {
			return true
		}
	}
	return false
}

func isReservedSyncName(name string) bool {
	name = nfcPath(name)
	if strings.HasPrefix(name, ".tessera-") {
		return true
	}
	for _, ns := range reservedSyncPrefixes {
		if name == ns {
			return true
		}
	}
	return false
}

// windowsReservedNames cannot be created as file or directory names on Windows.
var windowsReservedNames = map[string]bool{
	"CON": true, "PRN": true, "AUX": true, "NUL": true,
	"COM1": true, "COM2": true, "COM3": true, "COM4": true, "COM5": true,
	"COM6": true, "COM7": true, "COM8": true, "COM9": true,
	"LPT1": true, "LPT2": true, "LPT3": true, "LPT4": true, "LPT5": true,
	"LPT6": true, "LPT7": true, "LPT8": true, "LPT9": true,
}

// unsafePathReason reports why a relative path cannot be materialised on this
// machine, or "" when the path is safe.
func unsafePathReason(rel string) string {
	rel = nfcPath(strings.ReplaceAll(rel, `\`, "/"))
	if rel == "" {
		return "empty path"
	}
	if utf8.RuneCountInString(rel) > 1024 || len(rel) > 4096 {
		return "path is too long"
	}
	for _, part := range strings.Split(rel, "/") {
		if part == "" || part == "." || part == ".." {
			return "path contains an empty or relative component"
		}
		if reason := unsafeNameReason(part); reason != "" {
			return reason
		}
	}
	return ""
}

func unsafeNameReason(name string) string {
	if strings.ContainsAny(name, `<>:"|?*`) {
		return "name contains characters that are not allowed on Windows"
	}
	for _, r := range name {
		if r < 32 || r == 127 {
			return "name contains a control character"
		}
	}
	if strings.HasSuffix(name, " ") || strings.HasSuffix(name, ".") {
		return "name ends with a space or a dot"
	}
	base := name
	if i := strings.IndexByte(name, '.'); i > 0 {
		base = name[:i]
	}
	if windowsReservedNames[strings.ToUpper(base)] {
		return "name is reserved on Windows"
	}
	return ""
}

// sanitizeFileToken makes a device or host name safe to embed in a filename
// on Windows, macOS and Linux.
func sanitizeFileToken(s string) string {
	s = nfcPath(strings.TrimSpace(s))
	if s == "" {
		return "device"
	}
	var b strings.Builder
	for _, r := range s {
		switch {
		case r < 32 || r == 127:
			b.WriteByte('-')
		case strings.ContainsRune(`<>:"/\|?*`, r):
			b.WriteByte('-')
		case unicode.IsSpace(r):
			b.WriteByte('-')
		default:
			b.WriteRune(r)
		}
	}
	out := strings.Trim(b.String(), " .-")
	if out == "" {
		return "device"
	}
	if windowsReservedNames[strings.ToUpper(out)] {
		out += "-device"
	}
	if len(out) > 40 {
		out = out[:40]
		out = strings.Trim(out, " .-")
	}
	if out == "" {
		return "device"
	}
	return out
}

// slashRel converts a local relative path to the slash-separated remote form.
func slashRel(rel string) string {
	return nfcPath(path.Clean(strings.ReplaceAll(rel, `\`, "/")))
}
