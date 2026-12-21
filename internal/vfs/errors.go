package vfs

import "errors"

var (
	errEscape     = errors.New("path escapes the mount")
	ErrNotFound   = errors.New("no such file or directory")
	ErrExist      = errors.New("file exists")
	ErrNotEmpty   = errors.New("directory not empty")
	ErrIsDir      = errors.New("is a directory")
	ErrNotDir     = errors.New("not a directory")
	ErrReadOnly   = errors.New("this mount is read-only")
	ErrLowBalance = errors.New("uploads paused: the account balance is too low. Reads still work. Top up with 'tessera topup'")
	ErrInvalid    = errors.New("invalid path")
)
