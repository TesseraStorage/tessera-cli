//go:build linux

package main

import (
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"time"
)

// moveToOSTrash follows the FreeDesktop.org trash specification.
func moveToOSTrash(abs string) error {
	home, err := os.UserHomeDir()
	if err != nil {
		return err
	}
	filesDir := filepath.Join(home, ".local", "share", "Trash", "files")
	infoDir := filepath.Join(home, ".local", "share", "Trash", "info")
	if err := os.MkdirAll(filesDir, 0700); err != nil {
		return err
	}
	if err := os.MkdirAll(infoDir, 0700); err != nil {
		return err
	}
	base := filepath.Base(abs)
	dest := filepath.Join(filesDir, base)
	info := filepath.Join(infoDir, base+".trashinfo")
	for i := 1; ; i++ {
		if _, err := os.Lstat(dest); os.IsNotExist(err) {
			if _, err := os.Lstat(info); os.IsNotExist(err) {
				break
			}
		}
		name := fmt.Sprintf("%s.%d", base, i)
		dest = filepath.Join(filesDir, name)
		info = filepath.Join(infoDir, name+".trashinfo")
		if i > 10000 {
			return fmt.Errorf("too many trash collisions for %s", base)
		}
	}
	payload := fmt.Sprintf("[Trash Info]\nPath=%s\nDeletionDate=%s\n",
		url.PathEscape(abs), time.Now().Format("2006-01-02T15:04:05"))
	if err := os.WriteFile(info, []byte(payload), 0600); err != nil {
		return err
	}
	if err := os.Rename(abs, dest); err != nil {
		_ = os.Remove(info)
		return err
	}
	return nil
}
