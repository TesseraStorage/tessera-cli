package vfs

import "testing"

func TestCleanPathAndJunk(t *testing.T) {
	got, err := CleanPath("/docs/../docs/a.txt")
	if err != nil || got != "docs/a.txt" {
		t.Fatalf("clean = %q %v", got, err)
	}
	if _, err := CleanPath("../etc/passwd"); err == nil {
		t.Fatal("escape should fail")
	}
	if !IsReserved(".tessera-trash/aa/x") || !IsReserved("a/.tessera-versions/x") {
		t.Fatal("reserved")
	}
	if !IsJunk("._foo") || !IsJunk("Thumbs.db") || IsJunk("notes.txt") {
		t.Fatal("junk")
	}
	if ConflictName("report.pdf", "Mac Book", "2026-12-21", 1) != "report (conflict Mac-Book 2026-12-21).pdf" {
		t.Fatalf("conflict name = %s", ConflictName("report.pdf", "Mac Book", "2026-12-21", 1))
	}
}
