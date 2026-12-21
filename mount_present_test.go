package main

import (
	"os"
	"path/filepath"
	"runtime"
	"testing"
)

func TestPathIsMountedRootAndOrdinaryDirectory(t *testing.T) {
	if runtime.GOOS == "windows" {
		mounted, err := pathIsMounted(`C:\`)
		if err != nil {
			t.Fatal(err)
		}
		if !mounted {
			t.Fatal(`C:\ should be reported as mounted`)
		}
		dir := t.TempDir()
		mounted, err = pathIsMounted(dir)
		if err != nil {
			t.Fatal(err)
		}
		if mounted {
			t.Fatalf("ordinary directory %s should not be reported as a mountpoint", dir)
		}
		return
	}

	mounted, err := pathIsMounted("/")
	if err != nil {
		t.Fatal(err)
	}
	if !mounted {
		t.Fatal("/ should be reported as mounted")
	}

	dir := t.TempDir()
	mounted, err = pathIsMounted(dir)
	if err != nil {
		t.Fatal(err)
	}
	if mounted {
		t.Fatalf("ordinary directory %s should not be reported as a mountpoint", dir)
	}

	link := filepath.Join(t.TempDir(), "root-link")
	if err := os.Symlink("/", link); err != nil {
		t.Fatal(err)
	}
	mounted, err = pathIsMounted(link)
	if err != nil {
		t.Fatal(err)
	}
	if !mounted {
		t.Fatal("symlink to / should be reported as mounted")
	}

	plainLink := filepath.Join(t.TempDir(), "dir-link")
	if err := os.Symlink(dir, plainLink); err != nil {
		t.Fatal(err)
	}
	mounted, err = pathIsMounted(plainLink)
	if err != nil {
		t.Fatal(err)
	}
	if mounted {
		t.Fatal("symlink to an ordinary directory should not be reported as mounted")
	}
}
