package vfs

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"os"
	"path"
	"strings"
	"sync"
	"sync/atomic"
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
	UploadTimeout     time.Duration
	ShutdownTimeout   time.Duration
	UploadWorkers     int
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

	indexMu     sync.Mutex
	pathMus     sync.Map
	flushCh     chan string
	flushStop   chan struct{}
	flushWG     sync.WaitGroup
	flushing    int
	flushQueued map[string]struct{}
	progress    atomic.Uint64
	uploadCtx   context.Context
	uploadStop  context.CancelFunc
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
	if opts.UploadTimeout <= 0 {
		opts.UploadTimeout = DefaultUploadTimeout
	}
	if opts.ShutdownTimeout <= 0 {
		opts.ShutdownTimeout = DefaultShutdownTimeout
	}
	if opts.UploadWorkers <= 0 {
		opts.UploadWorkers = DefaultUploadWorkers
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
		store:       store,
		opts:        opts,
		cache:       cache,
		nodes:       make(map[string]*node),
		dirs:        map[string]struct{}{"": {}},
		junk:        make(map[string][]byte),
		pending:     make(map[string]*pendingWrite),
		flushCh:     make(chan string, 1024),
		flushStop:   make(chan struct{}),
		flushQueued: make(map[string]struct{}),
	}
	if err := fs.reload(context.Background()); err != nil {
		return nil, err
	}
	uctx, ustop := context.WithCancel(context.Background())
	fs.uploadCtx = uctx
	fs.uploadStop = ustop
	ctx, cancel := context.WithCancel(context.Background())
	fs.cancel = cancel
	fs.pollWG.Add(1)
	go fs.pollLoop(ctx)
	for i := 0; i < opts.UploadWorkers; i++ {
		fs.flushWG.Add(1)
		go fs.flushWorker()
	}
	fs.recoverStaging()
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
			fs.removeStaging(staging)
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
		if staging != "" {
			_ = fs.writeStagingMeta(newp, staging, obj.ID, obj.SHA256)
		}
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

func stagingMetaPath(staging string) string {
	return staging + ".json"
}

type stagingMeta struct {
	Path    string `json:"path"`
	BaseID  string `json:"base_id,omitempty"`
	BaseSHA string `json:"base_sha,omitempty"`
}

func (fs *FS) writeStagingMeta(p, staging, baseID, baseSHA string) error {
	data, err := json.Marshal(stagingMeta{Path: p, BaseID: baseID, BaseSHA: baseSHA})
	if err != nil {
		return err
	}
	return os.WriteFile(stagingMetaPath(staging), data, 0600)
}

func (fs *FS) removeStaging(staging string) {
	_ = os.Remove(staging)
	_ = os.Remove(stagingMetaPath(staging))
}

func (fs *FS) lockPath(p string) func() {
	v, _ := fs.pathMus.LoadOrStore(p, &sync.Mutex{})
	mu := v.(*sync.Mutex)
	mu.Lock()
	return mu.Unlock
}

func (fs *FS) recoverStaging() {
	ents, err := os.ReadDir(fs.opts.StagingDir)
	if err != nil {
		return
	}
	for _, e := range ents {
		if e.IsDir() || !strings.HasSuffix(e.Name(), ".json") {
			continue
		}
		metaPath := fs.opts.StagingDir + "/" + e.Name()
		raw, err := os.ReadFile(metaPath)
		if err != nil {
			continue
		}
		var meta stagingMeta
		if json.Unmarshal(raw, &meta) != nil || meta.Path == "" {
			continue
		}
		staging := strings.TrimSuffix(metaPath, ".json")
		if _, err := os.Stat(staging); err != nil {
			_ = os.Remove(metaPath)
			continue
		}
		p, err := CleanPath(meta.Path)
		if err != nil || p == "" {
			continue
		}
		info, statErr := os.Stat(staging)
		fs.mu.Lock()
		n, ok := fs.nodes[p]
		if !ok {
			n = &node{path: p, mtime: fs.opts.Now()}
			fs.nodes[p] = n
			fs.ensureParentsLocked(p)
		}
		n.staging = staging
		if statErr == nil {
			n.size = info.Size()
			n.mtime = info.ModTime()
		}
		if _, pending := fs.pending[p]; !pending {
			fs.pending[p] = &pendingWrite{path: p, baseID: meta.BaseID, baseSHA: meta.BaseSHA}
		}
		fs.mu.Unlock()
		fs.logf("Recovered unsynced file %s from staging.", p)
		fs.enqueueFlush(p)
	}
}

// PendingCount is the number of staged paths waiting to upload.
func (fs *FS) PendingCount() int {
	fs.mu.Lock()
	defer fs.mu.Unlock()
	return len(fs.pending)
}

// Close cancels debounce timers, drains pending staged writes, stops polling,
// and optionally wipes the cache.
func (fs *FS) Close() error {
	fs.mu.Lock()
	if fs.closed {
		fs.mu.Unlock()
		return nil
	}
	fs.closed = true
	for _, pw := range fs.pending {
		if pw.timer != nil {
			pw.timer.Stop()
		}
	}
	fs.mu.Unlock()
	if fs.cancel != nil {
		fs.cancel()
	}
	fs.pollWG.Wait()

	timeout := fs.opts.ShutdownTimeout
	if timeout <= 0 {
		timeout = DefaultShutdownTimeout
	}
	deadline := time.Now().Add(timeout)
	lastProgress := fs.progress.Load()
	var first error
	notified := false
	for {
		fs.enqueueAllPending()
		if fs.PendingCount() == 0 && fs.flushIdle() {
			break
		}
		if !notified && (fs.PendingCount() > 0 || !fs.flushIdle()) {
			fs.logf("Finishing uploads…")
			notified = true
		}
		if cur := fs.progress.Load(); cur > lastProgress {
			lastProgress = cur
			deadline = time.Now().Add(timeout)
		}
		if time.Now().After(deadline) {
			if first == nil {
				left := fs.PendingCount()
				if left == 0 {
					left = fs.stagedFileCount()
				}
				first = errStringClose("some saved files could not be uploaded before shutdown")
				fs.logf("%d file(s) remain unsynced in staging.", left)
			}
			break
		}
		time.Sleep(20 * time.Millisecond)
	}

	if first != nil && fs.uploadStop != nil {
		fs.uploadStop()
	}
	close(fs.flushStop)
	fs.flushWG.Wait()

	if first == nil {
		if !fs.opts.PersistCache {
			_ = fs.cache.Wipe()
		}
		_ = os.RemoveAll(fs.opts.StagingDir)
	}
	return first
}

func (fs *FS) stagedFileCount() int {
	ents, err := os.ReadDir(fs.opts.StagingDir)
	if err != nil {
		return 0
	}
	n := 0
	for _, e := range ents {
		if e.IsDir() || strings.HasSuffix(e.Name(), ".json") {
			continue
		}
		n++
	}
	return n
}

// StagedCount reports how many staged payload files are still waiting to upload.
func (fs *FS) StagedCount() int {
	return fs.stagedFileCount()
}

// abandon stops background work without draining staged uploads. Tests use
// this to simulate a crash that leaves files in staging/.
func (fs *FS) abandon() {
	fs.mu.Lock()
	if fs.closed {
		fs.mu.Unlock()
		return
	}
	fs.closed = true
	for _, pw := range fs.pending {
		if pw.timer != nil {
			pw.timer.Stop()
		}
	}
	fs.mu.Unlock()
	if fs.cancel != nil {
		fs.cancel()
	}
	fs.pollWG.Wait()
	close(fs.flushStop)
	fs.flushWG.Wait()
}

type errStringClose string

func (e errStringClose) Error() string { return string(e) }

func (fs *FS) flushIdle() bool {
	fs.mu.Lock()
	defer fs.mu.Unlock()
	return fs.flushing == 0 && len(fs.flushQueued) == 0
}

func (fs *FS) enqueueAllPending() {
	fs.mu.Lock()
	paths := make([]string, 0, len(fs.pending))
	for p := range fs.pending {
		paths = append(paths, p)
	}
	fs.mu.Unlock()
	for _, p := range paths {
		fs.enqueueFlush(p)
	}
}

func (fs *FS) flushWorker() {
	defer fs.flushWG.Done()
	for {
		select {
		case <-fs.flushStop:
			return
		case p := <-fs.flushCh:
			fs.runFlush(p)
		}
	}
}

func (fs *FS) enqueueFlush(p string) {
	fs.mu.Lock()
	if fs.flushQueued == nil {
		fs.flushQueued = make(map[string]struct{})
	}
	if _, queued := fs.flushQueued[p]; queued {
		fs.mu.Unlock()
		return
	}
	fs.flushQueued[p] = struct{}{}
	fs.mu.Unlock()
	select {
	case fs.flushCh <- p:
	case <-fs.flushStop:
		fs.mu.Lock()
		delete(fs.flushQueued, p)
		fs.mu.Unlock()
	default:
		go func() {
			select {
			case fs.flushCh <- p:
			case <-fs.flushStop:
				fs.mu.Lock()
				delete(fs.flushQueued, p)
				fs.mu.Unlock()
			}
		}()
	}
}

func retryableFlushErr(err error) bool {
	if err == nil {
		return false
	}
	switch err {
	case ErrLowBalance, ErrReadOnly, ErrNotFound, ErrInvalid:
		return false
	}
	return true
}

func (fs *FS) runFlush(p string) {
	fs.mu.Lock()
	fs.flushing++
	fs.mu.Unlock()
	defer func() {
		fs.mu.Lock()
		fs.flushing--
		delete(fs.flushQueued, p)
		stillPending := false
		if _, ok := fs.pending[p]; ok {
			stillPending = true
		}
		closed := fs.closed
		fs.mu.Unlock()
		if stillPending && !closed {
			time.AfterFunc(200*time.Millisecond, func() { fs.enqueueFlush(p) })
		}
	}()

	unlock := fs.lockPath(p)
	defer unlock()

	var err error
	backoff := 50 * time.Millisecond
	for attempt := 0; attempt < 8; attempt++ {
		err = fs.flush(p)
		if err == nil {
			fs.progress.Add(1)
			return
		}
		if fs.uploadCtx != nil && fs.uploadCtx.Err() != nil {
			return
		}
		if !retryableFlushErr(err) {
			fs.logf("Could not save %s: %v", p, err)
			return
		}
		fs.logf("Could not save %s: %v; retrying", p, err)
		time.Sleep(backoff)
		if backoff < 2*time.Second {
			backoff *= 2
		}
	}
	if err != nil {
		fs.logf("Could not save %s: %v", p, err)
	}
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
		fs.mu.Lock()
		if pw, ok := fs.pending[p]; ok {
			pw.flushing = false
		}
		fs.mu.Unlock()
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
		fs.removeStaging(staging)
		fs.progress.Add(1)
		return nil
	}

	parent := context.Background()
	if fs.uploadCtx != nil {
		parent = fs.uploadCtx
	}
	ctx, cancel := context.WithTimeout(parent, fs.opts.UploadTimeout)
	defer cancel()

	dest := p
	if baseID != "" {
		// Re-read remote identity: if it changed while we staged, keep both.
		if live, err := fs.lookupRemote(ctx, fs.remotePath(p)); err == nil {
			if live.ID != baseID && live.SHA256 != sum {
				dest = fs.uniqueConflict(p)
				fs.logf("Saved a conflict copy as %s because the stored file changed while it was open.", dest)
			}
		}
	}

	obj, err := fs.store.Upload(ctx, fs.remotePath(dest), bytes.NewReader(data), int64(len(data)), fs.opts.Now())
	if err != nil {
		fs.mu.Lock()
		if pw, ok := fs.pending[p]; ok {
			pw.flushing = false
		}
		fs.mu.Unlock()
		return fs.noteWriteErr(err)
	}
	if committer, ok := fs.store.(IndexCommitter); ok {
		fs.indexMu.Lock()
		commitErr := committer.CommitIndex(ctx, obj)
		fs.indexMu.Unlock()
		if commitErr != nil {
			fs.mu.Lock()
			if pw, ok := fs.pending[p]; ok {
				pw.flushing = false
			}
			fs.mu.Unlock()
			return fs.noteWriteErr(commitErr)
		}
	}

	rewritten := false
	if latest, readErr := os.ReadFile(staging); readErr == nil && hashBytes(latest) != sum {
		rewritten = true
	}

	fs.mu.Lock()
	if dest == p {
		fs.nodes[p] = &node{path: p, obj: obj, size: obj.Size, mtime: obj.ModTime}
		if rewritten {
			fs.nodes[p].staging = staging
			fs.nodes[p].size = int64(len(data))
		}
	} else {
		fs.nodes[dest] = &node{path: dest, obj: obj, size: obj.Size, mtime: obj.ModTime}
		fs.ensureParentsLocked(dest)
		// Keep the remote original visible at the original path.
		if live, err := fs.lookupRemoteLocked(ctx, fs.remotePath(p)); err == nil {
			fs.nodes[p] = &node{path: p, obj: live, size: live.Size, mtime: live.ModTime}
		}
	}
	if rewritten {
		if pw, ok := fs.pending[p]; ok {
			pw.flushing = false
			pw.baseID = obj.ID
			pw.baseSHA = obj.SHA256
		} else {
			fs.pending[p] = &pendingWrite{path: p, baseID: obj.ID, baseSHA: obj.SHA256}
		}
		fs.mu.Unlock()
		_ = fs.writeStagingMeta(p, staging, obj.ID, obj.SHA256)
		return nil
	}
	delete(fs.pending, p)
	fs.mu.Unlock()
	fs.removeStaging(staging)
	if baseID != "" {
		fs.cache.Invalidate(baseID)
	}
	return nil
}

func (fs *FS) lookupRemote(ctx context.Context, remote string) (Object, error) {
	objs, err := fs.store.List(ctx)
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

func (fs *FS) lookupRemoteLocked(ctx context.Context, remote string) (Object, error) {
	// caller holds fs.mu; listing does not need the lock
	return fs.lookupRemote(ctx, remote)
}

func (fs *FS) scheduleFlush(p, baseID, baseSHA string) {
	fs.mu.Lock()
	closed := fs.closed
	if pw, ok := fs.pending[p]; ok {
		if pw.timer != nil && !closed {
			pw.timer.Reset(fs.opts.Debounce)
			fs.mu.Unlock()
			return
		}
		fs.mu.Unlock()
		if closed {
			fs.enqueueFlush(p)
		}
		return
	}
	pw := &pendingWrite{path: p, baseID: baseID, baseSHA: baseSHA}
	if closed {
		fs.pending[p] = pw
		fs.mu.Unlock()
		fs.enqueueFlush(p)
		return
	}
	pw.timer = time.AfterFunc(fs.opts.Debounce, func() {
		fs.enqueueFlush(p)
	})
	fs.pending[p] = pw
	fs.mu.Unlock()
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
	unlock := fs.lockPath(p)
	defer unlock()
	return fs.flush(p)
}

// Truncate changes a file's size, staging it if needed.
func (fs *FS) Truncate(p string, size int64) error {
	if size < 0 {
		return ErrInvalid
	}
	if err := fs.writable(); err != nil {
		return err
	}
	h, err := fs.Open(p, os.O_RDWR, 0)
	if err != nil {
		return err
	}
	if err := h.Truncate(size); err != nil {
		_ = h.Close()
		return err
	}
	return h.Close()
}

// SetMtime updates the local modification time of a path.
func (fs *FS) SetMtime(p string, mtime time.Time) error {
	p, err := CleanPath(p)
	if err != nil || p == "" {
		return ErrInvalid
	}
	fs.mu.Lock()
	defer fs.mu.Unlock()
	if n, ok := fs.nodes[p]; ok {
		n.mtime = mtime
		return nil
	}
	if _, ok := fs.dirs[p]; ok {
		return nil
	}
	return ErrNotFound
}

var _ = path.Clean
var _ = io.EOF
