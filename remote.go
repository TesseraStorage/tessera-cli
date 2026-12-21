package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"go.sia.tech/core/types"
	"go.sia.tech/indexd/slabs"
	siastorage "go.sia.tech/siastorage"
)

// PathInfo describes the live remote object stored at one logical path.
type PathInfo struct {
	ObjectID string // object key, hex (its identity)
	Path     string // logical path, slash-separated
	Name     string // base filename
	// Root is the sync root *id* that owns this path, when known. It is not the
	// remote prefix: the prefix is part of Path.
	Root    string
	SHA256  string    // content hash
	Size    int64     // bytes
	ModTime time.Time // source mtime
	Machine string    // uploading host
	Updated time.Time // indexer event time
	Legacy  bool      // uploaded by a pre-sync client (no hash available)
}

// sameContent reports whether two remote entries describe identical bytes.
func (p PathInfo) sameContent(o PathInfo) bool {
	if p.SHA256 != "" && o.SHA256 != "" {
		return p.SHA256 == o.SHA256
	}
	// Legacy objects have no hash; fall back to id/size equality.
	return p.ObjectID == o.ObjectID
}

// Remote is the object-store side of a sync: an account's object events plus
// path-aware upload/download helpers.
// shardFailure is one host dropped from an upload, for --json output.
type shardFailure struct {
	Host   string `json:"host"`
	Slab   int    `json:"slab"`
	Kind   string `json:"kind"`
	Reason string `json:"reason"`
}

type Remote struct {
	sdk *siastorage.SDK
	// inBatch suppresses the per-file progress bar while UploadBatch (which
	// owns a batch-level bar) falls back to single-file uploads.
	inBatch bool

	dropMu   sync.Mutex
	dropouts []shardFailure
}

// NewRemote wraps an SDK.
func NewRemote(sdk *siastorage.SDK) *Remote { return &Remote{sdk: sdk} }

// Events walks every object event, oldest first, calling fn for each. The SDK
// preserves deletion events, which is what makes remote deletes visible.
func (r *Remote) Events(ctx context.Context, fn func(siastorage.ObjectEvent) error) error {
	_, err := r.eventsFrom(ctx, slabs.Cursor{}, fn)
	return err
}

// eventsFrom walks events newer than cursor and returns the cursor of the
// last event read. Callers use the returned cursor to resume incrementally.
func (r *Remote) eventsFrom(ctx context.Context, start slabs.Cursor, fn func(siastorage.ObjectEvent) error) (slabs.Cursor, error) {
	cursor := start
	for {
		evs, err := r.sdk.ObjectEvents(ctx, cursor, 100)
		if err != nil {
			return cursor, fmt.Errorf("list objects: %w", err)
		}
		if len(evs) == 0 {
			return cursor, nil
		}
		for _, ev := range evs {
			if err := fn(ev); err != nil {
				return cursor, err
			}
		}
		last := evs[len(evs)-1]
		next := slabs.Cursor{Key: last.Key, After: last.UpdatedAt}
		if sameCursor(cursor, next) {
			return cursor, nil
		}
		cursor = next
	}
}

// pathFromEvent extracts the logical path and hash of an event's object.
func pathFromEvent(ev siastorage.ObjectEvent) (PathInfo, bool) {
	if ev.Object == nil {
		return PathInfo{}, false
	}
	env, err := decodeMetadata(ev.Object.Metadata())
	if err != nil {
		return PathInfo{}, false
	}
	p := env.logicalPath()
	if p == "" {
		return PathInfo{}, false
	}
	info := PathInfo{
		ObjectID: ev.Key.String(),
		Path:     p,
		Name:     env.Name,
		Updated:  ev.UpdatedAt,
		Size:     int64(ev.Object.Size()),
	}
	if info.Name == "" {
		info.Name = path.Base(p)
	}
	if env.TS != nil {
		info.Root = env.TS.Root
		_ = env.TS.Root
		info.SHA256 = env.TS.SHA256
		info.Size = env.TS.Size
		info.ModTime = env.TS.ModTime
		info.Machine = env.TS.Machine
		info.Legacy = env.TS.SHA256 == ""
	} else {
		info.Legacy = true
	}
	return info, true
}

// LivePaths materialises the current live object for every logical path. It is
// used by commands that need a point-in-time snapshot. Deleted events are
// ignored; the most recently updated live event wins a path.
func (r *Remote) LivePaths(ctx context.Context) (map[string]PathInfo, error) {
	live, _, err := r.LivePathsWithCursor(ctx)
	return live, err
}

// LivePathsWithCursor is LivePaths plus the event cursor reached by the scan,
// so a persisted index can resume incrementally from this point.
func (r *Remote) LivePathsWithCursor(ctx context.Context) (map[string]PathInfo, slabs.Cursor, error) {
	live := make(map[string]PathInfo)
	cursor, err := r.eventsFrom(ctx, slabs.Cursor{}, func(ev siastorage.ObjectEvent) error {
		if ev.Deleted || ev.Object == nil {
			return nil
		}
		info, ok := pathFromEvent(ev)
		if !ok {
			return nil
		}
		// Events arrive in (updatedAt, key) order, but a same-second update can
		// land either way, so prefer the newer timestamp explicitly.
		if prev, dup := live[info.Path]; dup && prev.Updated.After(info.Updated) {
			return nil
		}
		live[info.Path] = info
		return nil
	})
	if err != nil {
		return nil, cursor, err
	}
	return live, cursor, nil
}

// LiveObjects returns every live object with a logical path, one entry per
// object (not per path). Uploading to a path that already holds a file keeps
// the previous object, so one path can have several objects; LivePaths shows
// only the newest of them, and this is how the earlier ones are found.
func (r *Remote) LiveObjects(ctx context.Context) ([]PathInfo, error) {
	byKey := make(map[string]PathInfo)
	deleted := make(map[string]time.Time)
	err := r.Events(ctx, func(ev siastorage.ObjectEvent) error {
		key := ev.Key.String()
		if ev.Deleted || ev.Object == nil {
			if t, ok := deleted[key]; !ok || ev.UpdatedAt.After(t) {
				deleted[key] = ev.UpdatedAt
			}
			return nil
		}
		info, ok := pathFromEvent(ev)
		if !ok {
			return nil
		}
		if prev, dup := byKey[key]; dup && prev.Updated.After(info.Updated) {
			return nil
		}
		byKey[key] = info
		return nil
	})
	if err != nil {
		return nil, err
	}
	out := make([]PathInfo, 0, len(byKey))
	for key, info := range byKey {
		if t, ok := deleted[key]; ok && !t.Before(info.Updated) {
			continue
		}
		out = append(out, info)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Updated.Before(out[j].Updated) })
	return out, nil
}

// earlierCopies returns the objects stored at entry's path other than the
// current one (entry), oldest first.
func earlierCopies(all []PathInfo, entry *IndexEntry) []PathInfo {
	var out []PathInfo
	for _, info := range all {
		if info.Path == entry.Path && info.ObjectID != entry.ObjectID {
			out = append(out, info)
		}
	}
	return out
}

// Paths returns live objects whose path starts with prefix (slash-separated).
// An empty prefix returns everything.
//
// Version and trash entries store their namespace *relative to the object path*
// (see versions.go), so a requested prefix that falls inside one of those
// namespaces is matched against the part after the marker instead. Without this
// a call like Paths("<prefix>/.tessera-versions/a.txt") would never match the
// stored "<prefix>/.tessera-versions/"+"a.txt/<stamp>-<sha>".
func (r *Remote) Paths(ctx context.Context, prefix string) (map[string]PathInfo, error) {
	all, err := r.LivePaths(ctx)
	if err != nil {
		return nil, err
	}
	prefix = strings.Trim(prefix, "/")
	if prefix == "" {
		return all, nil
	}
	out := make(map[string]PathInfo)
	for p, info := range all {
		if matchesNamespacePrefix(p, prefix) {
			out[p] = info
		}
	}
	return out, nil
}

// matchesNamespacePrefix reports whether stored path p belongs to the requested
// namespace prefix, accounting for entries held in the version/trash stores.
func matchesNamespacePrefix(p, prefix string) bool {
	if p == prefix || strings.HasPrefix(p, prefix+"/") {
		return true
	}
	for _, ns := range []string{VersionsPrefix, TrashPrefix} {
		marker := "/" + ns + "/"
		i := strings.Index(p, marker)
		if i < 0 {
			continue
		}
		// The part of the request that lives inside the namespace.
		rel := ""
		if strings.HasPrefix(prefix, p[:i+len(marker)]) {
			rel = strings.TrimPrefix(prefix, p[:i+len(marker)])
		} else {
			continue
		}
		storedRel := p[i+len(marker):]
		if rel == "" || strings.HasPrefix(storedRel, rel+"/") {
			return true
		}
	}
	return false
}

// HeadPath looks up a single logical path. Legacy objects are matched by their
// bare name too, so files uploaded before this version stay reachable.
func (r *Remote) HeadPath(ctx context.Context, p string) (PathInfo, error) {
	live, err := r.LivePaths(ctx)
	if err != nil {
		return PathInfo{}, err
	}
	if info, ok := live[p]; ok {
		return info, nil
	}
	// Backwards compatibility: a legacy object whose metadata has no path is
	// addressed by its filename.
	for _, info := range live {
		if info.Legacy && (info.Name == p || info.Path == p) {
			return info, nil
		}
	}
	return PathInfo{}, fmt.Errorf("%w: %s (run 'tessera list %s' to see current paths)", errNotFound, p, path.Dir(p))
}

// uploadRequest describes one file to store.
type uploadRequest struct {
	LocalPath string
	RelPath   string // logical path (remote prefix already applied)
	Name      string
	Hash      string
	Size      int64
	Mode      os.FileMode
	ModTime   time.Time
	Root      string
}

// uploadBodyWithEmptyFileSentinel returns the reader to hand to the SDK for
// an upload. A zero-length local file (size == 0) is replaced with a single
// byte so indexd always has at least one real slab to pin (it rejects any
// object with zero slabs: ErrObjectMinimumSlabs, kept as a server rule by
// product decision -- see emptyFileSentinel in util.go). Any non-empty file
// passes r through unchanged.
func uploadBodyWithEmptyFileSentinel(r io.Reader, size int64) io.Reader {
	if size == 0 {
		return strings.NewReader(emptyFileSentinel)
	}
	return r
}

// Upload streams a file to the network and pins it, attaching the sync
// descriptor to the object metadata. It returns the new object's PathInfo.
func (r *Remote) Upload(ctx context.Context, req uploadRequest, onProgress func(int64)) (PathInfo, error) {
	f, err := os.Open(req.LocalPath)
	if err != nil {
		return PathInfo{}, fmt.Errorf("open %s: %w", req.LocalPath, err)
	}
	defer f.Close()

	// Empty-file client sentinel (2026-11-17): see uploadBodyWithEmptyFileSentinel.
	body := uploadBodyWithEmptyFileSentinel(f, req.Size)

	meta, err := encodeMetadata(req.Name, &tsMeta{
		Root:    req.Root,
		Path:    req.RelPath,
		SHA256:  req.Hash,
		Size:    req.Size,
		Mode:    fmt.Sprintf("%04o", req.Mode.Perm()),
		ModTime: req.ModTime.UTC().Truncate(time.Millisecond),
		Machine: machineName(),
	})
	if err != nil {
		return PathInfo{}, err
	}

	obj := siastorage.NewEmptyObject()
	obj.UpdateMetadata(meta)

	// Live progress (stderr): encoding -> uploading shards X/N -> pinning.
	// A batch caller owns the bar (bar == nil here) and counts whole files.
	bar := transferProgress
	if r.inBatch {
		bar = nil
	}
	shardsTotal := uploadShardTotal(req.Size)
	var shardMu sync.Mutex
	shardsDone := 0
	bar.Start("↑ "+req.Name, req.Size, "encoding")
	// Per file: how many 40 MiB slabs this upload uses, how much is stored,
	// and how much is sent to hosts. The padding sentence is only for a file
	// that does not fill its slab.
	if !quietMode {
		fmt.Fprintln(os.Stderr, uploadWireNote(req.Size))
	}
	defer bar.Finish()
	opts := []siastorage.UploadOption{
		siastorage.WithRedundancy(dataShards, parityShards),
		siastorage.WithUploadHostDropouts(r.noteHostDropout),
	}
	if bar != nil {
		opts = append(opts, siastorage.WithUploadProgress(func(siastorage.ShardProgress) {
			shardMu.Lock()
			shardsDone++
			n := shardsDone
			shardMu.Unlock()
			if n > shardsTotal {
				n = shardsTotal
			}
			bar.Shards(n, shardsTotal)
			bar.SetDone(req.Size * int64(n) / int64(shardsTotal))
		}))
	}

	err = r.sdk.Upload(ctx, &obj, body, opts...)
	if err != nil {
		return PathInfo{}, fmt.Errorf("upload %s: %w", req.RelPath, err)
	}
	bar.SetDone(req.Size)
	bar.SetPhase("pinning")
	if err := r.pinObject(ctx, obj); err != nil {
		return PathInfo{}, fmt.Errorf("pin %s: %w", req.RelPath, err)
	}
	if onProgress != nil {
		onProgress(req.Size)
	}

	return PathInfo{
		ObjectID: obj.ID().String(),
		Path:     req.RelPath,
		Name:     req.Name,
		Root:     req.Root,
		SHA256:   req.Hash,
		Size:     req.Size,
		ModTime:  req.ModTime,
		Machine:  machineName(),
		Updated:  time.Now(),
	}, nil
}

// slabBytes is one erasure-coded slab: 10 data shards × 4 MiB.
const slabBytes = int64(40) << 20

// uploadWireNote describes this file's slabs. Stored size is the whole slabs
// (40 MiB each). Sent size is 30 shards × 4 MiB per slab, which is what the
// hosts receive. The padding explanation is only for a file under one slab;
// a larger file's slab count already shows how it was split.
func uploadWireNote(size int64) string {
	slabs := int64(1)
	if size > 0 {
		slabs = (size + slabBytes - 1) / slabBytes
	}
	word := "slabs"
	if slabs == 1 {
		word = "slab"
	}
	stored := slabs * 40
	sent := slabs * 30 * 4
	note := fmt.Sprintf("  Note: %d %s of 40 MiB — %d MiB stored, %d MiB sent to hosts (30 shards × 4 MiB per slab).", slabs, word, stored, sent)
	if size < slabBytes {
		note += "\n  Tessera pads each file up to a 40 MiB slab, then splits it into 30 pieces of 4 MiB"
		note += "\n  (plus spares) across hosts."
	}
	return note
}

// PackedUploadOutcome is the result of uploading one file in a batch. Err is
// set for that file only; a failure never invalidates the other outcomes.
type PackedUploadOutcome struct {
	Info PathInfo
	Err  error
}

// uploadCandidate pairs one local file with the logical path it should be
// stored at remotely. It is the unit uploadMany prepares and transfers.
type uploadCandidate struct {
	LocalPath  string
	RemotePath string
}

// uploadError reports one candidate's failure without aborting the batch.
type uploadError struct {
	RemotePath string
	Err        error
}

// uploadMany prepares every candidate and transfers each of them. Identical
// content is not skipped. Exactly one remaining file goes through uploadOne so
// the single-file path's behavior is preserved; two or more share one packed
// session. Per-file failures are returned without stopping the rest. It returns
// the number of files uploaded and the bytes actually transferred.
func uploadMany(ctx context.Context, rt *Remote, idx *Index, candidates []uploadCandidate) (uploaded int, bytes int64, errs []uploadError) {
	var pending []uploadRequest
	for _, c := range candidates {
		req, already, err := prepareUpload(ctx, rt, idx, c.LocalPath, c.RemotePath)
		if err != nil {
			errs = append(errs, uploadError{RemotePath: c.RemotePath, Err: err})
			continue
		}
		if already {
			uploaded++
			continue
		}
		pending = append(pending, req)
	}
	if len(pending) == 0 {
		return uploaded, 0, errs
	}

	// Nothing to pack against: keep uploadOne's single-file behavior exactly.
	if len(pending) == 1 {
		req := pending[0]
		start := time.Now()
		info, err := rt.Upload(ctx, req, nil)
		if err != nil {
			errs = append(errs, uploadError{RemotePath: req.RelPath, Err: err})
		} else if rerr := recordUploaded(rt, idx, req, info, start); rerr != nil {
			errs = append(errs, uploadError{RemotePath: req.RelPath, Err: rerr})
		} else {
			uploaded++
			bytes += req.Size
		}
		return uploaded, bytes, errs
	}

	start := time.Now()
	var batchBytes int64
	for _, req := range pending {
		batchBytes += req.Size
	}
	bar := transferProgress
	filesDone := 0
	bar.Start(fmt.Sprintf("↑ %d files", len(pending)), batchBytes, fmt.Sprintf("uploading files 0/%d (packed)", len(pending)))
	rt.inBatch = true
	outcomes := rt.UploadBatch(ctx, pending, func(n int64) {
		filesDone++
		bar.Add(n)
		bar.SetPhase(fmt.Sprintf("uploading files %d/%d (packed)", filesDone, len(pending)))
	})
	rt.inBatch = false
	bar.Finish()
	for i, outcome := range outcomes {
		req := pending[i]
		if outcome.Err != nil {
			errs = append(errs, uploadError{RemotePath: req.RelPath, Err: outcome.Err})
			continue
		}
		if err := recordUploaded(rt, idx, req, outcome.Info, start); err != nil {
			errs = append(errs, uploadError{RemotePath: req.RelPath, Err: err})
			continue
		}
		uploaded++
		bytes += req.Size
	}
	return uploaded, bytes, errs
}

// uploadDir walks a local directory and uploads every regular file under the
// remote prefix, preserving relative paths. It batches with uploadMany so small
// files share slabs; the single-file command still goes through uploadOne.
func uploadDir(ctx context.Context, rt *Remote, idx *Index, root, prefix string) error {
	// A directory upload treats --as as a prefix so that nested files keep
	// their structure instead of all collapsing onto one remote path.
	clean, err := NormalizeRelPath(prefix)
	switch {
	case prefix == "" || err != nil:
		// No --as given: namespace it under tessera/ so a plain directory
		// upload cannot collide with another folder of the same name.
		prefix = path.Join("tessera", path.Base(filepath.ToSlash(root)))
	default:
		prefix = clean
	}

	ig, _ := newIgnore(root, nil)

	var candidates []uploadCandidate
	var skipped int
	if err := filepath.Walk(root, func(p string, info os.FileInfo, err error) error {
		if err != nil {
			return nil
		}
		rel := p
		if r, rerr := filepath.Rel(root, p); rerr == nil {
			rel = filepath.ToSlash(r)
		}
		if info.IsDir() {
			if rel != "." && ig.Match(rel, true) {
				skipped++
				return filepath.SkipDir
			}
			return nil
		}
		if !info.Mode().IsRegular() {
			return nil
		}
		if ig.Match(rel, false) || strings.HasPrefix(filepath.Base(p), ".tessera-tmp-") {
			skipped++
			return nil
		}
		candidates = append(candidates, uploadCandidate{
			LocalPath:  p,
			RemotePath: path.Join(prefix, filepath.ToSlash(rel)),
		})
		return nil
	}); err != nil {
		return fmt.Errorf("walk %s: %w", root, err)
	}
	if skipped > 0 {
		fmt.Fprintf(uploadOut, "Skipped %d ignored file(s) (see .tesseraignore).\n", skipped)
	}
	sort.Slice(candidates, func(i, j int) bool { return candidates[i].RemotePath < candidates[j].RemotePath })

	fmt.Fprintf(uploadOut, "Uploading %d file(s) from %s → %s/\n", len(candidates), root, prefix)
	uploaded, bytes, errs := uploadMany(ctx, rt, idx, candidates)
	for _, e := range errs {
		fmt.Fprintf(os.Stderr, "  ! %s: %v\n", e.RemotePath, e.Err)
		uploadResults.Failed = append(uploadResults.Failed, uploadJSONFailure{Path: e.RemotePath, Error: e.Err.Error()})
	}
	if failed := len(candidates) - uploaded; failed > 0 {
		fmt.Fprintf(uploadOut, "Done: %d/%d uploaded, %d failed, %s\n", uploaded, len(candidates), failed, formatBytes(uint64(bytes)))
		return folderUploadFailure(failed, len(candidates), errs)
	}
	fmt.Fprintf(uploadOut, "Done: %d/%d uploaded, %s\n", uploaded, len(candidates), formatBytes(uint64(bytes)))
	return nil
}

// folderUploadFailure is the error for a folder upload in which some files
// failed (the command then exits non-zero). When one of the failures is a
// payment refusal it is wrapped, so the caller prints the top-up guidance.
func folderUploadFailure(failed, total int, errs []uploadError) error {
	for _, e := range errs {
		if _, ok := asPaymentRequired(e.Err); ok {
			return fmt.Errorf("%d of %d file(s) failed to upload: %w", failed, total, e.Err)
		}
	}
	return fmt.Errorf("%d of %d file(s) failed to upload (listed above)", failed, total)
}

// UploadBatch uploads multiple files through one PackedUpload session so small
// files share slabs instead of each paying a full slab of padding. It returns
// one outcome per request, in the same order as reqs.
//
// A file that cannot be opened, is empty, or errors while being read is
// reported in its own outcome and the remaining files still upload and pin.
// That is the SDK's documented dead-padding behaviour: bytes read before a
// failed Add stay in the current slab as padding, and Add remains usable.
func (r *Remote) UploadBatch(ctx context.Context, reqs []uploadRequest, onProgress func(int64)) []PackedUploadOutcome {
	out := make([]PackedUploadOutcome, len(reqs))
	if len(reqs) == 0 {
		return out
	}
	// Nothing to pack against: keep the existing single-file path, including
	// its handling of zero-byte files.
	if len(reqs) == 1 {
		info, err := r.Upload(ctx, reqs[0], onProgress)
		out[0] = PackedUploadOutcome{Info: info, Err: err}
		return out
	}

	pu, err := r.sdk.UploadPacked(siastorage.WithRedundancy(dataShards, parityShards))
	if err != nil {
		for i := range out {
			out[i].Err = fmt.Errorf("start packed upload: %w", err)
		}
		return out
	}
	defer pu.Close()

	// Metadata is independent of the packed byte stream, so encode it up front
	// and fail only the file whose descriptor is too large.
	metas := make([][]byte, len(reqs))
	pending := make([]int, 0, len(reqs))
	for i, req := range reqs {
		meta, err := encodeMetadata(req.Name, &tsMeta{
			Root:    req.Root,
			Path:    req.RelPath,
			SHA256:  req.Hash,
			Size:    req.Size,
			Mode:    fmt.Sprintf("%04o", req.Mode.Perm()),
			ModTime: req.ModTime.UTC().Truncate(time.Millisecond),
			Machine: machineName(),
		})
		if err != nil {
			out[i].Err = err
			continue
		}
		metas[i] = meta
		pending = append(pending, i)
	}

	var added []int
	var emptyIdxs []int
	for len(pending) > 0 {
		// Prefer a file that fits in the current slab, per PackedUpload's own
		// guidance; a file larger than Remaining simply spans into the next.
		pick := 0
		remaining := pu.Remaining()
		for j, idx := range pending {
			if reqs[idx].Size <= remaining {
				pick = j
				break
			}
		}
		idx := pending[pick]
		pending = append(pending[:pick], pending[pick+1:]...)

		f, err := os.Open(reqs[idx].LocalPath)
		if err != nil {
			out[idx].Err = fmt.Errorf("open %s: %w", reqs[idx].RelPath, err)
			continue
		}
		// PackedUpload rejects empty objects. Defer zero-byte files until
		// after the packed session has settled so a separate upload never
		// races the packed stream's background worker.
		if fi, statErr := f.Stat(); statErr == nil && fi.Size() == 0 {
			f.Close()
			emptyIdxs = append(emptyIdxs, idx)
			continue
		}
		_, addErr := pu.Add(ctx, f)
		f.Close()
		if addErr != nil {
			out[idx].Err = fmt.Errorf("upload %s: %w", reqs[idx].RelPath, addErr)
			continue
		}
		added = append(added, idx)
	}

	if len(added) > 0 {
		objects, err := pu.Finalize(ctx)
		if err != nil {
			for _, idx := range added {
				out[idx].Err = fmt.Errorf("finalize packed upload: %w", err)
			}
		} else if len(objects) != len(added) {
			for _, idx := range added {
				out[idx].Err = fmt.Errorf("packed upload returned %d objects for %d files", len(objects), len(added))
			}
		} else {
			for i, obj := range objects {
				idx := added[i]
				req := reqs[idx]
				// Object IDs hash the slab layout only, so attaching the per-file
				// descriptor after Finalize is safe and is what makes each file
				// independently addressable.
				obj.UpdateMetadata(metas[idx])
				if err := r.pinObject(ctx, obj); err != nil {
					out[idx].Err = fmt.Errorf("pin %s: %w", req.RelPath, err)
					continue
				}
				if onProgress != nil {
					onProgress(req.Size)
				}
				out[idx] = PackedUploadOutcome{Info: PathInfo{
					ObjectID: obj.ID().String(),
					Path:     req.RelPath,
					Name:     req.Name,
					Root:     req.Root,
					SHA256:   req.Hash,
					Size:     req.Size,
					ModTime:  req.ModTime,
					Machine:  machineName(),
					Updated:  time.Now(),
				}}
			}
		}
	}

	// Zero-byte files cannot join a PackedUpload (it rejects empty objects).
	// Upload them through the ordinary single-file path once the packed
	// session has settled. Close first so the packed worker is never racing
	// this separate upload; Close is idempotent and the deferred Close is a
	// no-op afterwards.
	if len(emptyIdxs) > 0 {
		_ = pu.Close()
		for _, idx := range emptyIdxs {
			info, err := r.Upload(ctx, reqs[idx], onProgress)
			out[idx] = PackedUploadOutcome{Info: info, Err: err}
		}
	}
	return out
}

// DeleteObject unpins an object by its hex key. Deleting a nonexistent object
// is a no-op, which makes retries safe.
func (r *Remote) DeleteObject(ctx context.Context, objectID string) error {
	key, err := parseObjectID(objectID)
	if err != nil {
		return fmt.Errorf("bad object id %q: %w", objectID, err)
	}
	if err := r.sdk.DeleteObject(ctx, key); err != nil {
		if isNotFound(err) {
			return nil
		}
		return err
	}
	return nil
}

// noteHostDropout records a host removed from an upload. TESSERA_LOG_SHARD_FAILURES=1
// also prints a stderr line in the same shape as a download shard failure,
// plus the error text. --json includes the same records.
func (r *Remote) noteHostDropout(d siastorage.HostDropout) {
	rec := shardFailure{
		Host:   d.HostKey.String(),
		Slab:   d.SlabIndex,
		Kind:   d.Kind.String(),
		Reason: d.Reason,
	}
	if os.Getenv("TESSERA_LOG_SHARD_FAILURES") == "1" {
		fmt.Fprintf(os.Stderr, "SHARDFAIL host=%s slab=%d kind=%s reason=%q\n", rec.Host, rec.Slab, rec.Kind, rec.Reason)
	}
	r.dropMu.Lock()
	r.dropouts = append(r.dropouts, rec)
	r.dropMu.Unlock()
}

// shardFailures returns the host dropouts recorded for this remote.
func (r *Remote) shardFailures() []shardFailure {
	r.dropMu.Lock()
	defer r.dropMu.Unlock()
	if len(r.dropouts) == 0 {
		return []shardFailure{}
	}
	out := make([]shardFailure, len(r.dropouts))
	copy(out, r.dropouts)
	return out
}

// withDownloadShardFailures appends a WithDownloadShardFailures option when
// TESSERA_LOG_SHARD_FAILURES is set, so a probe/benchmark can opt into a
// structured per-failure stderr line without changing default CLI output or
// behavior for normal users. Additive-only: no new flag, no JSON field, no
// change to exit codes.
//
// Line format: "SHARDFAIL host=<hex pubkey> slab=<index> kind=<token>"
// using the same kind tokens as tessera-sdk's (Rust) probe report
// (out_of_funds / transport / host_refused_other / unknown), so either
// client's log can feed the same parser.
func withDownloadShardFailures() []siastorage.DownloadOption {
	if os.Getenv("TESSERA_LOG_SHARD_FAILURES") == "" {
		return nil
	}
	return []siastorage.DownloadOption{siastorage.WithDownloadShardFailures(func(f siastorage.ShardFailure) {
		fmt.Fprintf(os.Stderr, "SHARDFAIL host=%s slab=%d kind=%s\n", f.HostKey.String(), f.SlabIndex, f.Kind)
	})}
}

// Download streams an object to a local file atomically and sets its mtime to
// the recorded source mtime so subsequent runs agree it is unchanged.
func (r *Remote) Download(ctx context.Context, info PathInfo, dest string, mode os.FileMode) (int64, error) {
	return r.DownloadRange(ctx, info, dest, mode, byteRange{})
}

// DownloadRange downloads part of an object (rng resolved against info.Size;
// the zero byteRange means the whole object). The SDK fetches only the slabs
// covering the range.
func (r *Remote) DownloadRange(ctx context.Context, info PathInfo, dest string, mode os.FileMode, rng byteRange) (int64, error) {
	n, _, err := r.downloadRangeHash(ctx, info, dest, mode, rng)
	return n, err
}

// DownloadRangeBytes reads a byte range into memory. Mount adapters use this
// for random-access reads without writing a full local copy.
func (r *Remote) DownloadRangeBytes(ctx context.Context, info PathInfo, offset, length int64) ([]byte, error) {
	key, err := parseObjectID(info.ObjectID)
	if err != nil {
		return nil, fmt.Errorf("bad object reference for %s: %w", info.Path, err)
	}
	obj, err := r.sdk.Object(ctx, key)
	if err != nil {
		return nil, fmt.Errorf("fetch %s (object %s): %w", info.Path, shortHash(info.ObjectID), err)
	}
	rng := byteRange{Set: true, Offset: uint64(offset), Length: uint64(length)}
	if length <= 0 {
		rng.Length = 0
	}
	resolved, _, err := rng.resolve(info.Size)
	if err != nil {
		if offset >= info.Size {
			return nil, nil
		}
		return nil, err
	}
	rc, err := r.sdk.Download(obj, resolved.downloadOptions()...)
	if err != nil {
		return nil, fmt.Errorf("download %s: %w", info.Path, err)
	}
	defer rc.Close()
	return io.ReadAll(rc)
}

// downloadRangeHash is DownloadRange that also returns the SHA-256 of the
// bytes written. A full download of an object with a stored hash is checked
// before it replaces dest: on a mismatch it returns *ErrIntegrity and dest is
// left as it was. Range downloads are not checked (there is no reference hash
// for a slice).
func (r *Remote) downloadRangeHash(ctx context.Context, info PathInfo, dest string, mode os.FileMode, rng byteRange) (int64, string, error) {
	key, err := parseObjectID(info.ObjectID)
	if err != nil {
		return 0, "", fmt.Errorf("bad object reference for %s: %w", info.Path, err)
	}
	obj, err := r.sdk.Object(ctx, key)
	if err != nil {
		return 0, "", fmt.Errorf("fetch %s (object %s): %w — if this persists, run 'tessera index --rebuild'", info.Path, shortHash(info.ObjectID), err)
	}
	rc, err := r.sdk.Download(obj, append(rng.downloadOptions(), withDownloadShardFailures()...)...)
	if err != nil {
		return 0, "", fmt.Errorf("download %s: %w", info.Path, err)
	}
	defer rc.Close()

	total := info.Size
	if rng.Set {
		total = int64(rng.Length)
	}
	bar := transferProgress
	bar.Start("↓ "+path.Base(info.Path), total, "downloading")
	defer bar.Finish()
	n, got, err := writeVerified(dest, &countingReader{r: rc, fn: bar.Add}, mode, info.Path, expectedHash(info, rng))
	if err != nil {
		return n, got, err
	}
	if rng.Set && n != total {
		return n, got, fmt.Errorf("download %s: got %d bytes for range %d-%d, expected %d", info.Path, n, rng.Offset, rng.end()-1, total)
	}
	if !rng.Set && !info.ModTime.IsZero() {
		_ = os.Chtimes(dest, info.ModTime, info.ModTime)
	}
	return n, got, nil
}

// expectedHash is the hash a download must match before it may replace its
// target: the stored hash for a full download, nothing for a range.
func expectedHash(info PathInfo, rng byteRange) string {
	if rng.Set {
		return ""
	}
	return info.SHA256
}

// ErrIntegrity reports downloaded bytes whose SHA-256 differs from the hash
// stored when the file was uploaded.
type ErrIntegrity struct {
	Path     string
	Expected string
	Got      string
}

func (e *ErrIntegrity) Error() string {
	return fmt.Sprintf("integrity check failed for %s: expected %s, got %s", e.Path, shortHash(e.Expected), shortHash(e.Got))
}

// writeVerified streams r into dest atomically while hashing it. When want is
// set, the hash is compared after the bytes are on disk but before the rename,
// so a mismatch never replaces dest. It returns the bytes written and the hash.
func writeVerified(dest string, r io.Reader, mode os.FileMode, name, want string) (int64, string, error) {
	h := sha256.New()
	var got string
	n, err := copyFileAtomicVerify(dest, io.TeeReader(r, h), mode, func() error {
		got = hex.EncodeToString(h.Sum(nil))
		if want != "" && got != want {
			return &ErrIntegrity{Path: name, Expected: want, Got: got}
		}
		return nil
	})
	return n, got, err
}

// hashStream reads r to the end without storing it and checks its SHA-256
// against want. It returns the bytes read and the hash; a mismatch is
// *ErrIntegrity. An empty want only computes the hash.
func hashStream(r io.Reader, name, want string) (int64, string, error) {
	h := sha256.New()
	n, err := io.Copy(h, r)
	if err != nil {
		return n, "", err
	}
	got := hex.EncodeToString(h.Sum(nil))
	if want != "" && got != want {
		return n, got, &ErrIntegrity{Path: name, Expected: want, Got: got}
	}
	return n, got, nil
}

// VerifyHash downloads an object without writing it anywhere and checks its
// SHA-256 against the hash stored at upload (info.SHA256). It returns the
// bytes read; a mismatch is *ErrIntegrity. Objects with no stored hash are
// only read.
func (r *Remote) VerifyHash(ctx context.Context, info PathInfo) (int64, error) {
	key, err := parseObjectID(info.ObjectID)
	if err != nil {
		return 0, fmt.Errorf("bad object reference for %s: %w", info.Path, err)
	}
	obj, err := r.sdk.Object(ctx, key)
	if err != nil {
		return 0, fmt.Errorf("fetch %s (object %s): %w", info.Path, shortHash(info.ObjectID), err)
	}
	rc, err := r.sdk.Download(obj)
	if err != nil {
		return 0, fmt.Errorf("download %s: %w", info.Path, err)
	}
	defer rc.Close()
	bar := transferProgress
	bar.Start("✓ "+path.Base(info.Path), info.Size, "verifying")
	defer bar.Finish()
	n, _, err := hashStream(&countingReader{r: rc, fn: bar.Add}, info.Path, info.SHA256)
	return n, err
}

// Reattach rewrites an object's metadata to point at a new path without
// re-uploading its data.
//
// An object has exactly one logical path, so this is a move, not a copy: when
// reusing an object for a second path the caller must clear the original path
// by passing oldPath == "", otherwise the first path would be stolen (it would
// simply stop existing under its own name).
func (r *Remote) Reattach(ctx context.Context, from PathInfo, newPath, root string) (PathInfo, error) {
	if from.SHA256 == "" {
		return PathInfo{}, fmt.Errorf("cannot reattach legacy object %s without a hash", from.Path)
	}
	key, err := parseObjectID(from.ObjectID)
	if err != nil {
		return PathInfo{}, err
	}
	obj, err := r.sdk.Object(ctx, key)
	if err != nil {
		return PathInfo{}, fmt.Errorf("read %s (object %s): %w", from.Path, shortHash(from.ObjectID), err)
	}
	meta, err := encodeMetadata(path.Base(newPath), &tsMeta{
		Root:    root,
		Path:    newPath,
		SHA256:  from.SHA256,
		Size:    from.Size,
		ModTime: from.ModTime,
		Machine: machineName(),
	})
	if err != nil {
		return PathInfo{}, err
	}
	// Re-attaching to the same path is a metadata refresh; either way the
	// previous object identity is fully described by the metadata we write.
	obj.UpdateMetadata(meta)
	if err := r.pinObject(ctx, obj); err != nil {
		return PathInfo{}, fmt.Errorf("reattach %s: %w", newPath, err)
	}

	// Verify the rewrite landed before reporting success. Reads are subject to
	// the indexer's own consistency, so retry briefly; a silent failure here
	// would make a path disappear from every machine.
	var lastErr error
	for attempt := 0; attempt < 4; attempt++ {
		got, err := r.sdk.Object(ctx, key)
		if err == nil {
			env, derr := decodeMetadata(got.Metadata())
			if derr == nil && env.TS != nil && env.TS.Path == newPath {
				from.Path = newPath
				from.Root = root
				from.Name = path.Base(newPath)
				from.Updated = time.Now()
				return from, nil
			}
			lastErr = fmt.Errorf("metadata still reports %q", env.logicalPath())
		} else {
			lastErr = err
		}
		select {
		case <-ctx.Done():
			return PathInfo{}, ctx.Err()
		case <-time.After(300 * time.Millisecond):
		}
	}
	return PathInfo{}, fmt.Errorf("reattach %s did not take effect: %w", newPath, lastErr)
}

// machineName returns a stable short hostname used in conflict copies.
func machineName() string {
	h, err := os.Hostname()
	if err != nil || h == "" {
		return "unknown"
	}
	if i := strings.IndexByte(h, '.'); i > 0 {
		h = h[:i]
	}
	return h
}

// parseObjectID converts a hex object key into the SDK's hash type.
func parseObjectID(s string) (types.Hash256, error) {
	var h types.Hash256
	if err := h.UnmarshalText([]byte(s)); err != nil {
		return h, err
	}
	return h, nil
}

// isNotFound reports whether an error is the indexer's missing-object response.
func isNotFound(err error) bool {
	if err == nil {
		return false
	}
	s := err.Error()
	return strings.Contains(s, "object not found") ||
		strings.Contains(s, "not found") ||
		strings.Contains(s, "404")
}

// sortedPaths gives deterministic ordering for output and tests.
func sortedPaths(m map[string]PathInfo) []string {
	out := make([]string, 0, len(m))
	for p := range m {
		out = append(out, p)
	}
	sort.Strings(out)
	return out
}

// marshalMetadata is a test seam for verifying the envelope round-trip.
func marshalMetadata(name string, m *tsMeta) (json.RawMessage, error) {
	b, err := encodeMetadata(name, m)
	return json.RawMessage(b), err
}
