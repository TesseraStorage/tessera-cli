package main

import (
	"fmt"
	"strings"
)

// nfsMountOptions returns the NFSv3 mount option string for goos.
// macOS uses "nolocks"; the Linux kernel uses "nolock" and, without
// mount.nfs, also needs addr=127.0.0.1 for a kernel mount(2).
func nfsMountOptions(goos, port string) string {
	if goos == "darwin" {
		return fmt.Sprintf("vers=3,tcp,port=%s,mountport=%s,nolocks,soft,locallocks,nfc", port, port)
	}
	return fmt.Sprintf("vers=3,tcp,addr=127.0.0.1,port=%s,mountport=%s,nolock,soft,nfsvers=3,noacl", port, port)
}

func nfsMountPrivilegeHint(msg string) string {
	lower := strings.ToLower(msg)
	switch {
	case strings.Contains(lower, "must be superuser"),
		strings.Contains(lower, "operation not permitted"),
		strings.Contains(lower, "permission denied"),
		strings.Contains(lower, "only root"),
		strings.Contains(lower, "not permitted"):
		return "NFS mounts need administrator rights. Use --protocol fuse (no root needed) or run the mount with sudo."
	default:
		return ""
	}
}
