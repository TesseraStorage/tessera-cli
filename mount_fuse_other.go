//go:build !linux

package main

import (
	"fmt"

	"github.com/TesseraStorage/tessera-cli/internal/vfs"
)

type fuseMount struct{}

func fuseAvailable() bool { return false }

func startFUSE(fs *vfs.FS, mountpoint string, allowOther, readOnly bool) (*fuseMount, error) {
	return nil, fmt.Errorf("FUSE mounts are available on Linux. On this system use --protocol nfs or --protocol webdav")
}

func (f *fuseMount) Wait() {}

func (f *fuseMount) Close() error { return nil }
