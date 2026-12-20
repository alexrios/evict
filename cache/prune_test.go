package cache

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

func writeSizedFile(t *testing.T, path string, size int, modTime time.Time) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, make([]byte, size), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(path, modTime, modTime); err != nil {
		t.Fatal(err)
	}
}

func TestPruneByAgeAndSizeLRU(t *testing.T) {
	dir := t.TempDir()
	now := time.Date(2026, 12, 20, 12, 0, 0, 0, time.UTC)

	oldFile := filepath.Join(dir, "old.bin")
	midFile := filepath.Join(dir, "mid.bin")
	newFile := filepath.Join(dir, "new.bin")

	writeSizedFile(t, oldFile, 100, now.Add(-40*24*time.Hour))
	writeSizedFile(t, midFile, 100, now.Add(-5*24*time.Hour))
	writeSizedFile(t, newFile, 100, now.Add(-1*24*time.Hour))

	// Dry run should not delete anything.
	dryOut, err := Prune(PruneInput{
		Dir:      dir,
		MaxAge:   30 * 24 * time.Hour,
		MaxBytes: 150,
		DryRun:   true,
		Now:      now,
	})
	if err != nil {
		t.Fatalf("dry-run failed: %v", err)
	}
	if dryOut.RemovedFiles != 2 || dryOut.ReclaimedBytes != 200 || dryOut.AfterBytes != 100 {
		t.Fatalf("unexpected dry-run output: %+v", dryOut)
	}
	if _, err := os.Stat(oldFile); err != nil {
		t.Fatalf("dry-run deleted old file: %v", err)
	}

	// Real run evicts oldFile (age) and midFile (LRU size cap), keeping newFile.
	out, err := Prune(PruneInput{
		Dir:      dir,
		MaxAge:   30 * 24 * time.Hour,
		MaxBytes: 150,
		DryRun:   false,
		Now:      now,
	})
	if err != nil {
		t.Fatalf("prune failed: %v", err)
	}
	if out.RemovedFiles != 2 || out.ReclaimedBytes != 200 || out.AfterBytes != 100 {
		t.Fatalf("unexpected prune output: %+v", out)
	}
	if _, err := os.Stat(oldFile); !os.IsNotExist(err) {
		t.Fatalf("expected oldFile removed, got err=%v", err)
	}
	if _, err := os.Stat(midFile); !os.IsNotExist(err) {
		t.Fatalf("expected midFile removed, got err=%v", err)
	}
	if _, err := os.Stat(newFile); err != nil {
		t.Fatalf("expected newFile kept, got err=%v", err)
	}
}

func TestPruneMissingDir(t *testing.T) {
	out, err := Prune(PruneInput{Dir: filepath.Join(t.TempDir(), "does-not-exist")})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if out.Exists {
		t.Fatalf("expected Exists=false, got %+v", out)
	}
}
