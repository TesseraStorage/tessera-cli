package main

import (
	"context"
	"io"
	"os"
	"path"
	"strings"
	"time"

	"github.com/TesseraStorage/tessera-cli/internal/vfs"
	"golang.org/x/net/webdav"
)

type webdavFS struct {
	fs *vfs.FS
}

func (w *webdavFS) Mkdir(ctx context.Context, name string, perm os.FileMode) error {
	return mapVFSErr(w.fs.Mkdir(name))
}

func (w *webdavFS) OpenFile(ctx context.Context, name string, flag int, perm os.FileMode) (webdav.File, error) {
	name = strings.TrimPrefix(path.Clean("/"+name), "/")
	if name == "" || name == "." {
		return &webdavDir{fs: w.fs, path: ""}, nil
	}
	info, err := w.fs.Stat(name)
	if err == nil && info.Dir {
		return &webdavDir{fs: w.fs, path: name}, nil
	}
	h, err := w.fs.Open(name, flag, perm)
	if err != nil {
		return nil, mapVFSErr(err)
	}
	return &webdavFile{h: h, fs: w.fs, path: name}, nil
}

func (w *webdavFS) RemoveAll(ctx context.Context, name string) error {
	return mapVFSErr(w.fs.Remove(name))
}

func (w *webdavFS) Rename(ctx context.Context, oldName, newName string) error {
	return mapVFSErr(w.fs.Rename(oldName, newName))
}

func (w *webdavFS) Stat(ctx context.Context, name string) (os.FileInfo, error) {
	info, err := w.fs.Stat(name)
	if err != nil {
		return nil, mapVFSErr(err)
	}
	return vfsFileInfo{info}, nil
}

type webdavFile struct {
	h    *vfs.Handle
	fs   *vfs.FS
	path string
}

func (f *webdavFile) Close() error               { return f.h.Close() }
func (f *webdavFile) Read(p []byte) (int, error) { return f.h.Read(p) }
func (f *webdavFile) Seek(offset int64, whence int) (int64, error) {
	return f.h.Seek(offset, whence)
}
func (f *webdavFile) Write(p []byte) (int, error) { return f.h.Write(p) }
func (f *webdavFile) Readdir(count int) ([]os.FileInfo, error) {
	return nil, vfs.ErrNotDir
}
func (f *webdavFile) Stat() (os.FileInfo, error) {
	info, err := f.fs.Stat(f.path)
	if err != nil {
		return nil, mapVFSErr(err)
	}
	return vfsFileInfo{info}, nil
}

type webdavDir struct {
	fs     *vfs.FS
	path   string
	offset int
	ents   []os.FileInfo
}

func (d *webdavDir) Close() error               { return nil }
func (d *webdavDir) Read(p []byte) (int, error) { return 0, vfs.ErrIsDir }
func (d *webdavDir) Seek(offset int64, whence int) (int64, error) {
	return 0, vfs.ErrIsDir
}
func (d *webdavDir) Write(p []byte) (int, error) { return 0, vfs.ErrIsDir }
func (d *webdavDir) Stat() (os.FileInfo, error) {
	info, err := d.fs.Stat(d.path)
	if err != nil {
		return nil, mapVFSErr(err)
	}
	return vfsFileInfo{info}, nil
}
func (d *webdavDir) Readdir(count int) ([]os.FileInfo, error) {
	if d.ents == nil {
		ents, err := d.fs.ReadDir(d.path)
		if err != nil {
			return nil, mapVFSErr(err)
		}
		d.ents = make([]os.FileInfo, 0, len(ents))
		for _, e := range ents {
			d.ents = append(d.ents, vfsFileInfo{e})
		}
	}
	if d.offset >= len(d.ents) {
		if count > 0 {
			return nil, io.EOF
		}
		return nil, nil
	}
	if count <= 0 {
		out := d.ents[d.offset:]
		d.offset = len(d.ents)
		return out, nil
	}
	end := d.offset + count
	if end > len(d.ents) {
		end = len(d.ents)
	}
	out := d.ents[d.offset:end]
	d.offset = end
	return out, nil
}

var _ = time.Now
