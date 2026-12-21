// Package vfs is the OS-agnostic Tessera virtual filesystem used by every
// mount adapter (NFSv3, FUSE3, WebDAV).
package vfs

import (
	"context"
	"io"
	"time"
)

const (
	// DefaultCacheSize is the default local read-cache budget (512 MiB).
	DefaultCacheSize = 512 << 20
	// DefaultBlockSize is the ranged-read slab size.
	DefaultBlockSize = 1 << 20
	// DefaultPollInterval is how often the tree is refreshed from object events.
	DefaultPollInterval = 5 * time.Second
	// DefaultDebounce is how long rapid saves are coalesced before upload.
	DefaultDebounce = 1500 * time.Millisecond
	// DefaultUploadTimeout is the per-upload deadline for a staged write.
	DefaultUploadTimeout = 60 * time.Second
	// DefaultShutdownTimeout is how long Close waits for pending uploads
	// while they continue to make progress.
	DefaultShutdownTimeout = 5 * time.Minute
	// DefaultUploadWorkers is the bounded pool that uploads staged files.
	DefaultUploadWorkers = 4
	// FoldersPrefix is the reserved namespace that records empty directories.
	FoldersPrefix = ".tessera-folders/v1"
	// TrashPrefix matches tessera delete / folder sync.
	TrashPrefix = ".tessera-trash"
)

// Object is one live remote file (or folder placeholder).
type Object struct {
	ID      string
	Path    string
	Name    string
	SHA256  string
	Size    int64
	ModTime time.Time
	Machine string
	Updated time.Time
}

// Event is one incremental object-store change.
type Event struct {
	Key     string
	Deleted bool
	Object  Object
	HasInfo bool
	Updated time.Time
}

// Cursor is an opaque event high-water mark.
type Cursor struct {
	Key   string
	After time.Time
}

// Store is the object-store surface the VFS needs. Production wraps Remote;
// tests use MemStore.
type Store interface {
	List(ctx context.Context) ([]Object, error)
	Events(ctx context.Context, cursor Cursor, limit int) ([]Event, Cursor, error)
	ReadRange(ctx context.Context, obj Object, offset, length int64) ([]byte, error)
	Upload(ctx context.Context, path string, r io.Reader, size int64, mtime time.Time) (Object, error)
	Reattach(ctx context.Context, obj Object, newPath string) (Object, error)
	Trash(ctx context.Context, obj Object) error
}

// IndexCommitter is implemented by stores that update a shared local index
// after a successful upload. The VFS serializes CommitIndex so concurrent
// uploads never contend on the fail-fast index lock.
type IndexCommitter interface {
	CommitIndex(ctx context.Context, obj Object) error
}

// PaymentRequired reports a 402 / insufficient-balance / blocked-account error.
type PaymentRequired func(error) bool
