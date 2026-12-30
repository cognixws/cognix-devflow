package main

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestOldLogsAreDropped(t *testing.T) {
	logs, outside := t.TempDir(), t.TempDir()
	now := time.Now()
	put := func(rel string, days float64, dir bool) string {
		p := filepath.Join(logs, rel)
		if dir {
			os.MkdirAll(p, 0o755)
			os.WriteFile(filepath.Join(p, "go.log"), []byte("x"), 0o644)
		} else {
			os.MkdirAll(filepath.Dir(p), 0o755)
			os.WriteFile(p, []byte("x"), 0o644)
		}
		at := now.Add(-time.Duration(days * 24 * float64(time.Hour)))
		if err := os.Chtimes(p, at, at); err != nil {
			t.Fatal(err)
		}
		return p
	}
	kept := filepath.Join(outside, "kept.txt")
	os.WriteFile(kept, []byte("x"), 0o644)
	gone := []string{put("feat-a/run-1", 15, true), put("feat-b/run-2", 14.1, true), put("feat-b/land-9.log", 20, false)}
	stay := []string{put("feat-a/run-3", 13.9, true), put("feat-b/land-8.log", 0, false), put("feat-b/notes.txt", 90, false), put("run-top", 90, true), kept}
	// A link of ours that leads out of the folder goes, not what it leads to.
	os.Symlink(outside, filepath.Join(logs, "feat-a/run-1/out"))
	os.Chtimes(filepath.Join(logs, "feat-a/run-1"), now.Add(-15*24*time.Hour), now.Add(-15*24*time.Hour))

	dropOldLogs(logs, now)
	for _, p := range gone {
		if _, err := os.Lstat(p); !os.IsNotExist(err) {
			t.Errorf("%s stayed: %v", p, err)
		}
	}
	for _, p := range stay {
		if _, err := os.Lstat(p); err != nil {
			t.Errorf("%s went: %v", p, err)
		}
	}
}
