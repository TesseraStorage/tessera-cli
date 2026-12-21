package main

import (
	"context"
	"io"
	"os"
	"path"
	"strings"
	"time"

	"github.com/TesseraStorage/tessera-cli/internal/vfs"
	"go.sia.tech/indexd/slabs"
)

// remoteVFSStore adapts Remote to the VFS Store interface.
type remoteVFSStore struct {
	rt   *Remote
	root string
}

func (s *remoteVFSStore) List(ctx context.Context) ([]vfs.Object, error) {
	live, err := s.rt.LivePaths(ctx)
	if err != nil {
		return nil, err
	}
	out := make([]vfs.Object, 0, len(live))
	for _, info := range live {
		out = append(out, pathInfoToVFS(info))
	}
	return out, nil
}

func (s *remoteVFSStore) Events(ctx context.Context, cursor vfs.Cursor, limit int) ([]vfs.Event, vfs.Cursor, error) {
	var sc slabs.Cursor
	if cursor.Key != "" {
		if key, err := parseObjectID(cursor.Key); err == nil {
			sc.Key = key
			sc.After = cursor.After
		}
	}
	evs, err := s.rt.ObjectEvents(ctx, sc, limit)
	if err != nil {
		return nil, cursor, err
	}
	out := make([]vfs.Event, 0, len(evs))
	next := cursor
	for _, ev := range evs {
		item := vfs.Event{Key: ev.Key, Deleted: ev.Deleted, Updated: ev.UpdatedAt}
		if ev.HasInfo {
			item.HasInfo = true
			item.Object = pathInfoToVFS(ev.Info)
		}
		out = append(out, item)
		next = vfs.Cursor{Key: ev.Key, After: ev.UpdatedAt}
	}
	return out, next, nil
}

func (s *remoteVFSStore) ReadRange(ctx context.Context, obj vfs.Object, offset, length int64) ([]byte, error) {
	return s.rt.DownloadRangeBytes(ctx, vfsToPathInfo(obj), offset, length)
}

func (s *remoteVFSStore) Upload(ctx context.Context, p string, r io.Reader, size int64, mtime time.Time) (vfs.Object, error) {
	tmp, err := os.CreateTemp("", "tessera-mount-up-*")
	if err != nil {
		return vfs.Object{}, err
	}
	name := tmp.Name()
	defer os.Remove(name)
	if _, err := io.Copy(tmp, r); err != nil {
		tmp.Close()
		return vfs.Object{}, err
	}
	if err := tmp.Close(); err != nil {
		return vfs.Object{}, err
	}
	hash, err := hashForUpload(name, size)
	if err != nil {
		return vfs.Object{}, err
	}
	req := uploadRequest{
		LocalPath: name,
		RelPath:   p,
		Name:      path.Base(p),
		Hash:      hash,
		Size:      size,
		Mode:      0644,
		ModTime:   mtime,
		Root:      s.root,
	}
	info, err := s.rt.Upload(ctx, req, nil)
	if err != nil {
		return vfs.Object{}, err
	}
	return pathInfoToVFS(info), nil
}

func (s *remoteVFSStore) CommitIndex(ctx context.Context, obj vfs.Object) error {
	info := vfsToPathInfo(obj)
	info.Root = s.root
	deadline := time.Now().Add(30 * time.Second)
	backoff := 20 * time.Millisecond
	for {
		err := updateIndex(func(idx *Index) error {
			idx.put(info)
			return nil
		})
		if err == nil {
			return nil
		}
		if !isIndexLockError(err) || time.Now().After(deadline) {
			return err
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(backoff):
		}
		if backoff < time.Second {
			backoff *= 2
		}
	}
}

func isIndexLockError(err error) bool {
	if err == nil {
		return false
	}
	s := strings.ToLower(err.Error())
	return strings.Contains(s, "index lock") || strings.Contains(s, "updating the local index")
}

func (s *remoteVFSStore) Reattach(ctx context.Context, obj vfs.Object, newPath string) (vfs.Object, error) {
	info, err := s.rt.Reattach(ctx, vfsToPathInfo(obj), newPath, s.root)
	if err != nil {
		return vfs.Object{}, err
	}
	return pathInfoToVFS(info), nil
}

func (s *remoteVFSStore) Trash(ctx context.Context, obj vfs.Object) error {
	trash := path.Join(TrashPrefix, shortHash(obj.SHA256), obj.Path)
	if _, err := s.rt.Reattach(ctx, vfsToPathInfo(obj), trash, s.root); err != nil {
		return err
	}
	recordTrash(TrashedEntry{
		OriginalPath: obj.Path,
		TrashPath:    trash,
		ObjectID:     obj.ID,
		SHA256:       obj.SHA256,
		Size:         obj.Size,
		DeletedAt:    time.Now(),
	})
	return nil
}

func pathInfoToVFS(info PathInfo) vfs.Object {
	return vfs.Object{
		ID:      info.ObjectID,
		Path:    info.Path,
		Name:    info.Name,
		SHA256:  info.SHA256,
		Size:    info.Size,
		ModTime: info.ModTime,
		Machine: info.Machine,
		Updated: info.Updated,
	}
}

func vfsToPathInfo(obj vfs.Object) PathInfo {
	return PathInfo{
		ObjectID: obj.ID,
		Path:     obj.Path,
		Name:     obj.Name,
		SHA256:   obj.SHA256,
		Size:     obj.Size,
		ModTime:  obj.ModTime,
		Machine:  obj.Machine,
		Updated:  obj.Updated,
	}
}
