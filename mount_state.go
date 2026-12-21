package main

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// MountRecord is one active mount stored under ~/.tessera/mounts/.
type MountRecord struct {
	ID         string    `json:"id"`
	Mountpoint string    `json:"mountpoint"`
	Prefix     string    `json:"prefix,omitempty"`
	Protocol   string    `json:"protocol"`
	Addr       string    `json:"addr,omitempty"`
	PID        int       `json:"pid"`
	ReadOnly   bool      `json:"read_only,omitempty"`
	CacheDir   string    `json:"cache_dir,omitempty"`
	StagingDir string    `json:"staging_dir,omitempty"`
	StartedAt  time.Time `json:"started_at"`
}

func mountsDir() (string, error) {
	dir, err := configDir()
	if err != nil {
		return "", err
	}
	p := filepath.Join(dir, "mounts")
	if err := os.MkdirAll(p, 0700); err != nil {
		return "", err
	}
	return p, nil
}

func mountRecordPath(id string) (string, error) {
	dir, err := mountsDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(dir, id+".json"), nil
}

func saveMountRecord(rec MountRecord) error {
	p, err := mountRecordPath(rec.ID)
	if err != nil {
		return err
	}
	data, err := json.MarshalIndent(rec, "", "  ")
	if err != nil {
		return err
	}
	return writeFileAtomic(p, data, 0600)
}

func loadMountRecords() ([]MountRecord, error) {
	dir, err := mountsDir()
	if err != nil {
		return nil, err
	}
	ents, err := os.ReadDir(dir)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, err
	}
	var out []MountRecord
	for _, e := range ents {
		if e.IsDir() || !strings.HasSuffix(e.Name(), ".json") {
			continue
		}
		data, err := os.ReadFile(filepath.Join(dir, e.Name()))
		if err != nil {
			continue
		}
		var rec MountRecord
		if json.Unmarshal(data, &rec) != nil {
			continue
		}
		out = append(out, rec)
	}
	return out, nil
}

func findMountRecord(mountpoint string) (MountRecord, bool, error) {
	abs, err := filepath.Abs(mountpoint)
	if err != nil {
		abs = mountpoint
	}
	recs, err := loadMountRecords()
	if err != nil {
		return MountRecord{}, false, err
	}
	for _, rec := range recs {
		if rec.Mountpoint == abs || rec.Mountpoint == mountpoint {
			return rec, true, nil
		}
	}
	return MountRecord{}, false, nil
}

func removeMountRecord(id string) {
	p, err := mountRecordPath(id)
	if err != nil {
		return
	}
	_ = os.Remove(p)
}

func mountID(mountpoint string) string {
	abs, err := filepath.Abs(mountpoint)
	if err != nil {
		abs = mountpoint
	}
	s := strings.Map(func(r rune) rune {
		if r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' {
			return r
		}
		return '-'
	}, abs)
	s = strings.Trim(s, "-")
	if s == "" {
		s = "mount"
	}
	if len(s) > 80 {
		s = s[len(s)-80:]
	}
	return s
}

func printMountStatus() {
	recs, err := loadMountRecords()
	if err != nil {
		fatal("%v", err)
	}
	live := recs[:0]
	for _, rec := range recs {
		if rec.PID > 0 && !processAlive(rec.PID) {
			removeMountRecord(rec.ID)
			continue
		}
		live = append(live, rec)
	}
	if len(live) == 0 {
		fmt.Println("No Tessera mounts are active.")
		return
	}
	fmt.Printf("%-28s  %-8s  %-6s  %s\n", "MOUNTPOINT", "PROTOCOL", "PID", "REMOTE")
	for _, rec := range live {
		remote := rec.Prefix
		if remote == "" {
			remote = "(all files)"
		}
		fmt.Printf("%-28s  %-8s  %-6d  %s\n", rec.Mountpoint, rec.Protocol, rec.PID, remote)
	}
}
