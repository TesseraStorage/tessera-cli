//go:build unix

package main

import (
	"fmt"
	"os"
	"os/exec"
	"runtime"
	"strings"
	"syscall"
)

func osMount(protocol, addr, mountpoint string, allowOther bool) error {
	switch protocol {
	case "nfs":
		return mountNFS(addr, mountpoint)
	case "fuse":
		return nil // FUSE mounts itself
	case "webdav":
		return fmt.Errorf("WebDAV drive letters are a Windows feature. On this system use --protocol nfs or --protocol fuse, or open the WebDAV address with --webdav-addr")
	default:
		return fmt.Errorf("unknown mount protocol %s", protocol)
	}
}

func osUnmount(protocol, mountpoint string) error {
	switch protocol {
	case "fuse":
		return unmountFUSE(mountpoint)
	default:
		return unmountGeneric(mountpoint)
	}
}

func unmountAlreadyDetached(mountpoint string) bool {
	present, err := pathIsMounted(mountpoint)
	return err == nil && !present
}

func mountNFS(addr, mountpoint string) error {
	port := nfsPort(addr)
	opts := nfsMountOptions(runtime.GOOS, port)
	var cmd *exec.Cmd
	if runtime.GOOS == "darwin" {
		cmd = exec.Command("mount_nfs", "-o", opts, "127.0.0.1:/", mountpoint)
	} else {
		cmd = exec.Command("mount", "-t", "nfs", "-o", opts, "127.0.0.1:/", mountpoint)
	}
	out, err := cmd.CombinedOutput()
	if err != nil {
		msg := strings.TrimSpace(string(out))
		if msg == "" {
			msg = err.Error()
		}
		if hint := nfsMountPrivilegeHint(msg); hint != "" {
			return fmt.Errorf("could not mount the Tessera NFS share: %s. %s", msg, hint)
		}
		return fmt.Errorf("could not mount the Tessera NFS share: %s", msg)
	}
	return nil
}

func unmountFUSE(mountpoint string) error {
	if unmountAlreadyDetached(mountpoint) {
		return nil
	}
	var last error
	for _, bin := range []string{"fusermount3", "fusermount"} {
		if _, err := exec.LookPath(bin); err == nil {
			if out, err := exec.Command(bin, "-u", mountpoint).CombinedOutput(); err == nil {
				return nil
			} else {
				last = fmt.Errorf("%s -u %s: %s", bin, mountpoint, strings.TrimSpace(string(out)))
			}
			if unmountAlreadyDetached(mountpoint) {
				return nil
			}
			if out, err := exec.Command(bin, "-uz", mountpoint).CombinedOutput(); err == nil {
				return nil
			} else if last == nil {
				last = fmt.Errorf("%s -uz %s: %s", bin, mountpoint, strings.TrimSpace(string(out)))
			}
			if unmountAlreadyDetached(mountpoint) {
				return nil
			}
		}
	}
	if err := unmountGeneric(mountpoint); err == nil {
		return nil
	} else if last == nil {
		last = err
	}
	if unmountAlreadyDetached(mountpoint) {
		return nil
	}
	cmd := exec.Command("umount", "-l", mountpoint)
	if out, err := cmd.CombinedOutput(); err == nil {
		return nil
	} else if last == nil {
		msg := strings.TrimSpace(string(out))
		if msg == "" {
			msg = err.Error()
		}
		last = fmt.Errorf("could not unmount %s: %s", mountpoint, msg)
	}
	if unmountAlreadyDetached(mountpoint) {
		return nil
	}
	return last
}

func unmountGeneric(mountpoint string) error {
	if unmountAlreadyDetached(mountpoint) {
		return nil
	}
	var cmd *exec.Cmd
	if runtime.GOOS == "darwin" {
		cmd = exec.Command("diskutil", "unmount", mountpoint)
		if out, err := cmd.CombinedOutput(); err == nil {
			return nil
		} else {
			_ = out
		}
		if unmountAlreadyDetached(mountpoint) {
			return nil
		}
	}
	cmd = exec.Command("umount", mountpoint)
	out, err := cmd.CombinedOutput()
	if err != nil {
		if unmountAlreadyDetached(mountpoint) {
			return nil
		}
		msg := strings.TrimSpace(string(out))
		if msg == "" {
			msg = err.Error()
		}
		return fmt.Errorf("could not unmount %s: %s", mountpoint, msg)
	}
	return nil
}

func daemonize(args []string) error {
	exe, err := os.Executable()
	if err != nil {
		return err
	}
	cmd := exec.Command(exe, args...)
	cmd.Stdout = os.Stdout
	cmd.Stderr = os.Stderr
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	if err := cmd.Start(); err != nil {
		return err
	}
	if err := waitForDaemonMount(args, cmd.Process.Pid); err != nil {
		return err
	}
	fmt.Printf("Mount started in the background (pid %d).\n", cmd.Process.Pid)
	return nil
}
