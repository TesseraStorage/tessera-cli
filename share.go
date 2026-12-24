package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"

	"go.sia.tech/indexd/slabs"
)

const (
	// defaultShareTTL is how long a new share link lasts when --ttl is not
	// given.
	defaultShareTTL = 24 * time.Hour
	// maxShareTTL caps --ttl. A signed URL may last at most 31 days on the
	// indexer; 30 days leaves headroom below that ceiling.
	maxShareTTL = 30 * 24 * time.Hour
)

// shareLinkState names a link's state for --list: active, consumed, revoked
// or expired. A revoked link is reported revoked even if it was also
// consumed; a consumed single-use link cannot be used again even before it
// expires.
func shareLinkState(l slabs.ShareLink, now time.Time) string {
	switch {
	case l.RevokedAt != nil:
		return "revoked"
	case l.ConsumedAt != nil:
		return "consumed"
	case !l.ExpiresAt.After(now):
		return "expired"
	default:
		return "active"
	}
}

// shareLinkView is one link in `tessera share --list --json` (and the
// --revoke --json result). Field names are snake_case like the rest of the
// CLI's JSON.
type shareLinkView struct {
	ID         string     `json:"id"`
	ObjectKey  string     `json:"object_key"`
	SingleUse  bool       `json:"single_use"`
	State      string     `json:"state"`
	ExpiresAt  time.Time  `json:"expires_at"`
	CreatedAt  time.Time  `json:"created_at"`
	ConsumedAt *time.Time `json:"consumed_at,omitempty"`
	RevokedAt  *time.Time `json:"revoked_at,omitempty"`
}

func shareLinkViewOf(l slabs.ShareLink, now time.Time) shareLinkView {
	return shareLinkView{
		ID:         l.ID,
		ObjectKey:  l.ObjectKey.String(),
		SingleUse:  l.SingleUse,
		State:      shareLinkState(l, now),
		ExpiresAt:  l.ExpiresAt.UTC(),
		CreatedAt:  l.CreatedAt.UTC(),
		ConsumedAt: l.ConsumedAt,
		RevokedAt:  l.RevokedAt,
	}
}

// shareCreated is the `tessera share <path> --json` document.
type shareCreated struct {
	ID        string    `json:"id"`
	URL       string    `json:"url"`
	Path      string    `json:"path"`
	ObjectKey string    `json:"object_key"`
	SHA256    string    `json:"sha256,omitempty"`
	Size      int64     `json:"size,omitempty"`
	SingleUse bool      `json:"single_use"`
	ExpiresAt time.Time `json:"expires_at"`
	CreatedAt time.Time `json:"created_at"`
}

// shareRequest is what cmdShare parsed from its arguments: exactly one of
// create (path set), list, or revoke (revoke set) is selected.
type shareRequest struct {
	path      string
	list      bool
	revoke    string
	singleUse bool
	ttl       time.Duration
	json      bool
}

// errShareUsage is the bare usage error: `tessera share` with no path and no
// --list/--revoke. It is the sentinel cmdShare turns into the standard
// `Usage: tessera share ...` line.
var errShareUsage = errors.New("usage: share <path> [--ttl 24h] [--single-use] [--json] | share --list [--json] | share --revoke <id> [--json]")

// parseShareArgs validates the arguments without touching the network or the
// config, so a bad flag fails before anything is created.
func parseShareArgs(args []string) (shareRequest, error) {
	var req shareRequest
	req.list = hasFlag(args, "--list")
	req.singleUse = hasFlag(args, "--single-use")
	req.json = hasFlag(args, "--json")
	hasRevoke := hasFlag(args, "--revoke")
	revokeID, _ := flagValue(args, "--revoke")
	if hasRevoke && strings.HasPrefix(revokeID, "-") {
		// `--revoke --json`: the next token is a flag, not the id.
		revokeID = ""
	}
	req.revoke = revokeID
	pos := positional(args)

	if req.list && hasRevoke {
		return req, fmt.Errorf("--list and --revoke cannot be combined\n%s", errShareUsage)
	}
	if hasRevoke && strings.TrimSpace(revokeID) == "" {
		return req, fmt.Errorf("--revoke requires a link id\n%s", errShareUsage)
	}
	if (req.list || hasRevoke) && req.singleUse {
		return req, fmt.Errorf("--single-use applies to a new link only (not with --list or --revoke)")
	}

	req.ttl = defaultShareTTL
	if hasFlag(args, "--ttl") {
		raw, _ := flagValue(args, "--ttl")
		if strings.HasPrefix(raw, "--") {
			raw = ""
		}
		d, err := time.ParseDuration(raw)
		if err != nil || d <= 0 {
			return req, fmt.Errorf("--ttl %q is not a positive duration (examples: 30m, 24h, 168h)", raw)
		}
		if d > maxShareTTL {
			return req, fmt.Errorf("--ttl %s is too long: a share link lasts at most %s (30 days)", raw, maxShareTTL)
		}
		req.ttl = d
	}

	if req.list || hasRevoke {
		if len(pos) > 0 {
			return req, fmt.Errorf("%s takes no path (got %q)\n%s", map[bool]string{true: "--list", false: "--revoke"}[req.list], pos[0], errShareUsage)
		}
		return req, nil
	}
	if len(pos) < 1 {
		return req, errShareUsage
	}
	req.path = pos[0]
	return req, nil
}

// cmdShare creates a share link for a stored file, lists the account's links,
// or revokes one.
//
// A share link is the signed share URL of one object plus server-side state:
// the id travels in the URL as ?sl=<id>, and the indexer enforces the link's
// expiry, single-use flag and revocation when the URL is fetched. The URL
// itself is unchanged in shape — it still returns the object's slab metadata
// JSON and still carries the encryption key in the URL fragment, so the
// recipient downloads with a Tessera client (`tessera fetch`), never a plain
// curl.
func cmdShare(args []string) {
	req, err := parseShareArgs(args)
	if err != nil {
		if errors.Is(err, errShareUsage) {
			usageError("share <path> [--ttl 24h] [--single-use] [--json] | share --list [--json] | share --revoke <id> [--json]")
		}
		fmt.Fprintf(os.Stderr, "ERROR: %v\n", err)
		exitWithNotices(1)
	}
	cfg, err := loadConfig()
	if err != nil {
		fatal("Not logged in. Run 'tessera login' first.")
	}

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()

	if req.list || req.revoke != "" {
		client, appKey, err := connectAPI(cfg)
		if err != nil {
			fatal("%v", err)
		}
		if req.list {
			links, err := client.ShareLinks(ctx, appKey)
			if err != nil {
				fatal("list share links: %v", err)
			}
			now := time.Now()
			if req.json {
				views := make([]shareLinkView, 0, len(links))
				for _, l := range links {
					views = append(views, shareLinkViewOf(l, now))
				}
				emitJSON(views)
				return
			}
			if len(links) == 0 {
				fmt.Println("No share links.")
				return
			}
			fmt.Printf("%-32s  %-8s  %-20s  %s\n", "ID", "STATE", "EXPIRES", "OBJECT")
			for _, l := range links {
				fmt.Printf("%-32s  %-8s  %-20s  %s\n", l.ID, shareLinkState(l, now), l.ExpiresAt.UTC().Format(time.RFC3339), l.ObjectKey.String())
			}
			return
		}
		link, err := client.RevokeShareLink(ctx, appKey, req.revoke)
		if err != nil {
			fatal("revoke share link: %v", err)
		}
		if req.json {
			emitJSON(shareLinkViewOf(link, time.Now()))
			return
		}
		fmt.Printf("Revoked share link %s (object %s)\n", link.ID, link.ObjectKey)
		return
	}

	rt, idx, cleanup, err := connectForWrite(ctx, cfg)
	if err != nil {
		fatal("%v", err)
	}
	defer cleanup()

	entry, err := idx.lookup(req.path)
	if err != nil {
		fatal("%v", err)
	}

	objKey := mustObjectID(entry.ObjectID)
	client, appKey, err := connectAPI(cfg)
	if err != nil {
		fatal("%v", err)
	}

	expiresAt := time.Now().Add(req.ttl).UTC().Truncate(time.Second)
	link, err := client.CreateShareLink(ctx, appKey, objKey, slabs.ShareLinkRequest{
		ExpiresAt: expiresAt,
		SingleUse: req.singleUse,
	})
	if err != nil {
		fatal("share: %v", err)
	}

	// The URL carries the object's master key in its fragment, so read the
	// object (unsealed with this account's app key) to get it.
	obj, err := rt.sdk.Object(ctx, objKey)
	if err != nil {
		fatal("share: read object: %v", err)
	}
	masterKey := obj.UnsafeDataKey()
	sharedURL, err := client.ShareURL(appKey, objKey, masterKey[:], link.ExpiresAt, link.ID)
	if err != nil {
		fatal("share: %v", err)
	}

	if req.json {
		emitJSON(shareCreated{
			ID:        link.ID,
			URL:       sharedURL,
			Path:      entry.Path,
			ObjectKey: objKey.String(),
			SHA256:    entry.SHA256,
			Size:      entry.Size,
			SingleUse: link.SingleUse,
			ExpiresAt: link.ExpiresAt.UTC(),
			CreatedAt: link.CreatedAt.UTC(),
		})
		return
	}

	kind := ""
	if link.SingleUse {
		kind = ", single use"
	}
	fmt.Printf("Share link (expires %s%s):\n  %s\n\n", link.ExpiresAt.UTC().Format(time.RFC3339), kind, sharedURL)
	fmt.Printf("ID: %s\n", link.ID)
	if entry.SHA256 != "" {
		fmt.Printf("SHA-256: %s\n", entry.SHA256)
	}
	if link.SingleUse {
		fmt.Println("Anyone with this link can download the file once; after the first completed read the link stops working.")
	} else {
		fmt.Println("Anyone with this link can download the file until it expires.")
	}
	fmt.Println()
	fmt.Printf("Download with:  tessera fetch %q %s\n", sharedURL, filepath.Base(entry.Path))
	fmt.Printf("Revoke with:    tessera share --revoke %s\n", link.ID)
}

func cmdFetch(sharedURL, outName string) {
	cfg, err := loadConfig()
	if err != nil {
		fatal("Not logged in. Run 'tessera login' first.")
	}

	if outName == "" {
		parts := strings.Split(sharedURL, "/")
		for i, p := range parts {
			if p == "objects" && i+1 < len(parts) {
				outName = "download-" + parts[i+1][:12]
				break
			}
		}
	}
	if outName == "" {
		outName = "download"
	}

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Minute)
	defer cancel()

	sdk, cleanup, err := connectSDK(ctx, cfg)
	if err != nil {
		fatal("%v", err)
	}
	defer cleanup()

	fmt.Printf("Downloading from shared link...\n")

	start := time.Now()
	rc, err := sdk.DownloadSharedObject(ctx, sharedURL)
	if err != nil {
		fatal("download: %v", explainTransferError(cfg, err, false))
	}
	defer rc.Close()

	out, err := os.Create(outName)
	if err != nil {
		fatal("create %s: %v", outName, err)
	}
	defer out.Close()

	hasher := sha256.New()
	tee := io.TeeReader(rc, hasher)
	transferProgress.Start("↓ "+filepath.Base(outName), 0, "downloading")
	n, err := io.Copy(out, &countingReader{r: tee, fn: transferProgress.Add})
	transferProgress.Finish()
	if err != nil {
		fatal("read: %v", err)
	}

	elapsed := time.Since(start)
	speed := float64(n) / elapsed.Seconds() / (1 << 20)
	fmt.Printf("Downloaded %s in %.1fs (%.2f MiB/s)\n", formatBytes(uint64(n)), elapsed.Seconds(), speed)
	fmt.Printf("SHA-256: %s\n", hex.EncodeToString(hasher.Sum(nil)))
	fmt.Printf("Saved as: %s\n", outName)
}
