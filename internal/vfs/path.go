package vfs

import (
	"path"
	"strings"
	"unicode"
	"unicode/utf8"

	"golang.org/x/text/unicode/norm"
)

func nfc(p string) string {
	if p == "" || norm.NFC.IsNormalString(p) {
		return p
	}
	return norm.NFC.String(p)
}

// CleanPath turns an adapter path into a slash-separated relative path.
// The mount root is "".
func CleanPath(p string) (string, error) {
	p = nfc(strings.ReplaceAll(p, `\`, "/"))
	depth := 0
	for _, part := range strings.Split(p, "/") {
		if part == "" || part == "." {
			continue
		}
		if part == ".." {
			depth--
			if depth < 0 {
				return "", errEscape
			}
			continue
		}
		depth++
	}
	p = strings.TrimPrefix(path.Clean("/"+p), "/")
	if p == "." {
		return "", nil
	}
	return p, nil
}

func joinPath(dir, name string) string {
	if dir == "" {
		return name
	}
	return dir + "/" + name
}

func parentPath(p string) string {
	if p == "" {
		return ""
	}
	d := path.Dir(p)
	if d == "." {
		return ""
	}
	return d
}

func baseName(p string) string {
	if p == "" {
		return ""
	}
	return path.Base(p)
}

// IsReserved reports a Tessera internal namespace (.tessera-*).
func IsReserved(p string) bool {
	p, err := CleanPath(p)
	if err != nil || p == "" {
		return false
	}
	for _, part := range strings.Split(p, "/") {
		if strings.HasPrefix(part, ".tessera-") {
			return true
		}
	}
	return false
}

// IsJunk reports OS metadata that Finder and Explorer write and that must
// never be uploaded.
func IsJunk(p string) bool {
	name := baseName(p)
	if name == "" {
		name = p
	}
	switch name {
	case ".DS_Store", "Thumbs.db", "desktop.ini", ".localized":
		return true
	}
	if strings.HasPrefix(name, "._") {
		return true
	}
	return false
}

func folderPlaceholder(dir string) string {
	dir = strings.Trim(dir, "/")
	if dir == "" {
		return FoldersPrefix
	}
	return FoldersPrefix + "/" + dir
}

func dirFromPlaceholder(p string) (string, bool) {
	if p == FoldersPrefix {
		return "", true
	}
	if strings.HasPrefix(p, FoldersPrefix+"/") {
		return strings.TrimPrefix(p, FoldersPrefix+"/"), true
	}
	return "", false
}

func trashPath(sha, orig string) string {
	sum := sha
	if len(sum) > 8 {
		sum = sum[:8]
	}
	if sum == "" {
		sum = "unknown"
	}
	return path.Join(TrashPrefix, sum, orig)
}

func sanitizeDevice(s string) string {
	s = nfc(strings.TrimSpace(s))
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
	if len(out) > 40 {
		out = strings.Trim(out[:40], " .-")
	}
	if out == "" {
		return "device"
	}
	return out
}

// ConflictName builds "name (conflict <device> <YYYY-MM-DD>).ext".
func ConflictName(name, device, day string, n int) string {
	device = sanitizeDevice(device)
	ext := path.Ext(name)
	stem := strings.TrimSuffix(name, ext)
	if n <= 1 {
		return stem + " (conflict " + device + " " + day + ")" + ext
	}
	return stem + " (conflict " + device + " " + day + " " + itoa(n) + ")" + ext
}

func itoa(n int) string {
	if n == 0 {
		return "0"
	}
	var buf [20]byte
	i := len(buf)
	for n > 0 {
		i--
		buf[i] = byte('0' + n%10)
		n /= 10
	}
	return string(buf[i:])
}

func validName(name string) bool {
	if name == "" || name == "." || name == ".." {
		return false
	}
	if utf8.RuneCountInString(name) > 255 {
		return false
	}
	return !strings.ContainsAny(name, "/\\")
}
