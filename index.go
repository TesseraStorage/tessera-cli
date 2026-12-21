package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"go.sia.tech/core/types"
	"go.sia.tech/indexd/slabs"
)

// IndexEntry is one live object in the local index.
type IndexEntry struct {
	Path string `json:"path"`
	Name string `json:"name"`
	// Root is the sync root *id* that owns this path (not the remote prefix).
	Root string `json:"root,omitempty"`
	// RootID records which sync folder manages this path, so per-root
	// namespaces (versions, trash) can be derived without guessing.
	RootID   string    `json:"sync_root,omitempty"`
	ObjectID string    `json:"object_id"`
	SHA256   string    `json:"sha256,omitempty"`
	Size     int64     `json:"size"`
	ModTime  time.Time `json:"mod_time,omitempty"`
	Updated  time.Time `json:"updated"`
	Machine  string    `json:"machine,omitempty"`
	Legacy   bool      `json:"legacy,omitempty"`
}

// Index is a local cache of the account's objects, keyed by logical path. It
// exists so `list`/`find`/`download`/`delete` do not have to walk the whole
// object-event log on the indexer for every invocation.
type Index struct {
	Schema    int                    `json:"schema"`
	BuiltAt   time.Time              `json:"built_at"`
	AccountID string                 `json:"account_id"`
	Paths     map[string]*IndexEntry `json:"paths"`
	// EventCursor is the high-water mark of the object-event log already
	// reflected in this index. It lets refreshIndex apply only events that
	// happened since the last complete scan instead of re-reading the whole
	// history on every command.
	EventCursor *Cursor `json:"event_cursor,omitempty"`

	// byHashCache is a derived lookup rebuilt on first use; it is never
	// serialised.
	byHashCache map[string]*IndexEntry `json:"-"`
}

const indexSchema = 1

func indexPath() (string, error) {
	dir, err := configDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(dir, "index.json"), nil
}

// indexLockPath is the exclusive lock that serializes load-modify-save of
// the shared account index. Without it two processes (watcher + manual
// command, or two agents) can each load the same version and the later
// save silently drops the earlier process's updates.
func indexLockPath() (string, error) {
	p, err := indexPath()
	if err != nil {
		return "", err
	}
	return p + ".lock", nil
}

// acquireIndexLock takes an exclusive advisory lock for the shared index.
// Stale locks from a dead process are reclaimed. The returned function
// releases it.
func acquireIndexLock() (func(), error) {
	p, err := indexLockPath()
	if err != nil {
		return nil, err
	}
	if err := os.MkdirAll(filepath.Dir(p), 0700); err != nil {
		return nil, err
	}
	if data, err := os.ReadFile(p); err == nil {
		var info struct {
			PID     int       `json:"pid"`
			Started time.Time `json:"started"`
			Host    string    `json:"host"`
		}
		if json.Unmarshal(data, &info) == nil {
			if info.Host != machineName() || !processAlive(info.PID) {
				_ = removeLockFile(p)
			} else {
				return nil, fmt.Errorf("another tessera command is updating the local index (pid %d since %s); wait for it or remove %s",
					info.PID, info.Started.Format(time.RFC3339), p)
			}
		}
	}
	payload, _ := json.Marshal(map[string]interface{}{
		"pid":     os.Getpid(),
		"started": time.Now(),
		"host":    machineName(),
	})
	f, err := os.OpenFile(p, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if err != nil {
		return nil, fmt.Errorf("cannot take index lock %s: %w", p, err)
	}
	if _, err := f.Write(payload); err != nil {
		f.Close()
		_ = removeLockFile(p)
		return nil, err
	}
	f.Close()
	return func() { _ = removeLockFile(p) }, nil
}

// updateIndex runs a mutation against a freshly loaded index under the
// exclusive lock, then saves. This is the safe way to change the shared
// index when more than one tessera process may be running.
func updateIndex(mutator func(*Index) error) error {
	release, err := acquireIndexLock()
	if err != nil {
		return err
	}
	defer release()
	idx, err := loadIndex()
	if err != nil {
		return err
	}
	if err := mutator(idx); err != nil {
		return err
	}
	return idx.save()
}

// loadIndex reads the local index, returning an empty one when absent.
func loadIndex() (*Index, error) {
	p, err := indexPath()
	if err != nil {
		return nil, err
	}
	data, err := os.ReadFile(p)
	if err != nil {
		if os.IsNotExist(err) {
			return &Index{Schema: indexSchema, Paths: map[string]*IndexEntry{}}, nil
		}
		return nil, err
	}
	idx := &Index{Schema: indexSchema, Paths: map[string]*IndexEntry{}}
	if err := json.Unmarshal(data, idx); err != nil {
		return nil, fmt.Errorf("corrupt index at %s (run 'tessera index --rebuild'): %w", p, err)
	}
	if idx.Schema != indexSchema {
		return nil, fmt.Errorf("index at %s uses schema %d (run 'tessera index --rebuild')", p, idx.Schema)
	}
	if idx.Paths == nil {
		idx.Paths = make(map[string]*IndexEntry)
	}
	return idx, nil
}

func (i *Index) save() error {
	p, err := indexPath()
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(p), 0700); err != nil {
		return err
	}
	i.Schema = indexSchema
	data, err := json.Marshal(i)
	if err != nil {
		return err
	}
	return writeFileAtomic(p, data, 0600)
}

func (i *Index) put(info PathInfo) {
	if i.Paths == nil {
		i.Paths = make(map[string]*IndexEntry)
	}
	i.byHashCache = nil
	i.Paths[info.Path] = &IndexEntry{
		Path:     info.Path,
		Name:     info.Name,
		RootID:   info.Root,
		ObjectID: info.ObjectID,
		SHA256:   info.SHA256,
		Size:     info.Size,
		ModTime:  info.ModTime,
		Updated:  info.Updated,
		Machine:  info.Machine,
		Legacy:   info.Legacy,
	}
}

func (i *Index) remove(path string) {
	delete(i.Paths, path)
	i.byHashCache = nil
}

// removeObjectID drops every path currently pointing at one object. A moved
// object keeps its object id but changes logical path, so the old path must
// disappear when the move event is applied.
func (i *Index) removeObjectID(id string) bool {
	removed := false
	for p, e := range i.Paths {
		if e != nil && e.ObjectID == id {
			delete(i.Paths, p)
			removed = true
		}
	}
	if removed {
		i.byHashCache = nil
	}
	return removed
}

func storedCursor(c slabs.Cursor) *Cursor {
	out := &Cursor{After: c.After}
	var zero types.Hash256
	if c.Key != zero {
		out.Key = c.Key.String()
	}
	return out
}

// resumeCursor turns a persisted cursor into the query position for an
// incremental refresh. The server orders events by (updatedAt, key) with
// second-precision timestamps, so an event written later in the same second
// can sort before a cursor that already moved past that second. Re-reading the
// previous second catches those late events; applying an already-applied event
// again is harmless.
func resumeCursor(c *Cursor) slabs.Cursor {
	var start slabs.Cursor
	c.applyTo(&start)
	if !start.After.IsZero() {
		start.After = start.After.Add(-time.Second)
		start.Key = types.Hash256{}
	}
	return start
}

// applyIndexEvents applies incremental object events to an index. It returns
// true when the caller must fall back to a full rebuild: the event stream
// exposes only the latest state of each object, so a deletion event cannot
// reveal an older version that should now be current at the same path.
func applyIndexEvents(idx *Index, evs []syncEvent) bool {
	for _, ev := range evs {
		if ev.Deleted {
			if idx.removeObjectID(ev.Key) {
				return true
			}
			continue
		}
		if !ev.HasInfo {
			continue
		}
		info := ev.Info
		// An object has exactly one logical path. Reattaching it to a new path
		// updates the same object id, so drop the path it used to be indexed
		// under before recording the new one.
		for p, e := range idx.Paths {
			if e != nil && e.ObjectID == ev.Key && p != info.Path {
				idx.remove(p)
			}
		}
		if prev, dup := idx.Paths[info.Path]; dup && prev.Updated.After(info.Updated) {
			continue
		}
		idx.put(info)
	}
	return false
}

// rebuildIndex reconstructs the index from the indexer's full event history.
func rebuildIndex(ctx context.Context, rt *Remote, accountID string) (*Index, error) {
	live, cursor, err := rt.LivePathsWithCursor(ctx)
	if err != nil {
		return nil, err
	}
	idx := &Index{
		Schema:      indexSchema,
		BuiltAt:     time.Now(),
		AccountID:   accountID,
		Paths:       make(map[string]*IndexEntry, len(live)),
		EventCursor: storedCursor(cursor),
	}
	for _, info := range live {
		idx.put(info)
	}
	if err := idx.save(); err != nil {
		return nil, err
	}
	return idx, nil
}

// ensureIndex loads the index, building it from the indexer when missing or
// when it has gone stale relative to the account (for example after a sync on
// another machine). It is deliberately cheap: no rebuild unless needed.
func ensureIndex(ctx context.Context, rt *Remote, cfg *Config) (*Index, error) {
	idx, err := loadIndex()
	if err != nil {
		return nil, err
	}
	if idx.AccountID != cfg.AppID || len(idx.Paths) == 0 {
		return rebuildIndex(ctx, rt, cfg.AppID)
	}
	return idx, nil
}

// refreshIndex brings the local index up to date. A legacy index without a
// cursor, or one built for another account, is rebuilt once from the full
// event log. After that only events newer than the persisted cursor are
// fetched, which turns the usual case into one paginated request instead of a
// walk over the account's entire object-event history.
func refreshIndex(ctx context.Context, rt *Remote, cfg *Config) (*Index, error) {
	idx, err := loadIndex()
	if err != nil {
		return nil, err
	}
	if idx.AccountID != cfg.AppID || idx.EventCursor == nil {
		return rebuildIndex(ctx, rt, cfg.AppID)
	}

	cursor := resumeCursor(idx.EventCursor)
	for {
		evs, err := rt.ObjectEvents(ctx, cursor, 100)
		if err != nil {
			return nil, fmt.Errorf("refresh index: %w", err)
		}
		if len(evs) == 0 {
			break
		}
		if applyIndexEvents(idx, evs) {
			return rebuildIndex(ctx, rt, cfg.AppID)
		}
		last := evs[len(evs)-1]
		next := slabs.Cursor{After: last.UpdatedAt}
		if err := next.Key.UnmarshalText([]byte(last.Key)); err != nil {
			return nil, fmt.Errorf("refresh index: bad cursor key %q: %w", last.Key, err)
		}
		if sameCursor(cursor, next) {
			break
		}
		cursor = next
	}
	idx.EventCursor = storedCursor(cursor)
	idx.BuiltAt = time.Now()
	if err := idx.save(); err != nil {
		return nil, err
	}
	return idx, nil
}

// SortedPaths returns index entries ordered by path.
func (i *Index) SortedPaths() []*IndexEntry {
	out := make([]*IndexEntry, 0, len(i.Paths))
	for _, e := range i.Paths {
		out = append(out, e)
	}
	sort.Slice(out, func(a, b int) bool { return out[a].Path < out[b].Path })
	return out
}

// TotalSize sums the live objects' sizes.
func (i *Index) TotalSize() uint64 {
	var total uint64
	for _, e := range i.Paths {
		if e.Size > 0 {
			total += uint64(e.Size)
		}
	}
	return total
}

// lookup resolves a user-supplied path or name to an index entry. Exact path
// wins; a unique basename is accepted as a convenience, and an ambiguous
// basename is reported rather than silently picking one.
func (i *Index) lookup(name string) (*IndexEntry, error) {
	if e, ok := i.Paths[name]; ok {
		return e, nil
	}
	var matches []*IndexEntry
	for _, e := range i.Paths {
		// A bare file name never resolves to a trash or version copy.
		if isInternalPath(e.Path) {
			continue
		}
		if e.Name == name || e.Path == name {
			matches = append(matches, e)
		}
	}
	switch len(matches) {
	case 0:
		return nil, fmt.Errorf("%w: %s", errNotFound, name)
	case 1:
		return matches[0], nil
	default:
		var opts []string
		for _, m := range matches {
			opts = append(opts, m.Path)
		}
		sort.Strings(opts)
		const showMax = 8
		shown := opts
		if len(shown) > showMax {
			shown = shown[:showMax]
		}
		msg := fmt.Sprintf("%q matches %d files; use an explicit path, one of:\n    %s",
			name, len(opts), strings.Join(shown, "\n    "))
		if len(opts) > showMax {
			msg += fmt.Sprintf("\n    ... and %d more", len(opts)-showMax)
		}
		return nil, errors.New(msg)
	}
}

// isInternalPath reports whether a remote path is one of Tessera's own
// namespaces (the trash, or retained versions) rather than a user file. Such
// paths are not listed as files; 'tessera trash' and 'tessera versions'
// show them.
func isInternalPath(p string) bool {
	for _, ns := range []string{TrashPrefix, VersionsPrefix} {
		if p == ns || strings.HasPrefix(p, ns+"/") || strings.Contains(p, "/"+ns+"/") {
			return true
		}
	}
	return false
}
