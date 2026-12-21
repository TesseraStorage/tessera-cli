package main

import (
	"context"
	"os"
	"time"

	"go.sia.tech/indexd/slabs"
)

// syncEvent is one object-store event, already decoded into a logical path.
type syncEvent struct {
	Key       string
	Deleted   bool
	UpdatedAt time.Time
	Info      PathInfo
	HasInfo   bool
}

// syncStore is the object-store side of a sync run. Production uses *Remote;
// tests use an in-memory fake.
type syncStore interface {
	Upload(ctx context.Context, req uploadRequest, onProgress func(int64)) (PathInfo, error)
	UploadBatch(ctx context.Context, reqs []uploadRequest, onProgress func(int64)) []PackedUploadOutcome
	Download(ctx context.Context, info PathInfo, dest string, mode os.FileMode) (int64, error)
	DeleteObject(ctx context.Context, objectID string) error
	Reattach(ctx context.Context, from PathInfo, newPath, root string) (PathInfo, error)
	LivePaths(ctx context.Context) (map[string]PathInfo, error)
	LiveObjects(ctx context.Context) ([]PathInfo, error)
	ObjectEvents(ctx context.Context, cursor slabs.Cursor, limit int) ([]syncEvent, error)
	shardFailures() []shardFailure
}

func (r *Remote) ObjectEvents(ctx context.Context, cursor slabs.Cursor, limit int) ([]syncEvent, error) {
	if r == nil || r.sdk == nil {
		return nil, nil
	}
	evs, err := r.sdk.ObjectEvents(ctx, cursor, limit)
	if err != nil {
		return nil, err
	}
	out := make([]syncEvent, 0, len(evs))
	for _, ev := range evs {
		item := syncEvent{
			Key:       ev.Key.String(),
			Deleted:   ev.Deleted,
			UpdatedAt: ev.UpdatedAt,
		}
		if !ev.Deleted {
			if info, ok := pathFromEvent(ev); ok {
				item.Info = info
				item.HasInfo = true
			}
		}
		out = append(out, item)
	}
	return out, nil
}
