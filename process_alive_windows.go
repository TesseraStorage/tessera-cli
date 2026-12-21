//go:build windows

package main

import (
	"os"
	"time"

	"golang.org/x/sys/windows"
)

const stillActive = 259

// processAlive reports whether a pid is alive. Windows cannot use signal 0,
// so this opens the process and checks that it has not exited.
func processAlive(pid int) bool {
	if pid <= 0 {
		return false
	}
	handle, err := windows.OpenProcess(windows.PROCESS_QUERY_LIMITED_INFORMATION, false, uint32(pid))
	if err != nil {
		return false
	}
	defer windows.CloseHandle(handle)
	var code uint32
	if err := windows.GetExitCodeProcess(handle, &code); err != nil {
		return false
	}
	return code == stillActive
}

// removeLockFile deletes a lock file. Windows refuses to delete a file while
// another handle is open, so a concurrent reader can make the first attempt
// fail. Retry briefly so the lock cannot stick after the holder releases it.
func removeLockFile(path string) error {
	var err error
	for i := 0; i < 50; i++ {
		err = os.Remove(path)
		if err == nil || os.IsNotExist(err) {
			return nil
		}
		time.Sleep(10 * time.Millisecond)
	}
	return err
}
