package main

import (
	"fmt"
	"os"
	"path/filepath"
	"time"
)

// moveLocalToTrash removes abs from the sync folder without destroying it.
// The OS trash / recycle bin is tried first. When that is unavailable
// (headless Linux without a trash, permission errors), the file is moved
// into <root>/.tessera-trash-local so a later recovery is still possible.
func moveLocalToTrash(abs, root string) error {
	if abs == "" {
		return fmt.Errorf("missing local path")
	}
	if _, err := os.Lstat(abs); err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return err
	}
	if err := moveToOSTrash(abs); err == nil {
		return nil
	}
	return moveToStagingTrash(abs, root)
}

func moveToStagingTrash(abs, root string) error {
	if root == "" {
		root = filepath.Dir(abs)
	}
	rel, err := filepath.Rel(root, abs)
	if err != nil || rel == ".." || len(rel) >= 3 && rel[:3] == ".."+string(os.PathSeparator) {
		rel = filepath.Base(abs)
	}
	stamp := time.Now().UTC().Format("20060102-150405")
	dest := filepath.Join(root, LocalTrashDir, stamp, rel)
	if err := os.MkdirAll(filepath.Dir(dest), 0700); err != nil {
		return err
	}
	if _, err := os.Lstat(dest); err == nil {
		dest = dest + "-" + randomHex(4)
	}
	if err := os.Rename(abs, dest); err != nil {
		// Cross-device rename can fail; copy then remove so data is never lost
		// because the staging folder lives on another volume.
		in, openErr := os.Open(abs)
		if openErr != nil {
			return err
		}
		_, copyErr := copyFileAtomic(dest, in, 0644)
		in.Close()
		if copyErr != nil {
			return copyErr
		}
		return os.Remove(abs)
	}
	return nil
}
