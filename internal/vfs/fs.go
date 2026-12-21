package vfs

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"io"
	"os"
	"path"
	"strings"
	"sync"
	"time"
)

// Options configures a mount filesystem.
type Options struct {
	Prefix            string
	CacheDir          string
	StagingDir        string
	CacheSize         int64
	BlockSize         int64
	PollInterval      time.Duration
	Debounce          time.Duration
	ReadOnly          bool
	PersistCache      bool
	Device            string
	Now               func() time.Time
	Log               func(string, ...any)
	IsPaymentRequired PaymentRequired
	CanUpload         func() error
}

// Status is a snapshot of mount health for CLI output.
type Status struct {
	ReadOnly     bool
	WritesPaused bool
	PauseReason  string
	Files        int
	CacheUsed    int64
}

type node struct {
	path    string
	dir     bool
	obj     Object
	junk    bool
	staging string
	size    int64
	mtime   time.Time
}

type pendingWrite struct {
	path     string
	baseID   string
	baseSHA  string
	timer    *time.Timer
	flushing bool
}

// FS is the shared virtual filesystem.
type FS struct {
	store Store
	opts  Options
	cache *Cache

	mu      sync.Mutex
	nodes   map[string]*node
	dirs    map[string]struct{}
	junk    map[string][]byte
	pending map[string]*pendingWrite
	cursor  Cursor
	paused  bool
	pause   string
	closed  bool
	pollWG  sync.WaitGroup
	cancel  context.CancelFunc
}

// New builds an FS, loads the remote listing, and starts event polling.
func New(store Store, opts Options) (*FS, error) {
	if opts.CacheSize <= 0 {
		opts.CacheSize = DefaultCacheSize
	}
	if opts.BlockSize <= 0 {
		opts.BlockSize = DefaultBlockSize
	}
	if opts.PollInterval <= 0 {
		opts.PollInterval = DefaultPollInterval
	}
	if opts.Debounce <= 0 {
		opts.Debounce = DefaultDebounce
	}
	if opts.Now == nil {
		opts.Now = time.Now
	}
	if opts.Device == "" {
		opts.Device = "device"
	}
	if opts.CacheDir == "" {
		opts.CacheDir = os.TempDir() + "/tessera-mount-cache"
	}
	if opts.StagingDir == "" {
		opts.StagingDir = os.TempDir() + "/tessera-mount-staging"
	}
	if err := os.MkdirAll(opts.StagingDir, 0700); err != nil {
		return nil, err
	}
	cache, err := newCache(opts.CacheDir, opts.CacheSize, opts.BlockSize)
	if err != nil {
		return nil, err
	}
	fs := &FS{
		store:   store,
		opts:    opts,
		cache:   cache,
		nodes:   make(map[string]*node),
		dirs:    map[string]struct{}{"": {}},
		junk:    make(map[string][]byte),
		pending: make(map[string]*pendingWrite),
	}
	if err := fs.reload(context.Background()); err != nil {
		return nil, err
	}
	ctx, cancel := context.WithCancel(context.Background())
	fs.cancel = cancel
	fs.pollWG.Add(1)
	go fs.pollLoop(ctx)
	return fs, nil
}

func (fs *FS) logf(format string, args ...any) {
	if fs.opts.Log != nil {
		fs.opts.Log(format, args...)
	}
}

func (fs *FS) remotePath(local string) string {
	prefix := strings.Trim(fs.opts.Prefix, "/")
	if prefix == "" {
		return local
	}
	if local == "" {
		return prefix
	}
	return prefix + "/" + local
}

func (fs *FS) localPath(remote string) (string, bool) {
	prefix := strings.Trim(fs.opts.Prefix, "/")
	remote = strings.Trim(remote, "/")
	if prefix == "" {
		return remote, true
	}
	if remote == prefix {
		return "", true
	}
	if strings.HasPrefix(remote, prefix+"/") {
		return strings.TrimPrefix(remote, prefix+"/"), true
	}
	return "", false
}

func (fs *FS) reload(ctx context.Context) error {
	objs, err := fs.store.List(ctx)
	if err != nil {
		return err
	}
	fs.mu.Lock()
	defer fs.mu.Unlock()
	fs.applyListingLocked(objs)
	return nil
}

func (fs *FS) applyListingLocked(objs []Object) {
	keepStaging := map[string]*node{}
	for p, n := range fs.nodes {
		if n.staging != "" {
			keepStaging[p] = n
		}
	}
	fs.nodes = make(map[string]*node)
	fs.dirs = map[string]struct{}{"": {}}
	for _, obj := range objs {
		fs.ingestLocked(obj)
	}
	for p, n := range keepStaging {
		if cur, ok := fs.nodes[p]; ok {
			cur.staging = n.staging
			cur.size = n.size
			cur.mtime = n.mtime
		} else {
			fs.nodes[p] = n
			fs.ensureParentsLocked(p)
		}
	}
}

func (fs *FS) ingestLocked(obj Object) {
	local, ok := fs.localPath(obj.Path)
	if !ok {
		return
	}
	if dir, isPlace := dirFromPlaceholder(local); isPlace {
		if dir != "" && !IsReserved(dir) {
			fs.dirs[dir] = struct{}{}
			fs.ensureParentsLocked(dir)
		}
		return
	}
	if dir, isPlace := dirFromPlaceholder(obj.Path); isPlace {
		if dir != "" && !IsReserved(dir) {
			fs.dirs[dir] = struct{}{}
			fs.ensureParentsLocked(dir)
		}
		return
	}
	if IsReserved(local) || IsReserved(obj.Path) {
		return
	}
	if IsJunk(local) {
		return
	}
	if local == "" {
		return
	}
	fs.nodes[local] = &node{
		path:  local,
		obj:   obj,
		size:  obj.Size,
		mtime: obj.ModTime,
	}
	fs.ensureParentsLocked(local)
}

func (fs *FS) ensureParentsLocked(p string) {
	for d := parentPath(p); d != ""; d = parentPath(d) {
		fs.dirs[d] = struct{}{}
	}
}

func (fs *FS) pollLoop(ctx context.Context) {
	defer fs.pollWG.Done()
	t := time.NewTicker(fs.opts.PollInterval)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			fs.pollOnce(ctx)
			fs.recoverBalance()
		}
	}
}

func (fs *FS) pollOnce(ctx context.Context) {
	for {
		evs, next, err := fs.store.Events(ctx, fs.cursor, 100)
		if err != nil || len(evs) == 0 {
			if err != nil {
				// Fall back to a full listing if incremental events fail.
				_ = fs.reload(ctx)
			}
			return
		}
		fs.mu.Lock()
		for _, ev := range evs {
			if ev.Deleted {
				fs.dropByIDLocked(ev.Key)
				continue
			}
			if ev.HasInfo {
				fs.dropByIDLocked(ev.Object.ID)
				fs.ingestLocked(ev.Object)
			}
		}
		fs.cursor = next
		fs.mu.Unlock()
		if len(evs) < 100 {
			return
		}
	}
}

func (fs *FS) dropByIDLocked(id string) {
	for p, n := range fs.nodes {
		if n.obj.ID == id && n.staging == "" {
			delete(fs.nodes, p)
		}
	}
}

func (fs *FS) recoverBalance() {
	if fs.opts.CanUpload == nil {
		return
	}
	fs.mu.Lock()
	paused := fs.paused
	fs.mu.Unlock()
	if !paused {
		return
	}
	if err := fs.opts.CanUpload(); err == nil {
		fs.mu.Lock()
		fs.paused = false
		fs.pause = ""
		fs.mu.Unlock()
		fs.logf("Uploads resumed: the account can store files again.")
	}
}

// Refresh pulls the latest listing. Tests use this after remote edits.
func (fs *FS) Refresh(ctx context.Context) error {
	return fs.reload(ctx)
}

// Status reports whether writes are paused.
func (fs *FS) Status() Status {
	fs.mu.Lock()
	defer fs.mu.Unlock()
	return Status{
		ReadOnly:     fs.opts.ReadOnly,
		WritesPaused: fs.paused,
		PauseReason:  fs.pause,
		Files:        len(fs.nodes),
		CacheUsed:    fs.cache.Used(),
	}
}

func (fs *FS) writable() error {
	if fs.opts.ReadOnly {
		return ErrReadOnly
	}
	fs.mu.Lock()
	defer fs.mu.Unlock()
	if fs.paused {
		return ErrLowBalance
	}
	return nil
}

func (fs *FS) noteWriteErr(err error) error {
	if err == nil {
		return nil
	}
	pay := false
	if fs.opts.IsPaymentRequired != nil && fs.opts.IsPaymentRequired(err) {
		pay = true
	} else {
		s := strings.ToLower(err.Error())
		pay = strings.Contains(s, "402") || strings.Contains(s, "insufficient balance") || strings.Contains(s, "top up")
	}
	if pay {
		fs.mu.Lock()
		if !fs.paused {
			fs.paused = true
			fs.pause = ErrLowBalance.Error()
			fs.logf("%s", fs.pause)
		}
		fs.mu.Unlock()
		return ErrLowBalance
	}
	return err
}

// Stat returns metadata for a path.
func (fs *FS) Stat(p string) (Info, error) {
	p, err := CleanPath(p)
	if err != nil {
		return Info{}, ErrInvalid
	}
	fs.mu.Lock()
	defer fs.mu.Unlock()
	return fs.statLocked(p)
}

func (fs *FS) statLocked(p string) (Info, error) {
	if p == "" {
		return Info{Path: "", Name: "/", Dir: true, Mode: 0755, ModTime: fs.opts.Now()}, nil
	}
	if data, ok := fs.junk[p]; ok {
		return Info{Path: p, Name: baseName(p), Size: int64(len(data)), Mode: 0644, ModTime: fs.opts.Now()}, nil
	}
	if n, ok := fs.nodes[p]; ok {
		mode := os.FileMode(0644)
		return Info{Path: p, Name: baseName(p), Size: n.size, Mode: mode, ModTime: n.mtime, ObjectID: n.obj.ID, SHA256: n.obj.SHA256}, nil
	}
	if _, ok := fs.dirs[p]; ok {
		return Info{Path: p, Name: baseName(p), Dir: true, Mode: 0755, ModTime: fs.opts.Now()}, nil
	}
	return Info{}, ErrNotFound
}

// Info is a directory entry.
type Info struct {
	Path     string
	Name     string
	Dir      bool
	Size     int64
	Mode     os.FileMode
	ModTime  time.Time
	ObjectID string
	SHA256   string
}

func (i Info) IsDir() bool { return i.Dir }

// ReadDir lists a directory, hiding reserved namespaces.
func (fs *FS) ReadDir(p string) ([]Info, error) {
	p, err := CleanPath(p)
	if err != nil {
		return nil, ErrInvalid
	}
	fs.mu.Lock()
	defer fs.mu.Unlock()
	if p != "" {
		if _, ok := fs.dirs[p]; !ok {
			if _, isFile := fs.nodes[p]; isFile {
				return nil, ErrNotDir
			}
			return nil, ErrNotFound
		}
	}
	seen := map[string]Info{}
	for d := range fs.dirs {
		if d == "" || parentPath(d) != p {
			continue
		}
		seen[baseName(d)] = Info{Path: d, Name: baseName(d), Dir: true, Mode: 0755, ModTime: fs.opts.Now()}
	}
	for fp, n := range fs.nodes {
		if parentPath(fp) != p {
			continue
		}
		seen[baseName(fp)] = Info{Path: fp, Name: baseName(fp), Size: n.size, Mode: 0644, ModTime: n.mtime, ObjectID: n.obj.ID, SHA256: n.obj.SHA256}
	}
	for jp, data := range fs.junk {
		if parentPath(jp) != p {
			continue
		}
		seen[baseName(jp)] = Info{Path: jp, Name: baseName(jp), Size: int64(len(data)), Mode: 0644, ModTime: fs.opts.Now()}
	}
	out := make([]Info, 0, len(seen))
	for _, info := range seen {
		out = append(out, info)
	}
	return out, nil
}

// Mkdir creates a directory and persists an empty-folder placeholder.
func (fs *FS) Mkdir(p string) error {
	if err := fs.writable(); err != nil {
		return err
	}
	p, err := CleanPath(p)
	if err != nil || p == "" {
		return ErrInvalid
	}
	if IsReserved(p) || IsJunk(p) {
		return nil
	}
	if !validName(baseName(p)) {
		return ErrInvalid
	}
	fs.mu.Lock()
	if _, ok := fs.nodes[p]; ok {
		fs.mu.Unlock()
		return ErrExist
	}
	if _, ok := fs.dirs[p]; ok {
		fs.mu.Unlock()
		return nil
	}
	fs.dirs[p] = struct{}{}
	fs.ensureParentsLocked(p)
	fs.mu.Unlock()

	remote := fs.remotePath(folderPlaceholder(p))
	_, err = fs.store.Upload(context.Background(), remote, bytes.NewReader(nil), 0, fs.opts.Now())
	return fs.noteWriteErr(err)
}

// Remove deletes a file (to trash) or an empty directory.
func (fs *FS) Remove(p string) error {
	if err := fs.writable(); err != nil {
		return err
	}
	p, err := CleanPath(p)
	if err != nil || p == "" {
		return ErrInvalid
	}
	if IsJunk(p) {
		fs.mu.Lock()
		delete(fs.junk, p)
		fs.mu.Unlock()
		return nil
	}
	if IsReserved(p) {
		return ErrNotFound
	}
	fs.mu.Lock()
	if n, ok := fs.nodes[p]; ok {
		obj := n.obj
		staging := n.staging
		delete(fs.nodes, p)
		fs.mu.Unlock()
		if staging != "" {
			_ = os.Remove(staging)
		}
		if obj.ID != "" {
			if err := fs.store.Trash(context.Background(), obj); err != nil {
				return fs.noteWriteErr(err)
			}
			fs.cache.Invalidate(obj.ID)
		}
		return nil
	}
	if _, ok := fs.dirs[p]; ok {
		if fs.dirHasChildrenLocked(p) {
			fs.mu.Unlock()
			return ErrNotEmpty
		}
		delete(fs.dirs, p)
		fs.mu.Unlock()
		return fs.trashPlaceholder(p)
	}
	fs.mu.Unlock()
	return ErrNotFound
}

func (fs *FS) dirHasChildrenLocked(p string) bool {
	prefix := p + "/"
	for d := range fs.dirs {
		if strings.HasPrefix(d, prefix) {
			return true
		}
	}
	for f := range fs.nodes {
		if strings.HasPrefix(f, prefix) {
			return true
		}
	}
	return false
}

func (fs *FS) trashPlaceholder(dir string) error {
	objs, err := fs.store.List(context.Background())
	if err != nil {
		return err
	}
	want := fs.remotePath(folderPlaceholder(dir))
	for _, obj := range objs {
		if obj.Path == want {
			return fs.noteWriteErr(fs.store.Trash(context.Background(), obj))
		}
	}
	return nil
}

// Rename moves a file or directory without re-uploading object data.
func (fs *FS) Rename(oldp, newp string) error {
	if err := fs.writable(); err != nil {
		return err
	}
	oldp, err := CleanPath(oldp)
	if err != nil || oldp == "" {
		return ErrInvalid
	}
	newp, err = CleanPath(newp)
	if err != nil || newp == "" {
		return ErrInvalid
	}
	if IsJunk(oldp) || IsJunk(newp) {
		fs.mu.Lock()
		if data, ok := fs.junk[oldp]; ok {
			fs.junk[newp] = data
			delete(fs.junk, oldp)
		}
		fs.mu.Unlock()
		return nil
	}
	fs.mu.Lock()
	if n, ok := fs.nodes[oldp]; ok {
		obj := n.obj
		staging := n.staging
		size, mtime := n.size, n.mtime
		if dest, exists := fs.nodes[newp]; exists && dest.obj.ID != "" {
			fs.mu.Unlock()
			if err := fs.store.Trash(context.Background(), dest.obj); err != nil {
				return fs.noteWriteErr(err)
			}
			fs.mu.Lock()
			delete(fs.nodes, newp)
		}
		delete(fs.nodes, oldp)
		moved := &node{path: newp, obj: obj, staging: staging, size: size, mtime: mtime}
		fs.nodes[newp] = moved
		fs.ensureParentsLocked(newp)
		fs.mu.Unlock()
		if obj.ID != "" {
			updated, err := fs.store.Reattach(context.Background(), obj, fs.remotePath(newp))
			if err != nil {
				return fs.noteWriteErr(err)
			}
			fs.mu.Lock()
			if cur, ok := fs.nodes[newp]; ok {
				cur.obj = updated
			}
			fs.mu.Unlock()
		}
		return nil
	}
	if _, ok := fs.dirs[oldp]; ok {
		if _, destFile := fs.nodes[newp]; destFile {
			fs.mu.Unlock()
			return ErrExist
		}
		moves := []string{}
		for f := range fs.nodes {
			if f == oldp || strings.HasPrefix(f, oldp+"/") {
				moves = append(moves, f)
			}
		}
		dirMoves := []string{}
		for d := range fs.dirs {
			if d == oldp || strings.HasPrefix(d, oldp+"/") {
				dirMoves = append(dirMoves, d)
			}
		}
		fs.mu.Unlock()
		for _, f := range moves {
			dest := newp + strings.TrimPrefix(f, oldp)
			if err := fs.Rename(f, dest); err != nil {
				return err
			}
		}
		fs.mu.Lock()
		for _, d := range dirMoves {
			delete(fs.dirs, d)
			nd := newp + strings.TrimPrefix(d, oldp)
			fs.dirs[nd] = struct{}{}
		}
		fs.mu.Unlock()
		_ = fs.trashPlaceholder(oldp)
		return fs.Mkdir(newp)
	}
	fs.mu.Unlock()
	return ErrNotFound
}

func (fs *FS) readRemoteAt(obj Object, dest []byte, off int64) (int, error) {
	if obj.ID == "" || obj.Size == 0 {
		return 0, io.EOF
	}
	if off >= obj.Size {
		return 0, io.EOF
	}
	blockSize := fs.cache.blockSize
	written := 0
	for written < len(dest) && off+int64(written) < obj.Size {
		pos := off + int64(written)
		block := pos / blockSize
		blockOff := pos % blockSize
		data, ok := fs.cache.Get(obj.ID, block)
		if !ok {
			start := block * blockSize
			length := blockSize
			if start+length > obj.Size {
				length = obj.Size - start
			}
			var err error
			data, err = fs.store.ReadRange(context.Background(), obj, start, length)
			if err != nil {
				return written, err
			}
			fs.cache.Put(obj.ID, block, data)
		}
		if int(blockOff) >= len(data) {
			break
		}
		n := copy(dest[written:], data[blockOff:])
		written += n
		if n == 0 {
			break
		}
	}
	if written == 0 {
		return 0, io.EOF
	}
	return written, nil
}

func hashBytes(b []byte) string {
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

func (fs *FS) stagingPath(p string) string {
	sum := sha256.Sum256([]byte(p))
	return fs.opts.StagingDir + "/" + hex.EncodeToString(sum[:16])
}

// Close flushes pending writes, stops polling, and optionally wipes the cache.
func (fs *FS) Close() error {
	fs.mu.Lock()
	if fs.closed {
		fs.mu.Unlock()
		return nil
	}
	fs.closed = true
	pending := make([]string, 0, len(fs.pending))
	for p, pw := range fs.pending {
		if pw.timer != nil {
			pw.timer.Stop()
		}
		pending = append(pending, p)
	}
	fs.mu.Unlock()
	if fs.cancel != nil {
		fs.cancel()
	}
	fs.pollWG.Wait()
	var first error
	for _, p := range pending {
		if err := fs.flush(p); err != nil && first == nil {
			first = err
		}
	}
	if !fs.opts.PersistCache {
		_ = fs.cache.Wipe()
	}
	_ = os.RemoveAll(fs.opts.StagingDir)
	return first
}

// Cache exposes the read cache for tests.
func (fs *FS) Cache() *Cache { return fs.cache }

func (fs *FS) uniqueConflict(p string) string {
	day := fs.opts.Now().Format("2006-01-02")
	dir := parentPath(p)
	name := baseName(p)
	for i := 1; i < 100; i++ {
		candName := ConflictName(name, fs.opts.Device, day, i)
		cand := joinPath(dir, candName)
		fs.mu.Lock()
		_, exists := fs.nodes[cand]
		fs.mu.Unlock()
		if !exists {
			return cand
		}
	}
	return joinPath(dir, ConflictName(name, fs.opts.Device, day, 100))
}

func (fs *FS) flush(p string) error {
	fs.mu.Lock()
	n, ok := fs.nodes[p]
	if !ok || n.staging == "" {
		delete(fs.pending, p)
		fs.mu.Unlock()
		return nil
	}
	staging := n.staging
	baseID, baseSHA := n.obj.ID, n.obj.SHA256
	if pw, ok := fs.pending[p]; ok {
		if pw.baseID != "" {
			baseID, baseSHA = pw.baseID, pw.baseSHA
		}
		pw.flushing = true
	}
	fs.mu.Unlock()

	data, err := os.ReadFile(staging)
	if err != nil {
		return err
	}
	sum := hashBytes(data)
	if baseSHA != "" && sum == baseSHA {
		fs.mu.Lock()
		if cur, ok := fs.nodes[p]; ok {
			cur.staging = ""
			cur.size = int64(len(data))
		}
		delete(fs.pending, p)
		fs.mu.Unlock()
		_ = os.Remove(staging)
		return nil
	}

	dest := p
	if baseID != "" {
		// Re-read remote identity: if it changed while we staged, keep both.
		if live, err := fs.lookupRemote(fs.remotePath(p)); err == nil {
			if live.ID != baseID && live.SHA256 != sum {
				dest = fs.uniqueConflict(p)
				fs.logf("Saved a conflict copy as %s because the stored file changed while it was open.", dest)
			}
		}
	}

	obj, err := fs.store.Upload(context.Background(), fs.remotePath(dest), bytes.NewReader(data), int64(len(data)), fs.opts.Now())
	if err != nil {
		return fs.noteWriteErr(err)
	}
	fs.mu.Lock()
	if dest == p {
		fs.nodes[p] = &node{path: p, obj: obj, size: obj.Size, mtime: obj.ModTime}
	} else {
		fs.nodes[dest] = &node{path: dest, obj: obj, size: obj.Size, mtime: obj.ModTime}
		fs.ensureParentsLocked(dest)
		// Keep the remote original visible at the original path.
		if live, err := fs.lookupRemoteLocked(fs.remotePath(p)); err == nil {
			fs.nodes[p] = &node{path: p, obj: live, size: live.Size, mtime: live.ModTime}
		}
	}
	delete(fs.pending, p)
	fs.mu.Unlock()
	_ = os.Remove(staging)
	if baseID != "" {
		fs.cache.Invalidate(baseID)
	}
	return nil
}

func (fs *FS) lookupRemote(remote string) (Object, error) {
	objs, err := fs.store.List(context.Background())
	if err != nil {
		return Object{}, err
	}
	for _, obj := range objs {
		if obj.Path == remote {
			return obj, nil
		}
	}
	return Object{}, ErrNotFound
}

func (fs *FS) lookupRemoteLocked(remote string) (Object, error) {
	// caller holds fs.mu; listing does not need the lock
	return fs.lookupRemote(remote)
}

func (fs *FS) scheduleFlush(p, baseID, baseSHA string) {
	fs.mu.Lock()
	defer fs.mu.Unlock()
	if pw, ok := fs.pending[p]; ok {
		if pw.timer != nil {
			pw.timer.Reset(fs.opts.Debounce)
		}
		return
	}
	pw := &pendingWrite{path: p, baseID: baseID, baseSHA: baseSHA}
	pw.timer = time.AfterFunc(fs.opts.Debounce, func() {
		if err := fs.flush(p); err != nil {
			fs.logf("Could not save %s: %v", p, err)
		}
	})
	fs.pending[p] = pw
}

// FlushNow uploads a staged path immediately. Tests use this instead of waiting.
func (fs *FS) FlushNow(p string) error {
	p, err := CleanPath(p)
	if err != nil {
		return err
	}
	fs.mu.Lock()
	if pw, ok := fs.pending[p]; ok && pw.timer != nil {
		pw.timer.Stop()
	}
	fs.mu.Unlock()
	return fs.flush(p)
}

var _ = path.Clean
var _ = io.EOF
