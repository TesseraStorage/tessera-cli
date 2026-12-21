package main

import (
	"hash/fnv"
	"io"
	"os"
	"path"
	"path/filepath"
	"strings"
	"time"

	"github.com/TesseraStorage/tessera-cli/internal/vfs"
	"github.com/go-git/go-billy/v5"
	nfsfile "github.com/willscott/go-nfs/file"
)

// billyFS exposes a vfs.FS through go-billy for the NFSv3 adapter.
type billyFS struct {
	fs *vfs.FS
}

func newBillyFS(fs *vfs.FS) billy.Filesystem {
	return &billyFS{fs: fs}
}

func (b *billyFS) Create(filename string) (billy.File, error) {
	return b.OpenFile(filename, os.O_RDWR|os.O_CREATE|os.O_TRUNC, 0666)
}

func (b *billyFS) Open(filename string) (billy.File, error) {
	return b.OpenFile(filename, os.O_RDONLY, 0)
}

func (b *billyFS) OpenFile(filename string, flag int, perm os.FileMode) (billy.File, error) {
	h, err := b.fs.Open(filename, flag, perm)
	if err != nil {
		return nil, mapVFSErr(err)
	}
	return &billyFile{h: h, name: filename}, nil
}

func (b *billyFS) Stat(filename string) (os.FileInfo, error) {
	info, err := b.fs.Stat(filename)
	if err != nil {
		return nil, mapVFSErr(err)
	}
	return vfsFileInfo{info}, nil
}

func (b *billyFS) Rename(oldpath, newpath string) error {
	return mapVFSErr(b.fs.Rename(oldpath, newpath))
}

func (b *billyFS) Remove(filename string) error {
	return mapVFSErr(b.fs.Remove(filename))
}

func (b *billyFS) Join(elem ...string) string {
	return path.Join(elem...)
}

func (b *billyFS) TempFile(dir, prefix string) (billy.File, error) {
	return nil, billy.ErrNotSupported
}

func (b *billyFS) ReadDir(p string) ([]os.FileInfo, error) {
	ents, err := b.fs.ReadDir(p)
	if err != nil {
		return nil, mapVFSErr(err)
	}
	out := make([]os.FileInfo, 0, len(ents))
	for _, e := range ents {
		out = append(out, vfsFileInfo{e})
	}
	return out, nil
}

func (b *billyFS) MkdirAll(filename string, perm os.FileMode) error {
	filename, err := vfs.CleanPath(filename)
	if err != nil {
		return err
	}
	if filename == "" {
		return nil
	}
	parts := strings.Split(filename, "/")
	cur := ""
	for _, part := range parts {
		if cur == "" {
			cur = part
		} else {
			cur += "/" + part
		}
		if err := b.fs.Mkdir(cur); err != nil && err != vfs.ErrExist {
			if _, statErr := b.fs.Stat(cur); statErr != nil {
				return mapVFSErr(err)
			}
		}
	}
	return nil
}

func (b *billyFS) Lstat(filename string) (os.FileInfo, error) { return b.Stat(filename) }
func (b *billyFS) Symlink(target, link string) error          { return billy.ErrNotSupported }
func (b *billyFS) Readlink(link string) (string, error)       { return "", billy.ErrNotSupported }
func (b *billyFS) Chroot(p string) (billy.Filesystem, error)  { return b, nil }
func (b *billyFS) Root() string                               { return "/" }

type billyFile struct {
	h    *vfs.Handle
	name string
}

func (f *billyFile) Name() string                            { return f.name }
func (f *billyFile) Write(p []byte) (int, error)             { return f.h.Write(p) }
func (f *billyFile) Read(p []byte) (int, error)              { return f.h.Read(p) }
func (f *billyFile) ReadAt(p []byte, off int64) (int, error) { return f.h.ReadAt(p, off) }
func (f *billyFile) Seek(offset int64, whence int) (int64, error) {
	return f.h.Seek(offset, whence)
}
func (f *billyFile) Close() error              { return f.h.Close() }
func (f *billyFile) Lock() error               { return nil }
func (f *billyFile) Unlock() error             { return nil }
func (f *billyFile) Truncate(size int64) error { return f.h.Truncate(size) }

type vfsFileInfo struct{ vfs.Info }

func (v vfsFileInfo) Name() string       { return v.Info.Name }
func (v vfsFileInfo) Size() int64        { return v.Info.Size }
func (v vfsFileInfo) Mode() os.FileMode  { return v.Info.Mode }
func (v vfsFileInfo) ModTime() time.Time { return v.Info.ModTime }
func (v vfsFileInfo) IsDir() bool        { return v.Info.Dir }
func (v vfsFileInfo) Sys() any {
	h := fnv.New64a()
	_, _ = h.Write([]byte(v.Info.Path))
	id := h.Sum64()
	if id == 0 {
		id = 1
	}
	return &nfsfile.FileInfo{Nlink: 1, Fileid: id}
}

func mapVFSErr(err error) error {
	if err == nil {
		return nil
	}
	switch err {
	case vfs.ErrNotFound:
		return os.ErrNotExist
	case vfs.ErrExist:
		return os.ErrExist
	}
	return err
}

var _ = io.EOF
var _ = filepath.Separator
