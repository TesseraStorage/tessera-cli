//go:build linux

package main

import (
	"context"
	"fmt"
	"os"
	"syscall"

	"github.com/TesseraStorage/tessera-cli/internal/vfs"
	gofs "github.com/hanwen/go-fuse/v2/fs"
	"github.com/hanwen/go-fuse/v2/fuse"
)

type fuseMount struct {
	server *fuse.Server
}

func fuseAvailable() bool {
	f, err := os.OpenFile("/dev/fuse", os.O_RDWR, 0)
	if err != nil {
		return false
	}
	_ = f.Close()
	return true
}

func startFUSE(fs *vfs.FS, mountpoint string, allowOther, readOnly bool) (*fuseMount, error) {
	root := &fuseNode{vfs: fs, path: ""}
	opts := &gofs.Options{
		MountOptions: fuse.MountOptions{
			AllowOther: allowOther,
			FsName:     "tessera",
			Name:       "tessera",
		},
	}
	if readOnly {
		opts.MountOptions.Options = append(opts.MountOptions.Options, "ro")
	}
	server, err := gofs.Mount(mountpoint, root, opts)
	if err != nil {
		return nil, fmt.Errorf("could not mount with FUSE: %w", err)
	}
	return &fuseMount{server: server}, nil
}

func (f *fuseMount) Wait() {
	if f != nil && f.server != nil {
		f.server.Wait()
	}
}

func (f *fuseMount) Close() error {
	if f == nil || f.server == nil {
		return nil
	}
	return f.server.Unmount()
}

type fuseNode struct {
	gofs.Inode
	vfs  *vfs.FS
	path string
}

func (n *fuseNode) child(name string) *fuseNode {
	p := name
	if n.path != "" {
		p = n.path + "/" + name
	}
	return &fuseNode{vfs: n.vfs, path: p}
}

func (n *fuseNode) fillAttr(out *fuse.Attr, info vfs.Info) {
	out.Size = uint64(info.Size)
	out.Mode = uint32(info.Mode)
	if info.Dir {
		out.Mode |= syscall.S_IFDIR
	} else {
		out.Mode |= syscall.S_IFREG
	}
	out.Mtime = uint64(info.ModTime.Unix())
	out.Mtimensec = uint32(info.ModTime.Nanosecond())
}

func (n *fuseNode) Lookup(ctx context.Context, name string, out *fuse.EntryOut) (*gofs.Inode, syscall.Errno) {
	child := n.child(name)
	info, err := n.vfs.Stat(child.path)
	if err != nil {
		return nil, syscall.ENOENT
	}
	n.fillAttr(&out.Attr, info)
	mode := uint32(syscall.S_IFREG)
	if info.Dir {
		mode = syscall.S_IFDIR
	}
	return n.NewInode(ctx, child, gofs.StableAttr{Mode: mode}), 0
}

func (n *fuseNode) Getattr(ctx context.Context, f gofs.FileHandle, out *fuse.AttrOut) syscall.Errno {
	info, err := n.vfs.Stat(n.path)
	if err != nil {
		return syscall.ENOENT
	}
	n.fillAttr(&out.Attr, info)
	return 0
}

func (n *fuseNode) Readdir(ctx context.Context) (gofs.DirStream, syscall.Errno) {
	ents, err := n.vfs.ReadDir(n.path)
	if err != nil {
		return nil, syscall.ENOENT
	}
	list := make([]fuse.DirEntry, 0, len(ents))
	for _, e := range ents {
		mode := uint32(syscall.S_IFREG)
		if e.Dir {
			mode = syscall.S_IFDIR
		}
		list = append(list, fuse.DirEntry{Name: e.Name, Mode: mode})
	}
	return gofs.NewListDirStream(list), 0
}

func (n *fuseNode) Mkdir(ctx context.Context, name string, mode uint32, out *fuse.EntryOut) (*gofs.Inode, syscall.Errno) {
	child := n.child(name)
	if err := n.vfs.Mkdir(child.path); err != nil {
		return nil, fuseErrno(err)
	}
	info, _ := n.vfs.Stat(child.path)
	n.fillAttr(&out.Attr, info)
	return n.NewInode(ctx, child, gofs.StableAttr{Mode: syscall.S_IFDIR}), 0
}

func (n *fuseNode) Create(ctx context.Context, name string, flags uint32, mode uint32, out *fuse.EntryOut) (*gofs.Inode, gofs.FileHandle, uint32, syscall.Errno) {
	child := n.child(name)
	h, err := n.vfs.Open(child.path, os.O_CREATE|os.O_RDWR|os.O_TRUNC, 0644)
	if err != nil {
		return nil, nil, 0, fuseErrno(err)
	}
	info, _ := n.vfs.Stat(child.path)
	n.fillAttr(&out.Attr, info)
	inode := n.NewInode(ctx, child, gofs.StableAttr{Mode: syscall.S_IFREG})
	return inode, &fuseFile{h: h}, 0, 0
}

func (n *fuseNode) Unlink(ctx context.Context, name string) syscall.Errno {
	return fuseErrno(n.vfs.Remove(n.child(name).path))
}

func (n *fuseNode) Rmdir(ctx context.Context, name string) syscall.Errno {
	return fuseErrno(n.vfs.Remove(n.child(name).path))
}

func (n *fuseNode) Rename(ctx context.Context, name string, newParent gofs.InodeEmbedder, newName string, flags uint32) syscall.Errno {
	np, ok := newParent.(*fuseNode)
	if !ok {
		return syscall.EXDEV
	}
	return fuseErrno(n.vfs.Rename(n.child(name).path, np.child(newName).path))
}

func (n *fuseNode) Open(ctx context.Context, flags uint32) (gofs.FileHandle, uint32, syscall.Errno) {
	h, err := n.vfs.Open(n.path, int(flags), 0644)
	if err != nil {
		return nil, 0, fuseErrno(err)
	}
	return &fuseFile{h: h}, 0, 0
}

type fuseFile struct {
	h *vfs.Handle
}

func (f *fuseFile) Read(ctx context.Context, dest []byte, off int64) (fuse.ReadResult, syscall.Errno) {
	n, err := f.h.ReadAt(dest, off)
	if err != nil && n == 0 && err.Error() != "EOF" {
		return nil, fuseErrno(err)
	}
	return fuse.ReadResultData(dest[:n]), 0
}

func (f *fuseFile) Write(ctx context.Context, data []byte, off int64) (uint32, syscall.Errno) {
	n, err := f.h.WriteAt(data, off)
	if err != nil {
		return uint32(n), fuseErrno(err)
	}
	return uint32(n), 0
}

func (f *fuseFile) Flush(ctx context.Context) syscall.Errno {
	if err := f.h.Close(); err != nil {
		return fuseErrno(err)
	}
	return 0
}

func (f *fuseFile) Release(ctx context.Context) syscall.Errno {
	_ = f.h.Close()
	return 0
}

func (f *fuseFile) Getattr(ctx context.Context, out *fuse.AttrOut) syscall.Errno {
	info, err := f.h.Stat()
	if err != nil {
		return syscall.ENOENT
	}
	out.Size = uint64(info.Size)
	out.Mode = syscall.S_IFREG | 0644
	return 0
}

func fuseErrno(err error) syscall.Errno {
	if err == nil {
		return 0
	}
	switch err {
	case vfs.ErrNotFound:
		return syscall.ENOENT
	case vfs.ErrExist:
		return syscall.EEXIST
	case vfs.ErrNotEmpty:
		return syscall.ENOTEMPTY
	case vfs.ErrIsDir:
		return syscall.EISDIR
	case vfs.ErrNotDir:
		return syscall.ENOTDIR
	case vfs.ErrReadOnly, vfs.ErrLowBalance:
		return syscall.EROFS
	default:
		return syscall.EIO
	}
}
