//go:build windows

package main

import (
	"fmt"
	"syscall"
	"unsafe"

	"golang.org/x/sys/windows"
)

const (
	foDelete          = 3
	fofSilent         = 0x0004
	fofNoConfirmation = 0x0010
	fofAllowUndo      = 0x0040
	fofNoErrorUI      = 0x0400
)

type shFileOpStruct struct {
	hwnd                  uintptr
	wFunc                 uint32
	pFrom                 *uint16
	pTo                   *uint16
	fFlags                uint16
	fAnyOperationsAborted int32
	hNameMappings         uintptr
	lpszProgressTitle     *uint16
}

// moveToOSTrash sends the file to the Recycle Bin via SHFileOperationW.
func moveToOSTrash(abs string) error {
	from, err := windows.UTF16FromString(abs)
	if err != nil {
		return err
	}
	// SHFileOperation requires a double-null-terminated list.
	from = append(from, 0)
	op := shFileOpStruct{
		wFunc:  foDelete,
		pFrom:  &from[0],
		fFlags: fofAllowUndo | fofNoConfirmation | fofSilent | fofNoErrorUI,
	}
	shell32 := windows.NewLazySystemDLL("shell32.dll")
	proc := shell32.NewProc("SHFileOperationW")
	r, _, callErr := proc.Call(uintptr(unsafe.Pointer(&op)))
	if r != 0 {
		if callErr != syscall.Errno(0) {
			return fmt.Errorf("recycle bin: %w", callErr)
		}
		return fmt.Errorf("recycle bin: SHFileOperation returned %d", r)
	}
	if op.fAnyOperationsAborted != 0 {
		return fmt.Errorf("recycle bin: operation aborted")
	}
	return nil
}
