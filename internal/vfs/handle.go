package vfs

import (
	"io"
	"os"
	"sync"
)

// Handle is an open file on the virtual filesystem.
type Handle struct {
	fs       *FS
	path     string
	flag     int
	mu       sync.Mutex
	off      int64
	file     *os.File
	writable bool
	baseID   string
	baseSHA  string
}

// Open opens or creates a file. Directories cannot be opened as files.
func (fs *FS) Open(p string, flag int, perm os.FileMode) (*Handle, error) {
	p, err := CleanPath(p)
	if err != nil || p == "" {
		return nil, ErrInvalid
	}
	write := flag&(os.O_WRONLY|os.O_RDWR|os.O_CREATE|os.O_TRUNC|os.O_APPEND) != 0
	if write {
		if err := fs.writable(); err != nil {
			return nil, err
		}
	}
	if IsReserved(p) {
		return nil, ErrNotFound
	}

	if IsJunk(p) {
		return fs.openJunk(p, flag)
	}

	fs.mu.Lock()
	if _, isDir := fs.dirs[p]; isDir {
		if _, isFile := fs.nodes[p]; !isFile {
			fs.mu.Unlock()
			return nil, ErrIsDir
		}
	}
	n, exists := fs.nodes[p]
	if !exists && flag&os.O_CREATE == 0 {
		fs.mu.Unlock()
		return nil, ErrNotFound
	}
	if !exists {
		n = &node{path: p, mtime: fs.opts.Now()}
		fs.nodes[p] = n
		fs.ensureParentsLocked(p)
	}
	baseID, baseSHA := n.obj.ID, n.obj.SHA256
	needStage := write || n.staging != ""
	staging := n.staging
	fs.mu.Unlock()

	h := &Handle{fs: fs, path: p, flag: flag, writable: write, baseID: baseID, baseSHA: baseSHA}
	if !needStage {
		return h, nil
	}
	unlock := fs.lockPath(p)
	defer unlock()
	fs.mu.Lock()
	if n, ok := fs.nodes[p]; ok {
		staging = n.staging
		baseID, baseSHA = n.obj.ID, n.obj.SHA256
		h.baseID, h.baseSHA = baseID, baseSHA
	}
	fs.mu.Unlock()
	if staging == "" {
		staging = fs.stagingPath(p)
		if err := fs.materialize(p, staging, flag&os.O_TRUNC != 0); err != nil {
			return nil, err
		}
		fs.mu.Lock()
		if cur, ok := fs.nodes[p]; ok {
			cur.staging = staging
		}
		fs.mu.Unlock()
	}
	if err := fs.writeStagingMeta(p, staging, baseID, baseSHA); err != nil {
		return nil, err
	}
	openFlag := os.O_RDWR | os.O_CREATE
	if flag&os.O_TRUNC != 0 {
		openFlag |= os.O_TRUNC
	}
	f, err := os.OpenFile(staging, openFlag, 0600)
	if err != nil {
		return nil, err
	}
	h.file = f
	if flag&os.O_TRUNC != 0 {
		fs.mu.Lock()
		if cur, ok := fs.nodes[p]; ok {
			cur.size = 0
		}
		fs.mu.Unlock()
	}
	if flag&os.O_APPEND != 0 {
		if st, err := f.Stat(); err == nil {
			h.off = st.Size()
			_, _ = f.Seek(h.off, io.SeekStart)
		}
	}
	return h, nil
}

func (fs *FS) openJunk(p string, flag int) (*Handle, error) {
	fs.mu.Lock()
	if _, ok := fs.junk[p]; !ok {
		if flag&os.O_CREATE == 0 {
			fs.mu.Unlock()
			return nil, ErrNotFound
		}
		fs.junk[p] = []byte{}
	}
	fs.mu.Unlock()
	staging := fs.stagingPath("junk:" + p)
	fs.mu.Lock()
	data := fs.junk[p]
	fs.mu.Unlock()
	if flag&os.O_TRUNC != 0 {
		data = nil
	}
	if err := os.WriteFile(staging, data, 0600); err != nil {
		return nil, err
	}
	f, err := os.OpenFile(staging, os.O_RDWR, 0600)
	if err != nil {
		return nil, err
	}
	return &Handle{fs: fs, path: p, flag: flag, writable: flag&(os.O_WRONLY|os.O_RDWR|os.O_CREATE|os.O_TRUNC) != 0, file: f}, nil
}

func (fs *FS) materialize(p, staging string, trunc bool) error {
	if trunc {
		return os.WriteFile(staging, nil, 0600)
	}
	fs.mu.Lock()
	n := fs.nodes[p]
	fs.mu.Unlock()
	if n == nil || n.obj.ID == "" || n.obj.Size == 0 {
		return os.WriteFile(staging, nil, 0600)
	}
	f, err := os.OpenFile(staging, os.O_RDWR|os.O_CREATE|os.O_TRUNC, 0600)
	if err != nil {
		return err
	}
	defer f.Close()
	var off int64
	buf := make([]byte, fs.opts.BlockSize)
	for off < n.obj.Size {
		nr, err := fs.readRemoteAt(n.obj, buf, off)
		if nr > 0 {
			if _, werr := f.Write(buf[:nr]); werr != nil {
				return werr
			}
			off += int64(nr)
		}
		if err == io.EOF {
			break
		}
		if err != nil {
			return err
		}
	}
	return nil
}

func (h *Handle) Read(p []byte) (int, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	n, err := h.readAtLocked(p, h.off)
	h.off += int64(n)
	return n, err
}

func (h *Handle) ReadAt(p []byte, off int64) (int, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.readAtLocked(p, off)
}

func (h *Handle) readAtLocked(p []byte, off int64) (int, error) {
	if h.file != nil {
		return h.file.ReadAt(p, off)
	}
	h.fs.mu.Lock()
	n, ok := h.fs.nodes[h.path]
	h.fs.mu.Unlock()
	if !ok {
		return 0, ErrNotFound
	}
	if n.staging != "" {
		f, err := os.Open(n.staging)
		if err != nil {
			return 0, err
		}
		defer f.Close()
		return f.ReadAt(p, off)
	}
	return h.fs.readRemoteAt(n.obj, p, off)
}

func (h *Handle) Write(p []byte) (int, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if !h.writable || h.file == nil {
		return 0, ErrReadOnly
	}
	n, err := h.file.WriteAt(p, h.off)
	h.off += int64(n)
	h.touchSizeLocked()
	return n, err
}

func (h *Handle) WriteAt(p []byte, off int64) (int, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if !h.writable || h.file == nil {
		return 0, ErrReadOnly
	}
	n, err := h.file.WriteAt(p, off)
	h.touchSizeLocked()
	return n, err
}

func (h *Handle) Seek(offset int64, whence int) (int64, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	var size int64
	if h.file != nil {
		st, err := h.file.Stat()
		if err != nil {
			return 0, err
		}
		size = st.Size()
	} else {
		info, err := h.fs.Stat(h.path)
		if err != nil {
			return 0, err
		}
		size = info.Size
	}
	switch whence {
	case io.SeekStart:
		h.off = offset
	case io.SeekCurrent:
		h.off += offset
	case io.SeekEnd:
		h.off = size + offset
	}
	if h.off < 0 {
		h.off = 0
	}
	if h.file != nil {
		_, _ = h.file.Seek(h.off, io.SeekStart)
	}
	return h.off, nil
}

func (h *Handle) Truncate(size int64) error {
	h.mu.Lock()
	defer h.mu.Unlock()
	if !h.writable || h.file == nil {
		return ErrReadOnly
	}
	if err := h.file.Truncate(size); err != nil {
		return err
	}
	h.touchSizeLocked()
	return nil
}

func (h *Handle) touchSizeLocked() {
	if h.file == nil {
		return
	}
	st, err := h.file.Stat()
	if err != nil {
		return
	}
	if IsJunk(h.path) {
		return
	}
	h.fs.mu.Lock()
	if n, ok := h.fs.nodes[h.path]; ok {
		n.size = st.Size()
		n.mtime = h.fs.opts.Now()
	}
	h.fs.mu.Unlock()
}

// Sync flushes staged bytes to disk without closing the handle.
func (h *Handle) Sync() error {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.file == nil {
		return nil
	}
	return h.file.Sync()
}

func (h *Handle) Close() error {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.file != nil {
		_ = h.file.Sync()
		if IsJunk(h.path) {
			data, _ := os.ReadFile(h.file.Name())
			h.fs.mu.Lock()
			h.fs.junk[h.path] = data
			h.fs.mu.Unlock()
			name := h.file.Name()
			_ = h.file.Close()
			h.file = nil
			_ = os.Remove(name)
			return nil
		}
		_ = h.file.Close()
		h.file = nil
		if h.writable {
			h.fs.scheduleFlush(h.path, h.baseID, h.baseSHA)
		}
	}
	return nil
}

func (h *Handle) Name() string { return h.path }

// Stat returns the current metadata for this open file.
func (h *Handle) Stat() (Info, error) {
	return h.fs.Stat(h.path)
}

// ReadFile is a convenience for adapters that want the whole file.
func (fs *FS) ReadFile(p string) ([]byte, error) {
	h, err := fs.Open(p, os.O_RDONLY, 0)
	if err != nil {
		return nil, err
	}
	defer h.Close()
	info, err := fs.Stat(p)
	if err != nil {
		return nil, err
	}
	buf := make([]byte, info.Size)
	n, err := h.ReadAt(buf, 0)
	if err != nil && err != io.EOF {
		return buf[:n], err
	}
	return buf[:n], nil
}

// WriteFile stages and immediately flushes a whole file.
func (fs *FS) WriteFile(p string, data []byte) error {
	h, err := fs.Open(p, os.O_CREATE|os.O_RDWR|os.O_TRUNC, 0644)
	if err != nil {
		return err
	}
	if _, err := h.Write(data); err != nil {
		_ = h.Close()
		return err
	}
	if err := h.Close(); err != nil {
		return err
	}
	return fs.FlushNow(p)
}
