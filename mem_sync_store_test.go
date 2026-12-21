package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"os"
	"path"
	"sync"
	"time"

	"go.sia.tech/indexd/slabs"
)

// memSyncStore is an in-memory object store used by scenario tests. It
// implements the same operations as Remote without talking to the network.
type memSyncStore struct {
	mu      sync.Mutex
	objects map[string]memObject
	byPath  map[string]string
	blocked bool
	seq     int
}

type memObject struct {
	info    PathInfo
	content []byte
	deleted bool
}

func newMemSyncStore() *memSyncStore {
	return &memSyncStore{
		objects: make(map[string]memObject),
		byPath:  make(map[string]string),
	}
}

func (m *memSyncStore) put(remotePath, content, machine string, mtime time.Time) PathInfo {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.putLocked(remotePath, []byte(content), machine, mtime)
}

func (m *memSyncStore) putLocked(remotePath string, content []byte, machine string, mtime time.Time) PathInfo {
	m.seq++
	sum := sha256.Sum256(content)
	hash := hex.EncodeToString(sum[:])
	if len(content) == 0 {
		hash = emptyFileSentinelHash
	}
	id := fmt.Sprintf("%064x", m.seq)
	info := PathInfo{
		ObjectID: id,
		Path:     remotePath,
		Name:     path.Base(remotePath),
		SHA256:   hash,
		Size:     int64(len(content)),
		ModTime:  mtime,
		Machine:  machine,
		Updated:  mtime,
	}
	m.objects[id] = memObject{info: info, content: append([]byte(nil), content...)}
	m.byPath[remotePath] = id
	return info
}

func (m *memSyncStore) contentAt(remotePath string) (string, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	id, ok := m.byPath[remotePath]
	if !ok {
		return "", false
	}
	obj, ok := m.objects[id]
	if !ok || obj.deleted {
		return "", false
	}
	return string(obj.content), true
}

func (m *memSyncStore) trashPaths() []string {
	m.mu.Lock()
	defer m.mu.Unlock()
	var out []string
	for p := range m.byPath {
		if isInternalPath(p) || isReservedSyncPath(p) {
			out = append(out, p)
		}
	}
	return out
}

func (m *memSyncStore) Upload(ctx context.Context, req uploadRequest, onProgress func(int64)) (PathInfo, error) {
	if m.blocked {
		return PathInfo{}, &paymentRequiredError{Reason: "insufficient_balance"}
	}
	data, err := os.ReadFile(req.LocalPath)
	if err != nil {
		return PathInfo{}, err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	info := m.putLocked(req.RelPath, data, machineName(), req.ModTime)
	info.Root = req.Root
	obj := m.objects[info.ObjectID]
	obj.info = info
	m.objects[info.ObjectID] = obj
	return info, nil
}

func (m *memSyncStore) UploadBatch(ctx context.Context, reqs []uploadRequest, onProgress func(int64)) []PackedUploadOutcome {
	out := make([]PackedUploadOutcome, len(reqs))
	for i, req := range reqs {
		info, err := m.Upload(ctx, req, onProgress)
		out[i] = PackedUploadOutcome{Info: info, Err: err}
	}
	return out
}

func (m *memSyncStore) Download(ctx context.Context, info PathInfo, dest string, mode os.FileMode) (int64, error) {
	m.mu.Lock()
	obj, ok := m.objects[info.ObjectID]
	m.mu.Unlock()
	if !ok || obj.deleted {
		return 0, fmt.Errorf("object not found")
	}
	if err := os.MkdirAll(filepathDir(dest), 0755); err != nil {
		return 0, err
	}
	if err := os.WriteFile(dest, obj.content, mode); err != nil {
		return 0, err
	}
	if !info.ModTime.IsZero() {
		_ = os.Chtimes(dest, info.ModTime, info.ModTime)
	}
	return int64(len(obj.content)), nil
}

func filepathDir(p string) string {
	i := len(p) - 1
	for i >= 0 && p[i] != '/' && p[i] != '\\' {
		i--
	}
	if i <= 0 {
		return "."
	}
	return p[:i]
}

func (m *memSyncStore) DeleteObject(ctx context.Context, objectID string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	obj, ok := m.objects[objectID]
	if !ok {
		return nil
	}
	obj.deleted = true
	m.objects[objectID] = obj
	if m.byPath[obj.info.Path] == objectID {
		delete(m.byPath, obj.info.Path)
	}
	return nil
}

func (m *memSyncStore) Reattach(ctx context.Context, from PathInfo, newPath, root string) (PathInfo, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	obj, ok := m.objects[from.ObjectID]
	if !ok || obj.deleted {
		return PathInfo{}, fmt.Errorf("object not found")
	}
	if m.byPath[obj.info.Path] == from.ObjectID {
		delete(m.byPath, obj.info.Path)
	}
	obj.info.Path = newPath
	obj.info.Name = path.Base(newPath)
	obj.info.Root = root
	obj.info.Updated = syncNow()
	m.objects[from.ObjectID] = obj
	m.byPath[newPath] = from.ObjectID
	return obj.info, nil
}

func (m *memSyncStore) LivePaths(ctx context.Context) (map[string]PathInfo, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make(map[string]PathInfo, len(m.byPath))
	for p, id := range m.byPath {
		obj := m.objects[id]
		if obj.deleted {
			continue
		}
		out[p] = obj.info
	}
	return out, nil
}

func (m *memSyncStore) LiveObjects(ctx context.Context) ([]PathInfo, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	var out []PathInfo
	for _, obj := range m.objects {
		if obj.deleted {
			continue
		}
		out = append(out, obj.info)
	}
	return out, nil
}

func (m *memSyncStore) ObjectEvents(ctx context.Context, cursor slabs.Cursor, limit int) ([]syncEvent, error) {
	return nil, nil
}

func (m *memSyncStore) shardFailures() []shardFailure { return nil }
