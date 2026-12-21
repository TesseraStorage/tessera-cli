//go:build darwin

package main

import (
	"fmt"
	"os"
	"path/filepath"
)

func moveToOSTrash(abs string) error {
	home, err := os.UserHomeDir()
	if err != nil {
		return err
	}
	trash := filepath.Join(home, ".Trash")
	if err := os.MkdirAll(trash, 0700); err != nil {
		return err
	}
	base := filepath.Base(abs)
	dest := filepath.Join(trash, base)
	for i := 1; ; i++ {
		if _, err := os.Lstat(dest); os.IsNotExist(err) {
			break
		}
		dest = filepath.Join(trash, fmt.Sprintf("%s %d", base, i))
		if i > 10000 {
			return fmt.Errorf("too many trash collisions for %s", base)
		}
	}
	return os.Rename(abs, dest)
}
