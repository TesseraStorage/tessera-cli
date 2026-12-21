package main

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"go.sia.tech/indexd/slabs"
)

// Conflict policies.
const (
	// conflictNewest keeps the file with the later mtime and discards the
	// other. It is never the default: a silent overwrite can hide an edit.
	conflictNewest = "newest"
	// conflictKeepBoth preserves both sides, renaming one copy with the
	// machine name and date so nothing is ever lost. This is the default.
	conflictKeepBoth = "keep-both"
	// conflictLocal keeps the local copy and discards the remote edit.
	conflictLocal = "local"
	// conflictRemote keeps the remote copy and discards the local edit.
	conflictRemote = "remote"
)

// Sync modes.
const (
	modeTwoWay = "two-way"
	modeBackup = "backup"
	modePull   = "pull"
)

// defaultConflictPolicy is used when a folder has no stored policy and the
// caller did not pass --policy.
const defaultConflictPolicy = conflictKeepBoth

// syncNow is the clock used for conflict names and trash stamps. Tests
// replace it so fixture dates stay deterministic.
var syncNow = time.Now

// OpKind is a single unit of sync work.
type OpKind string

const (
	OpUpload         OpKind = "upload"
	OpDownload       OpKind = "download"
	OpDeleteLocal    OpKind = "delete-local"
	OpDeleteRemote   OpKind = "delete-remote"
	OpConflictLocal  OpKind = "conflict-local"  // remote copy saved under a new name
	OpConflictRemote OpKind = "conflict-remote" // local copy saved remotely under a new name
	OpTrashRemote    OpKind = "trash-remote"    // local delete: move remote object to trash
	OpTrashLocal     OpKind = "trash-local"     // remote delete: move local file to OS trash
	// OpAdopt records a path whose local bytes already match the network copy.
	// It transfers nothing; it exists so planning stays free of side effects.
	OpAdopt OpKind = "adopt"
	// OpMove renames a local file that was moved remotely, so the same bytes
	// are not downloaded again and the old path is not uploaded again.
	OpMove OpKind = "move"
)

// Op is one planned action.
type Op struct {
	Kind OpKind `json:"kind"`
	Path string `json:"path"`
	// Extra carries a second path: a conflict copy, a move destination, or
	// a local file to copy from when adopting by content hash.
	Extra string `json:"extra,omitempty"`
	// Reason is a human-readable explanation used by --dry-run.
	Reason string `json:"reason,omitempty"`
	// Size is the transfer size where applicable.
	Size int64 `json:"size,omitempty"`
}

func (o Op) String() string {
	switch o.Kind {
	case OpUpload:
		return fmt.Sprintf("↑ upload        %s", o.Path)
	case OpDownload:
		return fmt.Sprintf("↓ download      %s", o.Path)
	case OpDeleteLocal:
		return fmt.Sprintf("✗ delete local  %s", o.Path)
	case OpDeleteRemote:
		return fmt.Sprintf("✗ delete remote %s", o.Path)
	case OpTrashLocal:
		return fmt.Sprintf("✗ trash local   %s", o.Path)
	case OpTrashRemote:
		return fmt.Sprintf("✗ trash remote  %s", o.Path)
	case OpConflictLocal:
		return fmt.Sprintf("⚑ conflict      %s (kept as %s)", o.Path, o.Extra)
	case OpConflictRemote:
		return fmt.Sprintf("⚑ conflict      %s (kept remote as %s)", o.Path, o.Extra)
	case OpAdopt:
		return fmt.Sprintf("= already synced %s", o.Path)
	case OpMove:
		return fmt.Sprintf("↪ move          %s → %s", o.Path, o.Extra)
	}
	return string(o.Kind) + " " + o.Path
}

// localFile is one file found on disk.
type localFile struct {
	RelPath string
	AbsPath string
	Size    int64
	ModTime time.Time
	Mode    os.FileMode
	// Hash is filled lazily: unchanged files reuse the hash from state.
	Hash string
}

// Result summarises a sync run.
type Result struct {
	RootID     string `json:"root_id"`
	LocalPath  string `json:"local_path"`
	Remote     string `json:"remote_prefix"`
	Scanned    int    `json:"scanned"`
	Adopted    int    `json:"adopted"`
	Uploaded   int    `json:"uploaded"`
	Downloaded int    `json:"downloaded"`
	Deleted    int    `json:"deleted"`
	Moved      int    `json:"moved,omitempty"`
	Conflicts  int    `json:"conflicts"`
	Skipped    int    `json:"skipped"`
	Trashed    int    `json:"trashed,omitempty"`
	// UploadsPaused is true when this run stopped uploading because the
	// account balance is too low. Downloads still ran.
	UploadsPaused bool     `json:"uploads_paused,omitempty"`
	PauseReason   string   `json:"pause_reason,omitempty"`
	BytesUp       int64    `json:"bytes_uploaded"`
	BytesDown     int64    `json:"bytes_downloaded"`
	Errors        []string `json:"errors,omitempty"`
	// ShardFailures lists hosts dropped during uploads in this run.
	// Empty runs omit the key.
	ShardFailures []shardFailure `json:"shard_failures,omitempty"`
	DryRun        bool           `json:"dry_run,omitempty"`
	Started       time.Time      `json:"started"`
	Elapsed       string         `json:"elapsed"`
}

// SyncOptions tunes a run.
type SyncOptions struct {
	DryRun       bool
	Verbose      bool
	Jobs         int
	MaxRate      int64 // bytes/sec, 0 = unlimited
	Adopt        string
	ConflictMode string
	Mode         string
	DeleteRemote bool
	OnEvent      func(string)
	// BalanceCheck, when set, is consulted before uploads. Tests inject it.
	BalanceCheck func() error
}

// SyncEngine reconciles one sync root.
type SyncEngine struct {
	cfg   *SyncConfig
	state *SyncState
	rt    syncStore
	ig    *Ignore
	opts  SyncOptions

	local  map[string]localFile
	remote map[string]*RemoteEntry
	// localByKey maps a pathKey to the on-disk relative path, so NFC/NFD
	// and case-only differences resolve to the same file.
	localByKey map[string]string

	machine string

	uploadsPaused bool
	pauseReason   string
}

// loadEngine prepares an engine for one registered root.
func loadEngine(cfg *SyncConfig, rt *Remote, opts SyncOptions) (*SyncEngine, error) {
	st, err := loadSyncState(cfg.ID)
	if err != nil {
		return nil, err
	}
	ig, err := newIgnore(cfg.LocalPath, cfg.Ignore)
	if err != nil {
		return nil, err
	}
	if opts.ConflictMode == "" {
		opts.ConflictMode = cfg.ConflictPolicy
	}
	if opts.ConflictMode == "" {
		opts.ConflictMode = defaultConflictPolicy
	}
	if !validConflictPolicy(opts.ConflictMode) {
		return nil, fmt.Errorf("unknown conflict policy %q (use newest, local, remote, or keep-both)", opts.ConflictMode)
	}
	if opts.Mode == "" {
		opts.Mode = cfg.Mode
	}
	if opts.Mode == "" {
		opts.Mode = modeTwoWay
	}
	if !validSyncMode(opts.Mode) {
		return nil, fmt.Errorf("unknown sync mode %q (use two-way, backup, or pull)", opts.Mode)
	}
	if !opts.DeleteRemote {
		opts.DeleteRemote = cfg.DeleteRemote
	}
	// A brand new root adopts whatever the local folder already contains when
	// the user records an explicit choice.
	if st.Adopt == "" && opts.Adopt != "" {
		st.Adopt = opts.Adopt
		_ = st.save()
	}
	return &SyncEngine{
		cfg:     cfg,
		state:   st,
		rt:      rt,
		ig:      ig,
		opts:    opts,
		machine: machineName(),
	}, nil
}

func validConflictPolicy(p string) bool {
	switch p {
	case conflictNewest, conflictKeepBoth, conflictLocal, conflictRemote:
		return true
	}
	return false
}

func validSyncMode(m string) bool {
	switch m {
	case modeTwoWay, modeBackup, modePull:
		return true
	}
	return false
}

// log reports progress. When no sink is supplied the message goes to stdout, so
// CLI callers get --verbose and --dry-run output without having to wire a
// callback (and without the silent no-op that hid it before).
func (e *SyncEngine) log(format string, args ...interface{}) {
	msg := fmt.Sprintf(format, args...)
	if e.opts.OnEvent != nil {
		e.opts.OnEvent(msg)
		return
	}
	fmt.Fprintln(os.Stdout, msg)
}

func (e *SyncEngine) verbose(format string, args ...interface{}) {
	if e.opts.Verbose || e.opts.DryRun {
		e.log(format, args...)
	}
}

// RefreshRemote brings the cached remote view up to date. On the first run
// every live object is enumerated; afterwards only events past the cursor are
// applied, which keeps repeated syncs cheap.
func (e *SyncEngine) RefreshRemote(ctx context.Context) error {
	bootstrap := e.state.Cursor.IsZero()

	if bootstrap {
		live, err := e.rt.LivePaths(ctx)
		if err != nil {
			return err
		}
		var mine int
		for p, info := range live {
			rel, ours := e.localPathForRemote(p)
			if !ours {
				continue
			}
			info.Path = rel
			e.state.applyRemoteEvent(rel, info)
			mine++
		}
		// Record the newest observed event across the whole account so later
		// refreshes are incremental.
		var newest time.Time
		var newestKey string
		for _, info := range live {
			if info.Updated.After(newest) {
				newest = info.Updated
				newestKey = info.ObjectID
			}
		}
		e.state.Cursor = Cursor{After: newest, Key: newestKey}
		e.log("remote: %d object(s) under %s/", mine, e.cfg.RemotePrefix)
		return e.state.save()
	}

	cursor := slabs.Cursor{}
	e.state.Cursor.applyTo(&cursor)

	applied := 0
	var lastKey string
	var lastAt time.Time
	for {
		evs, err := e.rt.ObjectEvents(ctx, cursor, 100)
		if err != nil {
			return fmt.Errorf("refresh remote: %w", err)
		}
		if len(evs) == 0 {
			break
		}
		for _, ev := range evs {
			applied++
			lastKey = ev.Key
			lastAt = ev.UpdatedAt
			// Paths are only readable from live objects; a deletion carries no
			// metadata, so it is resolved through the object id we cached.
			// The cache is keyed by root-relative paths.
			evPath := e.pathForObjectID(lastKey)
			if ev.Deleted {
				if evPath != "" {
					e.verbose("  remote delete → %s", evPath)
					e.state.Remote[evPath] = &RemoteEntry{Deleted: true, Updated: ev.UpdatedAt}
				} else {
					e.verbose("  remote delete for unknown object %s (not tracked by this folder)", shortHash(lastKey))
				}
				continue
			}
			if !ev.HasInfo {
				continue
			}
			info := ev.Info
			// Objects outside this root's remote prefix are not ours to sync.
			rel, ours := e.localPathForRemote(info.Path)
			// A move (same object id, new path) must leave a tombstone at the
			// old path. Without one, a later sync treats the old path as
			// "missing remotely" and uploads the local file again.
			if evPath != "" && (!ours || evPath != rel) {
				e.verbose("  remote move → %s (was %s)", info.Path, evPath)
				e.tombstoneRemotePath(evPath, ev.UpdatedAt)
			}
			if !ours {
				continue
			}
			info.Path = rel
			e.state.applyRemoteEvent(rel, info)
		}
		last := evs[len(evs)-1]
		next := slabs.Cursor{After: last.UpdatedAt}
		if last.Key != "" {
			_ = next.Key.UnmarshalText([]byte(last.Key))
		}
		if sameCursor(cursor, next) {
			break
		}
		cursor = next
	}

	e.state.Cursor = Cursor{After: lastAt, Key: lastKey}
	if applied > 0 {
		e.log("remote: %d events applied", applied)
	}
	return e.state.save()
}

// applyTo converts a stored cursor into the SDK's cursor type.
func (c Cursor) applyTo(out *slabs.Cursor) {
	out.After = c.After
	if c.Key != "" {
		_ = out.Key.UnmarshalText([]byte(c.Key))
	}
}

// ScanLocal walks the root and produces the local view, reusing hashes from
// state whenever size and mtime are unchanged.
func (e *SyncEngine) ScanLocal() error {
	e.local = make(map[string]localFile)
	e.localByKey = make(map[string]string)
	root := e.cfg.LocalPath

	err := filepath.Walk(root, func(p string, info os.FileInfo, err error) error {
		if err != nil {
			// A file that vanished mid-walk is not an error worth failing on.
			return nil
		}
		if p == root {
			return nil
		}
		rel, rerr := filepath.Rel(root, p)
		if rerr != nil {
			return nil
		}
		rel = slashRel(filepath.ToSlash(rel))

		if info.IsDir() {
			if isReservedSyncPath(rel) || e.ig.Match(rel, true) {
				return filepath.SkipDir
			}
			return nil
		}
		if !info.Mode().IsRegular() {
			// Symlinks, sockets and devices are not synced.
			if info.Mode()&os.ModeSymlink != 0 {
				e.verbose("skip symlink %s", rel)
			}
			return nil
		}
		if isReservedSyncPath(rel) || e.ig.Match(rel, false) {
			e.verbose("ignored %s", rel)
			return nil
		}
		if strings.HasPrefix(filepath.Base(rel), ".tessera-tmp-") {
			return nil
		}
		if reason := unsafePathReason(rel); reason != "" {
			e.verbose("skip %s: %s", rel, reason)
			return nil
		}

		lf := localFile{
			RelPath: rel,
			AbsPath: p,
			Size:    info.Size(),
			ModTime: info.ModTime(),
			Mode:    info.Mode(),
		}
		if st, ok := e.entryFor(rel); ok && st.Size == lf.Size && sameMTime(st.ModTime, lf.ModTime) && st.BaseSHA256 != "" {
			lf.Hash = st.BaseSHA256
		} else {
			// Empty-file client sentinel (2026-11-17): see hashForUpload in
			// util.go -- a zero-byte file's recorded hash must match the
			// one-byte sentinel indexd actually receives, not the real
			// (empty) file's hash.
			h, herr := hashForUpload(p, lf.Size)
			if herr != nil {
				return fmt.Errorf("hash %s: %w", rel, herr)
			}
			lf.Hash = h
		}
		// Settling check: a file still being written changes size or mtime
		// between the first stat and the hash. Skip it this tick.
		after, serr := os.Stat(p)
		if serr != nil {
			return nil
		}
		if after.Size() != lf.Size || !sameMTime(after.ModTime(), lf.ModTime) {
			e.verbose("skip %s: still being written", rel)
			return nil
		}
		key := pathKey(rel)
		if prev, exists := e.localByKey[key]; exists && prev != rel {
			e.verbose("skip %s: same file as %s on this filesystem", rel, prev)
			return nil
		}
		e.local[rel] = lf
		e.localByKey[key] = rel
		return nil
	})
	if err != nil {
		return err
	}
	return nil
}

// entryFor looks up ledger state by exact path, then by NFC/case-folded key.
func (e *SyncEngine) entryFor(rel string) (*EntryState, bool) {
	if st, ok := e.state.Entries[rel]; ok {
		return st, true
	}
	want := pathKey(rel)
	for p, st := range e.state.Entries {
		if pathKey(p) == want {
			return st, true
		}
	}
	return nil, false
}

func (e *SyncEngine) remoteFor(rel string) *RemoteEntry {
	if re, ok := e.state.Remote[rel]; ok {
		return re
	}
	want := pathKey(rel)
	for p, re := range e.state.Remote {
		if pathKey(p) == want {
			return re
		}
	}
	return nil
}

func (e *SyncEngine) localFileFor(rel string) (localFile, bool) {
	if lf, ok := e.local[rel]; ok {
		return lf, true
	}
	if e.localByKey != nil {
		if mapped, ok := e.localByKey[pathKey(rel)]; ok {
			lf, ok := e.local[mapped]
			return lf, ok
		}
	}
	return localFile{}, false
}

// markMissingLocal flags tracked paths whose file is no longer on disk.
//
// This is what makes an ordinary deletion visible to the planner: the remote
// object is unchanged and the local file is simply gone, so neither
// "has the content changed" test fires. Without this flag such a path looks
// unchanged and the deletion never propagates, which resurrects the file on
// every other machine.
func (e *SyncEngine) markMissingLocal() int {
	marked := 0
	for p, st := range e.state.Entries {
		if st.BaseSHA256 == "" || st.DeletedLocal {
			continue
		}
		if _, present := e.localFileFor(p); present {
			continue
		}
		if _, shared := e.state.Remote[p]; !shared {
			// Nothing remote either; the deletion already completed.
			continue
		}
		st.DeletedLocal = true
		marked++
	}
	return marked
}

// sameMTime compares timestamps at second precision, matching both the
// indexer's event granularity and FAT/NTFS friendliness.
func sameMTime(a, b time.Time) bool {
	return a.Truncate(time.Second).Equal(b.Truncate(time.Second))
}

// changedLocal reports whether the on-disk file differs from what we last
// synced for this path.
func (e *SyncEngine) changedLocal(p string, lf localFile) bool {
	st, ok := e.entryFor(p)
	if !ok {
		return true
	}
	if st.Untracked {
		// Declared a duplicate during a first-run adopt: it is not a change.
		return false
	}
	if st.BaseSHA256 == "" {
		return true
	}
	return st.BaseSHA256 != lf.Hash
}

// changedRemote reports whether the remote entry is newer than our base.
func (e *SyncEngine) changedRemote(p string) bool {
	re := e.remoteFor(p)
	if re == nil {
		return false
	}
	st, ok := e.entryFor(p)
	if !ok {
		return !re.Deleted
	}
	if st.BaseSHA256 == "" {
		return true
	}
	// A tombstone we have not yet acted on is always a change. This must not
	// depend on current liveness, because a competing upload can make the path
	// live again before we react — which would silently resurrect a deleted
	// file. Note that st.DeletedLocal describes a deletion *we* made and is
	// handled by the delete-remote branch, so it is not excluded here.
	if re.Deleted {
		return !st.DeletedRemote
	}
	if st.ObjectID != "" && st.ObjectID == re.ObjectID {
		return false
	}
	// The object id changed: either the content changed, or the same bytes
	// were re-attached under a new object (deduplication, or an upload from
	// another machine). Both need bookkeeping, so report a change; the plan
	// turns a content match into an adopt rather than a transfer.
	return true
}

// describePath renders the inputs of one planning decision, for --verbose.
func (e *SyncEngine) describePath(p string, lf localFile, hasLocal bool, st *EntryState, re *RemoteEntry) string {
	localHash := "-"
	if hasLocal {
		localHash = shortHash(lf.Hash)
	}
	base := "-"
	objectID := "-"
	if st != nil {
		base = shortHash(st.BaseSHA256)
		objectID = shortHash(st.ObjectID)
	}
	remote := "-"
	state := "absent"
	if re != nil {
		remote = shortHash(re.SHA256)
		state = "live"
		if re.Deleted {
			state = "tombstone"
		}
	}
	return fmt.Sprintf("%s  local=%s base=%s remote=%s(%s) entry=%s",
		p, localHash, base, remote, state, objectID)
}

// describeOp renders one operation with the reason it was chosen.
func describeOp(op Op) string {
	line := op.String()
	if op.Reason != "" {
		line += "  (" + op.Reason + ")"
	}
	return line
}

// DescribePlan renders a plan with reasons, for --dry-run and --verbose.
func (e *SyncEngine) DescribePlan(ops []Op) []string {
	out := make([]string, 0, len(ops))
	for _, op := range ops {
		out = append(out, describeOp(op))
	}
	return out
}

// Plan computes the operations needed to converge both sides.
func (e *SyncEngine) Plan() []Op {
	ops := e.plan()
	if e.opts.Verbose || e.opts.DryRun {
		for _, op := range ops {
			e.verbose("  %s", describeOp(op))
		}
	}
	return ops
}

// plan is the side-effect-free planner; every branch records a reason so a
// decision can always be explained, including from --dry-run output.
func (e *SyncEngine) plan() []Op {
	var ops []Op

	paths := make(map[string]struct{}, len(e.local)+len(e.state.Entries)+len(e.state.Remote))
	addPath := func(p string) {
		if p == "" {
			return
		}
		if mapped, ok := e.localByKey[pathKey(p)]; ok {
			paths[mapped] = struct{}{}
			return
		}
		paths[nfcPath(p)] = struct{}{}
	}
	for p := range e.local {
		addPath(p)
	}
	for p, st := range e.state.Entries {
		if st.DeletedLocal || st.BaseSHA256 != "" {
			addPath(p)
		}
	}
	for p, re := range e.state.Remote {
		if !re.Deleted {
			addPath(p)
		}
	}

	ordered := make([]string, 0, len(paths))
	for p := range paths {
		ordered = append(ordered, p)
	}
	sort.Strings(ordered)

	for _, p := range ordered {
		// Internal namespaces are never synced as user files.
		if isReservedSyncPath(p) || isVersionPath(e.cfg.RemotePrefix, p) || strings.Contains(p, VersionsPrefix+"/") {
			continue
		}
		if reason := unsafePathReason(p); reason != "" {
			e.verbose("skip %s: %s", p, reason)
			continue
		}
		// A conflict copy created by another machine is recorded here too, so
		// every peer reports the same conflict — including the one that only
		// downloaded the copy and had nothing else to do.
		e.recordConflictIfCopy(p)
		lf, hasLocal := e.localFileFor(p)
		// Ignore rules protect the local folder from remote junk as well, so a
		// peer's .DS_Store is never materialised here.
		if !hasLocal && e.ig.Match(p, false) {
			continue
		}
		st := e.state.Entries[p]
		if st == nil {
			st, _ = e.entryFor(p)
		}
		re := e.state.Remote[p]
		if re == nil {
			re = e.remoteFor(p)
		}
		remoteLive := re != nil && !re.Deleted

		localExists := hasLocal
		localChanged := false
		if hasLocal {
			localChanged = e.changedLocal(p, lf)
		}
		remoteChanged := e.changedRemote(p)
		if e.opts.Verbose || e.opts.DryRun {
			e.verbose("  ? %s localChanged=%v remoteChanged=%v", e.describePath(p, lf, hasLocal, st, re), localChanged, remoteChanged)
		}

		// Content shortcut: when the bytes on disk already match what is
		// stored, record the new object id without transferring anything. This
		// matters because the object id changes whenever content is
		// deduplicated to an existing object or re-uploaded, so an id
		// comparison alone would re-download identical data. It applies even
		// under --adopt remote, since the file is byte-identical.
		if hasLocal && remoteLive && re.SHA256 != "" && re.SHA256 == lf.Hash && remoteChanged {
			ops = append(ops, Op{Kind: OpAdopt, Path: p, Size: lf.Size, Reason: "content already matches the stored copy"})
			continue
		}

		switch {
		case !localExists && !remoteLive:
			// Nothing anywhere. Drop bookkeeping.
			if st != nil && st.BaseSHA256 != "" {
				// A deletion that already landed remotely.
				e.state.removeEntry(p)
			}
			continue

		case localExists && !remoteLive:
			// Same bytes (or the same object) now live at another path: this
			// is a move, not a new file and not a disappearance. Sync should
			// drop the old path locally instead of uploading it again.
			if dest := e.remoteDestForLocal(p, lf, st); dest != "" {
				// The same object now lives at dest: the file was moved, not
				// deleted. A local edit, made before or after the move,
				// follows the file to its new path (uploaded there after the
				// local rename) instead of re-creating the old path, which
				// would undo the move for everyone.
				movedObject := e.movedObjectDest(p, st) == dest
				if movedObject || !(re != nil && re.Deleted && localChanged && e.strictlyNewerLocal(lf, re)) {
					ops = append(ops, Op{Kind: OpDeleteLocal, Path: p, Extra: dest, Reason: "moved remotely to " + dest})
					continue
				}
			}
			// A remote tombstone takes precedence over every other
			// interpretation, including "the local file is newer". A delete is
			// a deliberate act and resurrecting the file is the surprising
			// outcome; only a strictly newer local edit is allowed to win.
			if re != nil && re.Deleted {
				if localChanged && e.strictlyNewerLocal(lf, re) {
					ops = append(ops, Op{Kind: OpUpload, Path: p, Size: lf.Size, Reason: "local edit is newer than the remote delete"})
				} else {
					ops = append(ops, Op{Kind: OpDeleteLocal, Path: p, Reason: "deleted on another machine"})
				}
				continue
			}
			if e.state.Adopt == adoptRemote {
				// The folder mirrored a different history first; drop ours.
				ops = append(ops, Op{Kind: OpDeleteLocal, Path: p, Reason: "not present remotely (adopting remote)"})
				continue
			}
			if st == nil || st.BaseSHA256 == "" {
				// Never tracked here and nothing remote to compare with: it is
				// a genuinely new local file.
				ops = append(ops, Op{Kind: OpUpload, Path: p, Size: lf.Size, Reason: "new local file"})
				continue
			}
			// The remote object disappeared without a tombstone (unpinned
			// elsewhere): the local copy is the only one left.
			ops = append(ops, Op{Kind: OpUpload, Path: p, Size: lf.Size, Reason: "missing remotely"})
			continue

		case !localExists && remoteLive:
			if st != nil && st.BaseSHA256 != "" {
				switch {
				case st.DeletedLocal:
					// The file is gone locally and the deletion has not been
					// pushed yet.
					ops = append(ops, Op{Kind: OpDeleteRemote, Path: p, Reason: "deleted locally"})
				case st.BaseSHA256 != re.SHA256 && re.SHA256 != "":
					// The local copy is gone and the remote moved on: take the
					// remote version.
					ops = append(ops, Op{Kind: OpDownload, Path: p, Size: remoteSize(re), Reason: "remote update after local removal"})
				default:
					// The remote object still matches what we last agreed on
					// and is simply not materialised on this machine (for
					// example a conflict copy this machine never downloaded).
					// Deleting it here would destroy a file that exists
					// elsewhere, so restore it locally instead.
					ops = append(ops, Op{Kind: OpDownload, Path: p, Size: remoteSize(re), Reason: "present remotely but missing locally"})
				}
				continue
			}
			if st == nil && (remoteChanged || e.state.Adopt == adoptRemote) {
				// First time this root sees the path and the local folder
				// already has differing content. "merge" (the default) lets
				// the newer copy win per file instead of silently discarding
				// one side; --adopt local/remote overrides it.
				switch e.state.Adopt {
				case adoptLocal:
					ops = append(ops, Op{Kind: OpUpload, Path: p, Size: lf.Size, Reason: "adopting local content"})
				case adoptRemote:
					ops = append(ops, Op{Kind: OpDownload, Path: p, Size: remoteSize(re), Reason: "adopting remote content"})
				default:
					if lf.Hash == "" {
						ops = append(ops, Op{Kind: OpDownload, Path: p, Size: remoteSize(re), Reason: "content differs; remote taken"})
					} else if e.newerLocal(lf, re) && !lf.ModTime.IsZero() {
						ops = append(ops, Op{Kind: OpUpload, Path: p, Size: lf.Size, Reason: "first sync: local copy is newer"})
					} else {
						ops = append(ops, Op{Kind: OpDownload, Path: p, Size: remoteSize(re), Reason: "first sync: remote copy is newer"})
					}
				}
				continue
			}
			// Never seen here, and nothing changed remotely: record it.
			ops = append(ops, Op{Kind: OpDownload, Path: p, Size: remoteSize(re), Reason: "new remote file"})
			continue

		case localExists && remoteLive:
			// A first-run --adopt remote choice means the network's history
			// wins outright for paths this machine never tracked.
			if e.state.Adopt == adoptRemote && st == nil {
				ops = append(ops, Op{Kind: OpDownload, Path: p, Size: remoteSize(re), Reason: "adopting remote content"})
				continue
			}
			if !localChanged && !remoteChanged {
				continue
			}
			if localChanged && !remoteChanged {
				ops = append(ops, Op{Kind: OpUpload, Path: p, Size: lf.Size, Reason: "local change"})
				continue
			}
			if !localChanged && remoteChanged {
				ops = append(ops, Op{Kind: OpDownload, Path: p, Size: remoteSize(re), Reason: "remote change"})
				continue
			}
			// Both sides changed, but the bytes agree: the same edit arrived
			// twice (often via deduplication or a re-upload). Record the new
			// object id without transferring anything.
			if lf.Hash == re.SHA256 {
				ops = append(ops, Op{Kind: OpAdopt, Path: p, Size: lf.Size, Reason: "both sides hold identical content"})
				continue
			}
			newerLocal := e.newerLocal(lf, re)
			switch e.opts.ConflictMode {
			case conflictLocal:
				ops = append(ops, Op{Kind: OpUpload, Path: p, Size: lf.Size, Reason: "both changed; keeping the local copy"})
			case conflictRemote:
				ops = append(ops, Op{Kind: OpDownload, Path: p, Size: remoteSize(re), Reason: "both changed; keeping the remote copy"})
			case conflictNewest:
				if newerLocal {
					ops = append(ops, Op{Kind: OpUpload, Path: p, Size: lf.Size, Reason: "both changed; local is newer"})
				} else {
					ops = append(ops, Op{Kind: OpDownload, Path: p, Size: remoteSize(re), Reason: "both changed; remote is newer"})
				}
			default: // keep-both
				device := e.machine
				if device == "" {
					device = re.Machine
				}
				conflictPath := e.uniqueConflictPath(p, conflictName(p, device, syncNow()))
				e.state.noteConflict(p, conflictPath)
				// Keep the local edit in place and save the remote copy under
				// the conflict name, then upload the local edit. The local
				// file is never overwritten.
				ops = append(ops, Op{
					Kind: OpConflictLocal, Path: p, Extra: conflictPath,
					Reason: "both sides changed; keeping both",
				})
				ops = append(ops, Op{Kind: OpUpload, Path: p, Size: lf.Size, Reason: "local edit kept; remote copy saved as " + conflictPath})
			}
			continue
		}
	}
	ops = e.refineMoveOps(ops)
	return e.filterOpsForMode(ops)
}

// filterOpsForMode drops operations that the selected sync mode does not allow.
func (e *SyncEngine) filterOpsForMode(ops []Op) []Op {
	mode := e.opts.Mode
	if mode == "" {
		mode = modeTwoWay
	}
	if mode == modeTwoWay {
		return ops
	}
	var out []Op
	for _, op := range ops {
		switch mode {
		case modeBackup:
			switch op.Kind {
			case OpDownload, OpConflictLocal, OpMove:
				continue
			case OpDeleteLocal, OpTrashLocal:
				// A remote delete must not remove the local backup copy.
				continue
			case OpDeleteRemote, OpTrashRemote:
				if !e.opts.DeleteRemote {
					continue
				}
			}
		case modePull:
			switch op.Kind {
			case OpUpload, OpConflictRemote, OpDeleteRemote, OpTrashRemote:
				continue
			}
		}
		out = append(out, op)
	}
	return out
}

func remoteSize(re *RemoteEntry) int64 {
	if re == nil {
		return 0
	}
	return re.Size
}

// newerLocal reports whether the local edit is at least as new as the remote
// edit. Timestamps are compared at second precision, matching indexer
// granularity.
func (e *SyncEngine) newerLocal(lf localFile, re *RemoteEntry) bool {
	if re == nil || re.ModTime.IsZero() {
		return true
	}
	return !lf.ModTime.Truncate(time.Second).Before(re.ModTime.Truncate(time.Second))
}

// strictlyNewerLocal is the conservative variant used when the alternative is
// deleting the local file: only a clearly newer edit wins, so an unknown or
// equal timestamp never resurrects a deleted file.
func (e *SyncEngine) strictlyNewerLocal(lf localFile, re *RemoteEntry) bool {
	if re == nil || re.ModTime.IsZero() {
		// Unknown remote time: fall back to the upload time, so an edit made
		// after the deletion still wins.
		if re != nil && !re.Updated.IsZero() {
			return lf.ModTime.Truncate(time.Second).After(re.Updated.Truncate(time.Second))
		}
		return true
	}
	return lf.ModTime.Truncate(time.Second).After(re.ModTime.Truncate(time.Second))
}

// Apply executes the planned operations.
func (e *SyncEngine) Apply(ctx context.Context, ops []Op) (*Result, error) {
	res := &Result{
		RootID:    e.cfg.ID,
		LocalPath: e.cfg.LocalPath,
		Remote:    e.cfg.RemotePrefix,
		Scanned:   len(e.local),
		Started:   time.Now(),
		DryRun:    e.opts.DryRun,
	}

	e.uploadsPaused = false
	e.pauseReason = ""
	if !e.opts.DryRun {
		e.checkUploadBalance()
	}

	for i := 0; i < len(ops); i++ {
		op := ops[i]
		if err := ctx.Err(); err != nil {
			res.Errors = append(res.Errors, err.Error())
			break
		}
		if e.uploadsPaused && isUploadOp(op.Kind) {
			res.Skipped++
			continue
		}
		if e.opts.DryRun {
			e.log("  %s", op)
			switch op.Kind {
			case OpUpload, OpConflictRemote:
				res.Uploaded++
			case OpDownload, OpConflictLocal:
				res.Downloaded++
			case OpDeleteLocal, OpDeleteRemote:
				res.Deleted++
			case OpMove:
				res.Moved++
			case OpAdopt:
				res.Adopted++
			}
			continue
		}
		// A run of uploads is one packed session: small files share slabs
		// instead of each paying a full slab of padding. Conflict uploads and
		// other operations keep their existing per-op handling.
		if op.Kind == OpUpload {
			j := i
			for j+1 < len(ops) && ops[j+1].Kind == OpUpload {
				j++
			}
			if j > i {
				e.applyUploadBatch(ctx, ops[i:j+1], res)
				i = j
				continue
			}
		}
		if err := e.applyOp(ctx, op, res); err != nil {
			if e.pauseUploadsIfBalance(err) {
				res.Skipped++
				continue
			}
			msg := fmt.Sprintf("%s: %v", op.Path, explainSyncTransferError(err, op.Kind == OpUpload))
			res.Errors = append(res.Errors, msg)
			e.log("  error: %s", msg)
		}
	}
	if e.rt != nil {
		if fails := e.rt.shardFailures(); len(fails) > 0 {
			res.ShardFailures = fails
		}
	}
	res.Elapsed = time.Since(res.Started).Round(time.Millisecond).String()
	res.UploadsPaused = e.uploadsPaused
	res.PauseReason = e.pauseReason
	if !e.opts.DryRun {
		e.cfg.LastSync = time.Now()
		if err := saveSyncConfig(e.cfg); err != nil {
			res.Errors = append(res.Errors, err.Error())
		}
		if err := e.state.save(); err != nil {
			res.Errors = append(res.Errors, err.Error())
		}
	}
	return res, nil
}

func (e *SyncEngine) applyOp(ctx context.Context, op Op, res *Result) error {
	switch op.Kind {
	case OpUpload:
		return e.doUpload(ctx, op.Path, res)
	case OpDownload:
		return e.doDownload(ctx, op.Path, res)
	case OpDeleteLocal, OpTrashLocal:
		return e.doDeleteLocal(op.Path, res)
	case OpDeleteRemote, OpTrashRemote:
		return e.doDeleteRemote(ctx, op.Path, res)
	case OpConflictLocal:
		return e.doConflictLocal(ctx, op.Path, op.Extra, res)
	case OpConflictRemote:
		return e.doConflictRemote(ctx, op.Path, op.Extra, res)
	case OpAdopt:
		return e.doAdopt(op.Path, op.Extra, res)
	case OpMove:
		return e.doMove(op.Path, op.Extra, res)
	}
	return fmt.Errorf("unknown operation %q", op.Kind)
}

// doUpload pushes a local file and retires the object it replaced. The
// superseded object is retained (as a version) or moved to trash, never
// silently destroyed.
func (e *SyncEngine) doUpload(ctx context.Context, p string, res *Result) error {
	lf, ok := e.localFileFor(p)
	if !ok {
		return fmt.Errorf("local file disappeared")
	}

	if err := rejectKnownSizeUpload(lf.Size); err != nil {
		return err
	}
	info, err := e.rt.Upload(ctx, uploadRequest{
		LocalPath: lf.AbsPath,
		RelPath:   e.remotePath(p),
		Name:      path.Base(p),
		Hash:      lf.Hash,
		Size:      lf.Size,
		Mode:      lf.Mode,
		ModTime:   lf.ModTime,
		Root:      e.cfg.ID,
	}, nil)
	if err != nil {
		return err
	}
	e.recordUploadResult(ctx, p, lf, info, res)
	return e.state.save()
}

// recordUploadResult applies the bookkeeping for one successful upload: retire
// the object it replaced, update the sync ledger, and account the bytes. It
// deliberately does not save state, so a batch can persist once at the end.
func (e *SyncEngine) recordUploadResult(ctx context.Context, p string, lf localFile, info PathInfo, res *Result) {
	st := e.state.Entries[p]
	oldID := ""
	if st != nil {
		oldID = st.ObjectID
	}
	// Retire the object this upload replaced: retained as a version, or moved
	// to trash when version retention is switched off.
	if oldID != "" && oldID != info.ObjectID && st != nil && st.BaseSHA256 != "" {
		if err := e.keepVersionRef(ctx, p, st); err != nil {
			e.verbose("  version bookkeeping skipped for %s: %v", p, err)
		}
	}

	ent := e.state.entry(p)
	ent.BaseSHA256 = lf.Hash
	ent.ObjectID = info.ObjectID
	ent.RemotePath = info.Path
	ent.Size = lf.Size
	ent.ModTime = lf.ModTime
	ent.DeletedLocal = false
	ent.DeletedRemote = false
	// ent.Conflict is deliberately preserved: the conflict copy still exists
	// until the user resolves it, and overwriting the file locally does not.
	e.state.applyRemoteEvent(p, info)
	if retain := versionRetention(); retain >= 0 {
		if err := e.prunePathVersions(ctx, p, info.ObjectID, retain); err != nil {
			e.verbose("  version prune skipped for %s: %v", p, err)
		}
	}
	res.Uploaded++
	res.BytesUp += lf.Size
	e.log("  ↑ %s (%s)", p, formatBytes(uint64(lf.Size)))
}

// applyUploadBatch uploads a run of OpUpload files through one packed session.
// Per-file failures are recorded individually; the rest of the batch still
// pins. It saves state once after the whole run.
func (e *SyncEngine) applyUploadBatch(ctx context.Context, ops []Op, res *Result) {
	reqs := make([]uploadRequest, 0, len(ops))
	paths := make([]string, 0, len(ops))
	blockLarge := batchBlocksTechnicalValidation(ops, e.local)
	for _, op := range ops {
		lf, ok := e.local[op.Path]
		if !ok {
			msg := fmt.Sprintf("%s: local file disappeared", op.Path)
			res.Errors = append(res.Errors, msg)
			e.log("  error: %s", msg)
			continue
		}
		if blockLarge && lf.Size > slabBytes {
			msg := fmt.Sprintf("%s: %s", op.Path, technicalValidationOversizeMessage(lf.Size, ""))
			res.Errors = append(res.Errors, msg)
			e.log("  error: %s", msg)
			continue
		}
		reqs = append(reqs, uploadRequest{
			LocalPath: lf.AbsPath,
			RelPath:   e.remotePath(op.Path),
			Name:      path.Base(op.Path),
			Hash:      lf.Hash,
			Size:      lf.Size,
			Mode:      lf.Mode,
			ModTime:   lf.ModTime,
			Root:      e.cfg.ID,
		})
		paths = append(paths, op.Path)
	}
	if len(reqs) == 0 {
		return
	}

	if e.uploadsPaused {
		res.Skipped += len(reqs)
		return
	}
	outcomes := e.rt.UploadBatch(ctx, reqs, nil)
	for i, outcome := range outcomes {
		p := paths[i]
		if outcome.Err != nil {
			if e.pauseUploadsIfBalance(outcome.Err) {
				res.Skipped += len(outcomes) - i
				break
			}
			msg := fmt.Sprintf("%s: %v", p, explainSyncTransferError(outcome.Err, true))
			res.Errors = append(res.Errors, msg)
			e.log("  error: %s", msg)
			continue
		}
		lf := e.local[p]
		e.recordUploadResult(ctx, p, lf, outcome.Info, res)
	}
	if err := e.state.save(); err != nil {
		res.Errors = append(res.Errors, err.Error())
	}
}

// batchBlocksTechnicalValidation is true when this batch contains a file
// larger than one slab and the account is in the zero-balance allowance.
// Unknown account status is false: the batch uploads as before.
func batchBlocksTechnicalValidation(ops []Op, local map[string]localFile) bool {
	oversized := false
	for _, op := range ops {
		if lf, ok := local[op.Path]; ok && lf.Size > slabBytes {
			oversized = true
			break
		}
	}
	if !oversized {
		return false
	}
	cfg, err := loadConfig()
	if err != nil {
		return false
	}
	in, known := lookupZeroBalanceTechnicalValidation(cfg)
	return known && in
}

// clearConflictFor drops every conflict record that referenced the given
// conflict copy, so deleting the copy also resolves the original path.
func (e *SyncEngine) clearConflictFor(conflictPath string) {
	e.state.resolveConflictCopy(conflictPath)
}

// doAdopt records that a path is already in sync, without transferring data.
// This happens when the object id changed (a deduplicated re-attach, or an
// upload from another machine) but the bytes on disk are identical.
func (e *SyncEngine) doAdopt(p, from string, res *Result) error {
	lf, ok := e.local[p]
	if !ok && from != "" {
		srcAbs := filepath.Join(e.cfg.LocalPath, filepath.FromSlash(from))
		dstAbs := filepath.Join(e.cfg.LocalPath, filepath.FromSlash(p))
		in, err := os.Open(srcAbs)
		if err != nil {
			return err
		}
		if _, err := copyFileAtomic(dstAbs, in, 0644); err != nil {
			in.Close()
			return err
		}
		in.Close()
		src := e.local[from]
		if re := e.state.Remote[p]; re != nil && !re.ModTime.IsZero() {
			_ = os.Chtimes(dstAbs, re.ModTime, re.ModTime)
		}
		lf = localFile{RelPath: p, AbsPath: dstAbs, Size: src.Size, Hash: src.Hash, ModTime: src.ModTime, Mode: src.Mode}
		if lf.Hash == "" {
			if h, err := hashFile(dstAbs); err == nil {
				lf.Hash = h
			}
		}
		e.local[p] = lf
		ok = true
	}
	if !ok {
		return fmt.Errorf("local file disappeared")
	}
	re := e.state.Remote[p]
	ent := e.state.entry(p)
	ent.BaseSHA256 = lf.Hash
	ent.Size = lf.Size
	ent.ModTime = lf.ModTime
	if re != nil {
		ent.ObjectID = re.ObjectID
	}
	ent.RemotePath = e.remotePath(p)
	ent.DeletedLocal = false
	ent.DeletedRemote = false
	res.Adopted++
	e.verbose("  = %s already matches (%s)", p, shortHash(lf.Hash))
	return e.state.save()
}

// doDownload fetches a remote object and installs it atomically.
func (e *SyncEngine) doDownload(ctx context.Context, p string, res *Result) error {
	re := e.state.Remote[p]
	if re == nil || re.ObjectID == "" {
		return fmt.Errorf("no remote object for %s", p)
	}
	info := PathInfo{
		ObjectID: re.ObjectID,
		Path:     e.remotePath(p),
		Name:     path.Base(p),
		Root:     e.cfg.ID,
		SHA256:   re.SHA256,
		Size:     re.Size,
		ModTime:  re.ModTime,
		Machine:  re.Machine,
	}
	mode := os.FileMode(0644)
	dest := filepath.Join(e.cfg.LocalPath, filepath.FromSlash(p))
	if lf, ok := e.localFileFor(p); ok && lf.Hash != "" && re.SHA256 != "" && lf.Hash != re.SHA256 {
		// Never overwrite a local edit in place: keep the current bytes first.
		if err := moveLocalToTrash(dest, e.cfg.LocalPath); err != nil && !os.IsNotExist(err) {
			return err
		}
	}
	n, err := e.rt.Download(ctx, info, dest, mode)
	if err != nil {
		return err
	}
	ent := e.state.entry(p)
	ent.BaseSHA256 = info.SHA256
	ent.ObjectID = re.ObjectID
	ent.RemotePath = e.remotePath(p)
	ent.Size = info.Size
	ent.ModTime = info.ModTime
	ent.DeletedLocal = false
	ent.DeletedRemote = false
	// See doUpload: an unresolved conflict copy stays recorded. Re-record here
	// as well so the note cannot be lost by a later no-op pass.
	e.recordConflictIfCopy(p)
	res.Downloaded++
	res.BytesDown += n
	e.log("  ↓ %s (%s)", p, formatBytes(uint64(n)))
	return e.state.save()
}

// doDeleteLocal removes a file that was deleted on another machine.
//
// The path keeps a tombstone instead of being forgotten entirely. That matters
// when the peer did not delete the file but moved it: the new path holds the
// same content, so without a tombstone the old path would look like a new
// local file and be uploaded again, resurrecting it at its old name.
func (e *SyncEngine) doDeleteLocal(p string, res *Result) error {
	e.clearConflictFor(p)
	abs := filepath.Join(e.cfg.LocalPath, filepath.FromSlash(p))
	if lf, ok := e.localFileFor(p); ok && e.editedSinceSync(p, lf) {
		// The file changed after the last sync. Keep the bytes: move them
		// aside under a conflict name instead of trashing an unseen edit.
		conflict := e.uniqueConflictPath(p, conflictName(p, e.machine, syncNow()))
		dest := filepath.Join(e.cfg.LocalPath, filepath.FromSlash(conflict))
		if err := os.MkdirAll(filepath.Dir(dest), 0755); err != nil {
			return err
		}
		if err := os.Rename(abs, dest); err != nil {
			return err
		}
		e.log("  kept local edit of %s as %s", p, conflict)
	} else if err := moveLocalToTrash(abs, e.cfg.LocalPath); err != nil && !os.IsNotExist(err) {
		return err
	}
	e.pruneEmptyDirs(filepath.Dir(abs))

	st := e.state.entry(p)
	st.BaseSHA256 = ""
	st.ObjectID = ""
	st.RemotePath = ""
	st.DeletedLocal = true
	st.DeletedRemote = true
	if re := e.state.Remote[p]; re != nil {
		re.Deleted = true
		re.ObjectID = ""
		re.SHA256 = ""
	} else {
		e.state.Remote[p] = &RemoteEntry{Deleted: true, Updated: time.Now()}
	}
	res.Deleted++
	res.Trashed++
	e.log("  ✗ local %s (moved to trash)", p)
	return e.state.save()
}

// doDeleteRemote moves the remote object into the trash namespace, matching
// `tessera delete`. The object stays pinned and recoverable.
func (e *SyncEngine) doDeleteRemote(ctx context.Context, p string, res *Result) error {
	e.clearConflictFor(p)
	st := e.state.Entries[p]
	re := e.state.Remote[p]
	if err := e.trashRemoteObject(ctx, p, re, st); err != nil {
		return err
	}
	st = e.state.entry(p)
	st.BaseSHA256 = ""
	st.ObjectID = ""
	st.RemotePath = ""
	st.DeletedLocal = true
	st.DeletedRemote = true
	st.TombstonedAt = time.Now()
	if re != nil {
		re.Deleted = true
		re.ObjectID = ""
		re.SHA256 = ""
	} else {
		e.state.Remote[p] = &RemoteEntry{Deleted: true, Updated: time.Now()}
	}
	res.Deleted++
	res.Trashed++
	e.log("  ✗ remote %s (moved to trash)", p)
	return e.state.save()
}

func (e *SyncEngine) trashRemoteObject(ctx context.Context, rel string, re *RemoteEntry, st *EntryState) error {
	if e.rt == nil {
		return nil
	}
	info := PathInfo{Path: e.remotePath(rel), Name: path.Base(rel), Root: e.cfg.ID}
	if re != nil && re.ObjectID != "" {
		info.ObjectID = re.ObjectID
		info.SHA256 = re.SHA256
		info.Size = re.Size
		info.ModTime = re.ModTime
	} else if st != nil && st.ObjectID != "" {
		info.ObjectID = st.ObjectID
		info.SHA256 = st.BaseSHA256
		info.Size = st.Size
		info.ModTime = st.ModTime
	} else {
		return nil
	}
	if info.SHA256 == "" {
		info.SHA256 = "unknown"
	}
	trashPath := path.Join(TrashPrefix, shortHash(info.SHA256), info.Path)
	if _, err := e.rt.Reattach(ctx, info, trashPath, e.cfg.ID); err != nil {
		return fmt.Errorf("move to trash: %w", err)
	}
	recordTrashEntry(TrashedEntry{
		OriginalPath: info.Path,
		TrashPath:    trashPath,
		ObjectID:     info.ObjectID,
		SHA256:       info.SHA256,
		Size:         info.Size,
		DeletedAt:    syncNow(),
	})
	if st != nil && st.ObjectID != "" && st.ObjectID != info.ObjectID {
		other := PathInfo{ObjectID: st.ObjectID, Path: info.Path, SHA256: st.BaseSHA256, Size: st.Size, ModTime: st.ModTime, Root: e.cfg.ID}
		if other.SHA256 == "" {
			other.SHA256 = "unknown"
		}
		otherTrash := path.Join(TrashPrefix, shortHash(other.SHA256), other.Path+"-"+shortHash(st.ObjectID))
		if _, err := e.rt.Reattach(ctx, other, otherTrash, e.cfg.ID); err != nil {
			// A stale ledger id is not fatal: the live object is already in trash.
			e.verbose("  could not trash earlier object %s: %v", shortHash(st.ObjectID), err)
		}
	}
	return nil
}

// doConflictLocal keeps the remote version under a conflict name while leaving
// the local edit untouched.
func (e *SyncEngine) doConflictLocal(ctx context.Context, p, conflictPath string, res *Result) error {
	re := e.state.Remote[p]
	if re == nil || re.ObjectID == "" {
		return fmt.Errorf("no remote object for %s", p)
	}
	dest := filepath.Join(e.cfg.LocalPath, filepath.FromSlash(conflictPath))
	n, err := e.rt.Download(ctx, PathInfo{
		ObjectID: re.ObjectID,
		Path:     e.remotePath(conflictPath),
		SHA256:   re.SHA256,
		ModTime:  re.ModTime,
	}, dest, 0644)
	if err != nil {
		return err
	}
	// Re-upload the remote copy under its conflict path so every machine sees
	// both sides, then leave the local file to be uploaded by its own op.
	h, err := hashFile(dest)
	if err != nil {
		return err
	}
	fi, err := os.Stat(dest)
	if err != nil {
		return err
	}
	if err := rejectKnownSizeUpload(fi.Size()); err != nil {
		return err
	}
	info, err := e.rt.Upload(ctx, uploadRequest{
		LocalPath: dest,
		RelPath:   e.remotePath(conflictPath),
		Name:      path.Base(conflictPath),
		Hash:      h,
		Size:      fi.Size(),
		Mode:      fi.Mode(),
		ModTime:   fi.ModTime(),
		Root:      e.cfg.ID,
	}, nil)
	if err != nil {
		return err
	}
	ce := e.state.entry(conflictPath)
	ce.BaseSHA256 = h
	ce.ObjectID = info.ObjectID
	ce.Size = fi.Size()
	ce.ModTime = fi.ModTime()
	e.state.applyRemoteEvent(conflictPath, info)
	e.state.noteConflict(p, conflictPath)
	if st, ok := e.state.Entries[p]; ok {
		st.DeletedLocal = false
		st.DeletedRemote = false
	}
	res.Conflicts++
	res.Downloaded++
	res.BytesDown += n
	e.log("  ⚑ %s kept as %s", p, conflictPath)
	return e.state.save()
}

// doConflictRemote keeps the remote version at its path and uploads the local
// version under a conflict name.
func (e *SyncEngine) doConflictRemote(ctx context.Context, p, conflictPath string, res *Result) error {
	lf, ok := e.local[p]
	if !ok {
		return fmt.Errorf("local file disappeared")
	}
	if err := rejectKnownSizeUpload(lf.Size); err != nil {
		return err
	}
	info, err := e.rt.Upload(ctx, uploadRequest{
		LocalPath: lf.AbsPath,
		RelPath:   e.remotePath(conflictPath),
		Name:      path.Base(conflictPath),
		Hash:      lf.Hash,
		Size:      lf.Size,
		Mode:      lf.Mode,
		ModTime:   lf.ModTime,
		Root:      e.cfg.ID,
	}, nil)
	if err != nil {
		return err
	}
	// The conflict copy must exist on this machine's disk as well as remotely.
	// Without the local copy the next scan sees a tracked path with no file,
	// treats it as a deletion, and unpins the copy it just created.
	localCopy := filepath.Join(e.cfg.LocalPath, filepath.FromSlash(conflictPath))
	src, err := os.Open(lf.AbsPath)
	if err != nil {
		return fmt.Errorf("materialise conflict copy %s: %w", conflictPath, err)
	}
	_, copyErr := copyFileAtomic(localCopy, src, lf.Mode.Perm())
	src.Close()
	if copyErr != nil {
		return fmt.Errorf("materialise conflict copy %s: %w", conflictPath, copyErr)
	}
	if !lf.ModTime.IsZero() {
		_ = os.Chtimes(localCopy, lf.ModTime, lf.ModTime)
	}

	ce := e.state.entry(conflictPath)
	ce.BaseSHA256 = lf.Hash
	ce.ObjectID = info.ObjectID
	ce.Size = lf.Size
	ce.ModTime = lf.ModTime
	e.state.applyRemoteEvent(conflictPath, info)
	e.state.noteConflict(p, conflictPath)
	if st, ok := e.state.Entries[p]; ok {
		st.DeletedLocal = false
		st.DeletedRemote = false
	}
	res.Conflicts++
	res.Uploaded++
	res.BytesUp += lf.Size
	e.log("  ⚑ %s kept as %s", p, conflictPath)
	return e.state.save()
}

// pruneEmptyDirs removes now-empty parent directories after a deletion, up to
// (but not including) the sync root.
func (e *SyncEngine) pruneEmptyDirs(dir string) {
	root := filepath.Clean(e.cfg.LocalPath)
	for {
		dir = filepath.Clean(dir)
		if dir == root || !strings.HasPrefix(dir, root+string(os.PathSeparator)) {
			return
		}
		ents, err := os.ReadDir(dir)
		if err != nil || len(ents) > 0 {
			return
		}
		if err := os.Remove(dir); err != nil {
			return
		}
		dir = filepath.Dir(dir)
	}
}

// remotePath prefixes a root-relative path with the root's remote prefix.
func (e *SyncEngine) remotePath(rel string) string {
	return path.Join(e.cfg.RemotePrefix, rel)
}

// localPathForRemote maps a remote-absolute path back to a root-relative one.
// It reports false for objects that belong to a different sync root or to the
// internal version/trash namespaces.
func (e *SyncEngine) localPathForRemote(remote string) (string, bool) {
	prefix := strings.Trim(e.cfg.RemotePrefix, "/")
	remote = strings.Trim(remote, "/")
	if remote == prefix {
		return "", false
	}
	if !strings.HasPrefix(remote, prefix+"/") {
		return "", false
	}
	rel := strings.TrimPrefix(remote, prefix+"/")
	if rel == "" {
		return "", false
	}
	if isReservedSyncPath(rel) {
		return "", false
	}
	return nfcPath(rel), true
}

// pathForObjectID finds the cached root-relative path for an object id.
func (e *SyncEngine) pathForObjectID(id string) string {
	for p, re := range e.state.Remote {
		if re.ObjectID == id {
			return p
		}
	}
	return ""
}

// uniqueConflictPath avoids clobbering a conflict copy that already exists.
// Repeated conflicts on the same file are not rare, and each one should remain
// individually recoverable.
func (e *SyncEngine) uniqueConflictPath(original, candidate string) string {
	taken := func(p string) bool {
		if _, ok := e.state.Remote[p]; ok {
			return true
		}
		if _, ok := e.localFileFor(p); ok {
			return true
		}
		if e.cfg != nil && e.cfg.LocalPath != "" {
			if _, err := os.Lstat(filepath.Join(e.cfg.LocalPath, filepath.FromSlash(p))); err == nil {
				return true
			}
		}
		return false
	}
	if !taken(candidate) {
		return candidate
	}
	ext := path.Ext(candidate)
	base := strings.TrimSuffix(candidate, ext)
	for n := 2; n < 10000; n++ {
		next := fmt.Sprintf("%s %d%s", base, n, ext)
		if !taken(next) {
			return next
		}
	}
	return fmt.Sprintf("%s %d%s", base, syncNow().Unix(), ext)
}

// conflictMarker is the phrase every current conflict copy filename contains.
// conflictMarkerLegacy is the older spelling, still recognised so copies
// already on disk keep being reported as conflicts.
const (
	conflictMarker       = " (conflict "
	conflictMarkerLegacy = " (conflicted copy, "
)

// recordConflictIfCopy records p as a conflict copy of its original path when
// the original is known to the remote view. Recording is idempotent, so every
// peer converges on the same conflict ledger.
func (e *SyncEngine) recordConflictIfCopy(p string) {
	original, ok := isConflictCopy(p)
	if !ok {
		return
	}
	if _, exists := e.state.Remote[original]; exists {
		e.state.noteConflict(original, p)
	}
}

// isConflictCopy reports whether a path names a conflict copy, and returns the
// original path it belongs to.
func isConflictCopy(p string) (string, bool) {
	for _, marker := range []string{conflictMarker, conflictMarkerLegacy} {
		i := strings.Index(p, marker)
		if i <= 0 {
			continue
		}
		rest := p[i+len(marker):]
		j := strings.LastIndex(rest, ")")
		if j < 0 {
			continue
		}
		original := p[:i] + path.Ext(p)
		return original, true
	}
	return "", false
}

// conflictName builds a conflict copy path:
//
//	name (conflict <device> <YYYY-MM-DD>).ext
func conflictName(p, machine string, at time.Time) string {
	machine = sanitizeFileToken(machine)
	if at.IsZero() {
		at = syncNow()
	}
	stamp := at.UTC().Format("2006-01-02")
	ext := path.Ext(p)
	base := strings.TrimSuffix(p, ext)
	return fmt.Sprintf("%s (conflict %s %s)%s", base, machine, stamp, ext)
}

// SyncOnce runs a full reconcile for one root.
func (e *SyncEngine) SyncOnce(ctx context.Context) (*Result, error) {
	if err := e.RefreshRemote(ctx); err != nil {
		return nil, err
	}
	if err := e.ScanLocal(); err != nil {
		return nil, err
	}
	if n := e.markMissingLocal(); n > 0 {
		e.verbose("  %d path(s) are no longer present locally", n)
	}
	if pruned := e.state.pruneTombstones(time.Now()); pruned > 0 {
		e.verbose("  pruned %d expired deletion record(s)", pruned)
	}

	ops := e.Plan()
	if len(ops) == 0 {
		if e.opts.DryRun {
			e.log("in sync — nothing to do (%d files)", len(e.local))
		} else {
			e.log("already in sync (%d files)", len(e.local))
		}
		res := &Result{
			RootID: e.cfg.ID, LocalPath: e.cfg.LocalPath, Remote: e.cfg.RemotePrefix,
			Scanned: len(e.local), Started: time.Now(),
		}
		// Planning can record things worth keeping (a conflict copy observed on
		// another machine, for example), so persist even when nothing moved.
		if !e.opts.DryRun {
			if err := e.state.save(); err != nil {
				res.Errors = append(res.Errors, err.Error())
			}
		}
		res.Elapsed = time.Since(res.Started).Round(time.Millisecond).String()
		return res, nil
	}
	if e.opts.DryRun {
		e.log("would apply %d change(s):", len(ops))
	}
	res, err := e.Apply(ctx, ops)
	if err != nil {
		return res, err
	}
	return res, nil
}

// Paths is a convenience wrapper for callers that only need the local scan.
func (e *SyncEngine) LocalPaths() []string {
	out := make([]string, 0, len(e.local))
	for p := range e.local {
		out = append(out, p)
	}
	sort.Strings(out)
	return out
}

// jsonResult renders a result for --json output.
func (r *Result) JSON() string {
	b, _ := json.MarshalIndent(r, "", "  ")
	return string(b)
}

// DefaultVersionRetention keeps one previous copy of a replaced file, so an
// accidental overwrite is recoverable without any configuration.
const DefaultVersionRetention = 1

// versionRetention reads the retention count from config. Retention is on by
// default for safety; 0 disables it entirely.
func versionRetention() int {
	cfg, err := loadConfig()
	if err != nil {
		return DefaultVersionRetention
	}
	if cfg.VersionRetention == 0 {
		return DefaultVersionRetention
	}
	if cfg.VersionRetention < 0 {
		return 0
	}
	return cfg.VersionRetention
}

// tombstoneRemotePath records that p is no longer live, keeping the last
// known hash and size so a later plan can match the same bytes at a new path.
func (e *SyncEngine) tombstoneRemotePath(p string, updated time.Time) {
	if p == "" {
		return
	}
	old := e.state.Remote[p]
	tomb := &RemoteEntry{Deleted: true, Updated: updated}
	if old != nil {
		tomb.SHA256 = old.SHA256
		tomb.Size = old.Size
	}
	e.state.Remote[p] = tomb
}

// remoteDestForLocal reports the live remote path that this local file was
// moved to, matching first by object id and then by content hash.
func (e *SyncEngine) remoteDestForLocal(p string, lf localFile, st *EntryState) string {
	if dest := e.movedObjectDest(p, st); dest != "" {
		return dest
	}
	hash := lf.Hash
	if hash == "" && st != nil {
		hash = st.BaseSHA256
	}
	if hash == "" {
		return ""
	}
	var dests []string
	for rp, re := range e.state.Remote {
		if re != nil && !re.Deleted && re.SHA256 == hash && rp != p {
			dests = append(dests, rp)
		}
	}
	if len(dests) == 0 {
		return ""
	}
	sort.Strings(dests)
	base := path.Base(p)
	for _, d := range dests {
		if path.Base(d) == base {
			return d
		}
	}
	return dests[0]
}

// movedObjectDest reports the live remote path holding the object this
// machine last synced at p, when that object has since moved elsewhere.
func (e *SyncEngine) movedObjectDest(p string, st *EntryState) string {
	if st == nil || st.ObjectID == "" {
		return ""
	}
	if dest := e.pathForObjectID(st.ObjectID); dest != "" && dest != p {
		if re := e.state.Remote[dest]; re != nil && !re.Deleted {
			return dest
		}
	}
	return ""
}

// editedSinceSync reports whether the local file at p differs from what this
// machine last synced there.
func (e *SyncEngine) editedSinceSync(p string, lf localFile) bool {
	st := e.state.Entries[p]
	return st != nil && st.BaseSHA256 != "" && lf.Hash != "" && lf.Hash != st.BaseSHA256
}

// refineMoveOps turns a delete-at-old-path plus download-at-new-path into a
// local rename when the bytes already exist, and adopts a download from any
// other local file that already holds the same content.
func (e *SyncEngine) refineMoveOps(ops []Op) []Op {
	ops = e.coalesceMoves(ops)
	return e.adoptLocalCopies(ops)
}

func (e *SyncEngine) coalesceMoves(ops []Op) []Op {
	downloads := map[string]int{}
	hashToDest := map[string][]string{}
	for i, op := range ops {
		if op.Kind != OpDownload {
			continue
		}
		downloads[op.Path] = i
		if re := e.state.Remote[op.Path]; re != nil && re.SHA256 != "" {
			hashToDest[re.SHA256] = append(hashToDest[re.SHA256], op.Path)
		}
	}
	used := map[int]bool{}
	var moves []Op
	for i, op := range ops {
		if op.Kind != OpDeleteLocal {
			continue
		}
		if _, ok := e.local[op.Path]; !ok {
			continue
		}
		dest := op.Extra
		hash := e.local[op.Path].Hash
		if dest == "" && hash != "" {
			for _, d := range hashToDest[hash] {
				if _, taken := used[downloads[d]]; !taken {
					dest = d
					break
				}
			}
		}
		if dest == "" {
			continue
		}
		di, ok := downloads[dest]
		if !ok || used[di] {
			continue
		}
		used[i] = true
		used[di] = true
		moves = append(moves, Op{
			Kind:   OpMove,
			Path:   op.Path,
			Extra:  dest,
			Size:   e.local[op.Path].Size,
			Reason: "moved remotely to " + dest,
		})
		// A local edit the other machine never saw is uploaded at the new
		// path once the file is renamed there. When the remote copy also
		// changed since our last sync, the next run resolves it like any
		// other two-sided edit.
		lf := e.local[op.Path]
		if e.editedSinceSync(op.Path, lf) {
			if re := e.state.Remote[dest]; re != nil && re.SHA256 == e.state.Entries[op.Path].BaseSHA256 {
				moves = append(moves, Op{Kind: OpUpload, Path: dest, Size: lf.Size, Reason: "local edit follows the move to " + dest})
			}
		}
	}
	if len(moves) == 0 {
		return ops
	}
	out := make([]Op, 0, len(ops))
	for i, op := range ops {
		if used[i] {
			continue
		}
		out = append(out, op)
	}
	out = append(out, moves...)
	return out
}

func (e *SyncEngine) adoptLocalCopies(ops []Op) []Op {
	out := make([]Op, len(ops))
	copy(out, ops)
	for i, op := range out {
		if op.Kind != OpDownload {
			continue
		}
		re := e.state.Remote[op.Path]
		if re == nil || re.SHA256 == "" {
			continue
		}
		var src string
		for lp, lf := range e.local {
			if lp == op.Path || lf.Hash == "" || lf.Hash != re.SHA256 {
				continue
			}
			// Prefer a source that is still live remotely so we copy rather
			// than relying on a path that may itself be deleted this run.
			src = lp
			if sre := e.state.Remote[lp]; sre != nil && !sre.Deleted {
				break
			}
		}
		if src == "" {
			continue
		}
		out[i] = Op{
			Kind:   OpAdopt,
			Path:   op.Path,
			Extra:  src,
			Size:   op.Size,
			Reason: "content already present locally at " + src,
		}
	}
	return out
}

func (e *SyncEngine) doMove(src, dst string, res *Result) error {
	if dst == "" {
		return fmt.Errorf("move %s: missing destination", src)
	}
	srcAbs := filepath.Join(e.cfg.LocalPath, filepath.FromSlash(src))
	dstAbs := filepath.Join(e.cfg.LocalPath, filepath.FromSlash(dst))
	if err := os.MkdirAll(filepath.Dir(dstAbs), 0755); err != nil {
		return err
	}
	if err := os.Rename(srcAbs, dstAbs); err != nil {
		return err
	}
	e.pruneEmptyDirs(filepath.Dir(srcAbs))

	lf := e.local[src]
	re := e.state.Remote[dst]
	edited := e.editedSinceSync(src, lf)
	var srcBase string
	var srcSize int64
	var srcModTime time.Time
	if sst := e.state.Entries[src]; sst != nil {
		srcBase, srcSize, srcModTime = sst.BaseSHA256, sst.Size, sst.ModTime
	}
	ent := e.state.entry(dst)
	ent.BaseSHA256 = lf.Hash
	if ent.BaseSHA256 == "" && re != nil {
		ent.BaseSHA256 = re.SHA256
	}
	ent.Size = lf.Size
	ent.ModTime = lf.ModTime
	switch {
	case edited:
		// The renamed file carries a local edit that is not stored yet.
		// Keep the last synced content as the base so the edit is seen as a
		// local change (and uploaded) rather than recorded as in sync, and
		// keep its own modification time. Size and time describe the synced
		// copy too, so the next scan re-hashes the file instead of reusing
		// the base hash.
		ent.BaseSHA256 = srcBase
		ent.Size, ent.ModTime = srcSize, srcModTime
		if ent.Size == lf.Size && sameMTime(ent.ModTime, lf.ModTime) {
			ent.ModTime = time.Time{}
		}
		ent.ObjectID = ""
		if re != nil && re.SHA256 == srcBase {
			ent.ObjectID = re.ObjectID
		}
	case re != nil:
		ent.ObjectID = re.ObjectID
		if !re.ModTime.IsZero() {
			ent.ModTime = re.ModTime
			_ = os.Chtimes(dstAbs, re.ModTime, re.ModTime)
		}
	}
	ent.RemotePath = e.remotePath(dst)
	ent.DeletedLocal = false
	ent.DeletedRemote = false

	e.clearConflictFor(src)
	st := e.state.entry(src)
	st.BaseSHA256 = ""
	st.ObjectID = ""
	st.RemotePath = ""
	st.DeletedLocal = true
	st.DeletedRemote = true
	if sre := e.state.Remote[src]; sre != nil {
		sre.Deleted = true
		sre.ObjectID = ""
	} else {
		e.state.Remote[src] = &RemoteEntry{Deleted: true, Updated: time.Now(), SHA256: lf.Hash, Size: lf.Size}
	}

	delete(e.local, src)
	e.local[dst] = localFile{
		RelPath: dst, AbsPath: dstAbs, Size: lf.Size, Hash: lf.Hash,
		ModTime: lf.ModTime, Mode: lf.Mode,
	}
	if e.localByKey != nil {
		delete(e.localByKey, pathKey(src))
		e.localByKey[pathKey(dst)] = dst
	}

	res.Moved++
	e.log("  ↪ %s → %s", src, dst)
	return e.state.save()
}

func isUploadOp(k OpKind) bool {
	return k == OpUpload || k == OpConflictRemote || k == OpConflictLocal
}

const lowBalancePauseMessage = "Uploads paused: the account balance is too low. Downloads will continue. Top up with 'tessera topup', then sync again."

func (e *SyncEngine) checkUploadBalance() {
	if e.opts.BalanceCheck != nil {
		if err := e.opts.BalanceCheck(); err != nil {
			e.pauseUploadsIfBalance(err)
			if !e.uploadsPaused {
				e.uploadsPaused = true
				e.pauseReason = lowBalancePauseMessage
				e.log("%s", lowBalancePauseMessage)
			}
		}
		return
	}
	cfg, err := loadConfig()
	if err != nil {
		return
	}
	if err := refuseUploadIfBlocked(cfg); err != nil {
		e.uploadsPaused = true
		e.pauseReason = lowBalancePauseMessage
		e.log("%s", lowBalancePauseMessage)
	}
}

func (e *SyncEngine) pauseUploadsIfBalance(err error) bool {
	if err == nil {
		return false
	}
	if _, ok := asPaymentRequired(err); !ok && !isFundsError(err) && !isAccountBlockedError(err) {
		return false
	}
	if !e.uploadsPaused {
		e.uploadsPaused = true
		e.pauseReason = lowBalancePauseMessage
		e.log("%s", lowBalancePauseMessage)
	}
	return true
}

func isAccountBlockedError(err error) bool {
	if err == nil {
		return false
	}
	s := strings.ToLower(err.Error())
	return strings.Contains(s, "uploads are not possible") ||
		strings.Contains(s, "account paused") ||
		strings.Contains(s, "insufficient balance") ||
		strings.Contains(s, "top up to continue")
}

// uploadBackoff is the wait used by sync watch after a low-balance pause.
// It doubles from the normal interval up to 15 minutes.
func uploadBackoff(base time.Duration, failures int) time.Duration {
	if base <= 0 {
		base = 30 * time.Second
	}
	if failures <= 0 {
		return base
	}
	d := base
	for i := 0; i < failures; i++ {
		d *= 2
		if d >= 15*time.Minute {
			return 15 * time.Minute
		}
	}
	return d
}
