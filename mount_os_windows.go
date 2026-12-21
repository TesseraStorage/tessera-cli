//go:build windows

package main

import (
	"fmt"
	"os"
	"os/exec"
	"strings"
	"syscall"
)

func osMount(protocol, addr, mountpoint string, allowOther bool) error {
	if protocol != "webdav" {
		return fmt.Errorf("Windows mounts use WebDAV. Use --protocol webdav, or pass --webdav-addr to serve without mapping a drive")
	}
	return mountWindowsDrive(mountpoint, addr)
}

func osUnmount(protocol, mountpoint string) error {
	if present, err := pathIsMounted(mountpoint); err == nil && !present {
		return nil
	}
	drive, ok := windowsDriveRoot(mountpoint)
	if !ok {
		drive = windowsDrive(mountpoint)
	}
	cmd := exec.Command("net", "use", drive, "/delete", "/y")
	out, err := cmd.CombinedOutput()
	if err != nil {
		if present, checkErr := pathIsMounted(mountpoint); checkErr == nil && !present {
			return nil
		}
		msg := strings.TrimSpace(string(out))
		if msg == "" {
			msg = err.Error()
		}
		return fmt.Errorf("could not unmount %s: %s", drive, msg)
	}
	return nil
}

func mountWindowsDrive(mountpoint, addr string) error {
	if err := windowsWebDAVPreflight(); err != nil {
		return err
	}
	drive := windowsDrive(mountpoint)
	url := "http://" + addr + "/"
	cmd := exec.Command("net", "use", drive, url)
	out, err := cmd.CombinedOutput()
	if err != nil {
		msg := strings.TrimSpace(string(out))
		if msg == "" {
			msg = err.Error()
		}
		return fmt.Errorf("could not map %s to the Tessera WebDAV share: %s", drive, msg)
	}
	return nil
}

func windowsDrive(mountpoint string) string {
	m := strings.TrimRight(mountpoint, `\/`)
	if len(m) == 1 {
		return strings.ToUpper(m) + ":"
	}
	if len(m) >= 2 && m[1] == ':' {
		return strings.ToUpper(m[:2])
	}
	return m
}

func windowsWebDAVPreflight() error {
	out, err := exec.Command("sc", "query", "WebClient").CombinedOutput()
	text := string(out)
	if err != nil || !strings.Contains(strings.ToUpper(text), "RUNNING") {
		return fmt.Errorf("Windows WebDAV needs the WebClient service running.\n  Start it from an elevated prompt with:  net start WebClient\n  Then run tessera mount again.\n  Or serve without mapping a drive: tessera mount --protocol webdav --webdav-addr 127.0.0.1:8080 Z:")
	}
	reg, err := exec.Command("reg", "query", `HKLM\SYSTEM\CurrentControlSet\Services\WebClient\Parameters`, "/v", "FileSizeLimitInBytes").CombinedOutput()
	if err == nil {
		// Default is 50,000,000 bytes. Warn when the value is still at or below that.
		if strings.Contains(string(reg), "0x2faf080") || strings.Contains(string(reg), "50000000") || strings.Contains(strings.ToLower(string(reg)), "0x2faf080") {
			fmt.Fprintln(os.Stderr, "Note: Windows WebDAV currently limits file size to 50 MB.")
			fmt.Fprintln(os.Stderr, "  To raise the limit, set FileSizeLimitInBytes under")
			fmt.Fprintln(os.Stderr, `  HKLM\SYSTEM\CurrentControlSet\Services\WebClient\Parameters`)
			fmt.Fprintln(os.Stderr, "  to 4294967295, then restart the WebClient service.")
		}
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
	cmd.SysProcAttr = &syscall.SysProcAttr{CreationFlags: 0x00000008} // DETACHED_PROCESS
	if err := cmd.Start(); err != nil {
		return err
	}
	if err := waitForDaemonMount(args, cmd.Process.Pid); err != nil {
		return err
	}
	fmt.Printf("Mount started in the background (pid %d).\n", cmd.Process.Pid)
	return nil
}
