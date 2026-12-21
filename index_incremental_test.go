package main

import (
	"testing"
	"time"

	"go.sia.tech/core/types"
	"go.sia.tech/indexd/slabs"
)

func testIncrementalIndex() *Index {
	return &Index{
		Schema:    indexSchema,
		AccountID: "acct",
		Paths:     make(map[string]*IndexEntry),
	}
}

func TestApplyIndexEventsAddsLiveObject(t *testing.T) {
	idx := testIncrementalIndex()
	ts := time.Unix(100, 0)
	evs := []syncEvent{{
		Key:       "obj-1",
		UpdatedAt: ts,
		HasInfo:   true,
		Info:      PathInfo{ObjectID: "obj-1", Path: "notes/a.md", Name: "a.md", Size: 7, Updated: ts},
	}}
	if rebuild := applyIndexEvents(idx, evs); rebuild {
		t.Fatal("live add unexpectedly requested a full rebuild")
	}
	got, ok := idx.Paths["notes/a.md"]
	if !ok || got.ObjectID != "obj-1" {
		t.Fatalf("live object not indexed: %+v", idx.Paths)
	}
}

func TestApplyIndexEventsReattachMovesObject(t *testing.T) {
	idx := testIncrementalIndex()
	oldTS := time.Unix(100, 0)
	newTS := oldTS.Add(time.Minute)
	idx.put(PathInfo{ObjectID: "obj-1", Path: "notes/a.md", Name: "a.md", Size: 7, Updated: oldTS})

	evs := []syncEvent{{
		Key:       "obj-1",
		UpdatedAt: newTS,
		HasInfo:   true,
		Info:      PathInfo{ObjectID: "obj-1", Path: "archive/a.md", Name: "a.md", Size: 7, Updated: newTS},
	}}
	if rebuild := applyIndexEvents(idx, evs); rebuild {
		t.Fatal("reattach unexpectedly requested a full rebuild")
	}
	if _, ok := idx.Paths["notes/a.md"]; ok {
		t.Fatal("old path still indexed after reattach")
	}
	got, ok := idx.Paths["archive/a.md"]
	if !ok || got.ObjectID != "obj-1" {
		t.Fatalf("new path missing after reattach: %+v", idx.Paths)
	}
}

func TestApplyIndexEventsDeletionRequestsRebuild(t *testing.T) {
	idx := testIncrementalIndex()
	idx.put(PathInfo{ObjectID: "obj-1", Path: "notes/a.md", Name: "a.md", Size: 7, Updated: time.Unix(100, 0)})

	if rebuild := applyIndexEvents(idx, []syncEvent{{Key: "obj-1", Deleted: true}}); !rebuild {
		t.Fatal("deletion of indexed object should request a full rebuild")
	}
	if _, ok := idx.Paths["notes/a.md"]; ok {
		t.Fatal("deleted object still indexed")
	}
}

func TestApplyIndexEventsIgnoresUnrelatedDeletion(t *testing.T) {
	idx := testIncrementalIndex()
	idx.put(PathInfo{ObjectID: "obj-1", Path: "notes/a.md", Name: "a.md", Size: 7, Updated: time.Unix(100, 0)})

	if rebuild := applyIndexEvents(idx, []syncEvent{{Key: "old-version", Deleted: true}}); rebuild {
		t.Fatal("unrelated deletion should not request a full rebuild")
	}
	if _, ok := idx.Paths["notes/a.md"]; !ok {
		t.Fatal("existing entry removed by unrelated deletion")
	}
}

func TestApplyIndexEventsKeepsNewerSamePathEntry(t *testing.T) {
	idx := testIncrementalIndex()
	newTS := time.Unix(200, 0)
	idx.put(PathInfo{ObjectID: "obj-new", Path: "notes/a.md", Name: "a.md", Size: 8, Updated: newTS})

	evs := []syncEvent{{
		Key:       "obj-old",
		UpdatedAt: newTS.Add(-time.Minute),
		HasInfo:   true,
		Info:      PathInfo{ObjectID: "obj-old", Path: "notes/a.md", Name: "a.md", Size: 7, Updated: newTS.Add(-time.Minute)},
	}}
	if rebuild := applyIndexEvents(idx, evs); rebuild {
		t.Fatal("older event unexpectedly requested a full rebuild")
	}
	got := idx.Paths["notes/a.md"]
	if got == nil || got.ObjectID != "obj-new" {
		t.Fatalf("newer entry was overwritten: %+v", got)
	}
}

func TestStoredCursorRoundTrip(t *testing.T) {
	var key types.Hash256
	key[0] = 7
	ts := time.Unix(1700000000, 123).UTC()
	stored := storedCursor(slabs.Cursor{After: ts, Key: key})
	if stored.Key == "" {
		t.Fatal("nonzero cursor key was dropped")
	}
	var restored slabs.Cursor
	stored.applyTo(&restored)
	if !restored.After.Equal(ts) || restored.Key != key {
		t.Fatalf("cursor round trip mismatch: got %+v, want after=%v key=%v", restored, ts, key)
	}

	start := resumeCursor(stored)
	if !start.After.Equal(ts.Add(-time.Second)) || start.Key != (types.Hash256{}) {
		t.Fatalf("resume cursor should re-read the previous second, got %+v", start)
	}

	empty := storedCursor(slabs.Cursor{After: ts})
	if empty.Key != "" {
		t.Fatalf("zero key should serialize empty, got %q", empty.Key)
	}
}
