package vfs

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"path"
	"sync"
	"time"
)

// MemStore is an in-memory Store for tests and protocol smoke checks.
type MemStore struct {
	mu      sync.Mutex
	objects map[string]memObj
	byPath  map[string]string
	events  []Event
	seq     int
	Blocked bool
	Uploads int
	Reads   int
}

type memObj struct {
	info    Object
	content []byte
	deleted bool
}

func NewMemStore() *MemStore {
	return &MemStore{
		objects: make(map[string]memObj),
		byPath:  make(map[string]string),
	}
}

func (m *MemStore) Put(p, content string) Object {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.putLocked(p, []byte(content), time.Now().UTC())
}

func (m *MemStore) putLocked(p string, content []byte, mtime time.Time) Object {
	m.seq++
	sum := sha256.Sum256(content)
	id := fmt.Sprintf("%064x", m.seq)
	obj := Object{
		ID:      id,
		Path:    p,
		Name:    path.Base(p),
		SHA256:  hex.EncodeToString(sum[:]),
		Size:    int64(len(content)),
		ModTime: mtime,
		Machine: "mem",
		Updated: time.Now().UTC(),
	}
	if prev, ok := m.byPath[p]; ok {
		old := m.objects[prev]
		old.deleted = true
		m.objects[prev] = old
		m.events = append(m.events, Event{Key: prev, Deleted: true, Updated: obj.Updated})
	}
	m.objects[id] = memObj{info: obj, content: append([]byte(nil), content...)}
	m.byPath[p] = id
	m.events = append(m.events, Event{Key: id, Object: obj, HasInfo: true, Updated: obj.Updated})
	return obj
}

func (m *MemStore) Content(p string) (string, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	id, ok := m.byPath[p]
	if !ok {
		return "", false
	}
	obj := m.objects[id]
	if obj.deleted {
		return "", false
	}
	return string(obj.content), true
}

func (m *MemStore) List(ctx context.Context) ([]Object, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make([]Object, 0, len(m.byPath))
	for p, id := range m.byPath {
		obj := m.objects[id]
		if obj.deleted {
			continue
		}
		info := obj.info
		info.Path = p
		out = append(out, info)
	}
	return out, nil
}

func (m *MemStore) Events(ctx context.Context, cursor Cursor, limit int) ([]Event, Cursor, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if limit <= 0 {
		limit = 100
	}
	start := 0
	if cursor.Key != "" || !cursor.After.IsZero() {
		for i, ev := range m.events {
			if ev.Updated.After(cursor.After) || (ev.Updated.Equal(cursor.After) && ev.Key > cursor.Key) {
				start = i
				break
			}
			start = i + 1
		}
	}
	if start >= len(m.events) {
		return nil, cursor, nil
	}
	end := start + limit
	if end > len(m.events) {
		end = len(m.events)
	}
	out := append([]Event(nil), m.events[start:end]...)
	last := out[len(out)-1]
	return out, Cursor{Key: last.Key, After: last.Updated}, nil
}

func (m *MemStore) ReadRange(ctx context.Context, obj Object, offset, length int64) ([]byte, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.Reads++
	stored, ok := m.objects[obj.ID]
	if !ok || stored.deleted {
		return nil, ErrNotFound
	}
	data := stored.content
	if offset < 0 {
		offset = 0
	}
	if offset > int64(len(data)) {
		return nil, nil
	}
	end := int64(len(data))
	if length > 0 && offset+length < end {
		end = offset + length
	}
	return append([]byte(nil), data[offset:end]...), nil
}

func (m *MemStore) Upload(ctx context.Context, p string, r io.Reader, size int64, mtime time.Time) (Object, error) {
	if m.Blocked {
		return Object{}, fmt.Errorf("HTTP 402 insufficient balance")
	}
	data, err := io.ReadAll(r)
	if err != nil {
		return Object{}, err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	m.Uploads++
	return m.putLocked(p, data, mtime), nil
}

func (m *MemStore) Reattach(ctx context.Context, obj Object, newPath string) (Object, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	stored, ok := m.objects[obj.ID]
	if !ok || stored.deleted {
		return Object{}, ErrNotFound
	}
	if m.byPath[stored.info.Path] == obj.ID {
		delete(m.byPath, stored.info.Path)
	}
	stored.info.Path = newPath
	stored.info.Name = path.Base(newPath)
	stored.info.Updated = time.Now().UTC()
	m.objects[obj.ID] = stored
	m.byPath[newPath] = obj.ID
	m.events = append(m.events, Event{Key: obj.ID, Object: stored.info, HasInfo: true, Updated: stored.info.Updated})
	return stored.info, nil
}

func (m *MemStore) Trash(ctx context.Context, obj Object) error {
	_, err := m.Reattach(ctx, obj, trashPath(obj.SHA256, obj.Path))
	return err
}

func (m *MemStore) UploadCount() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.Uploads
}

func (m *MemStore) Paths() []string {
	m.mu.Lock()
	defer m.mu.Unlock()
	var out []string
	for p := range m.byPath {
		out = append(out, p)
	}
	return out
}
