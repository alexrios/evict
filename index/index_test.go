package index

import (
	"errors"
	"path/filepath"
	"testing"
	"time"

	"github.com/alexrios/evict/cache"
	"github.com/alexrios/evict/paths"
)

func TestStoreSaveLoadAndLookup(t *testing.T) {
	dir := t.TempDir()
	idxPath := filepath.Join(dir, "index.json")
	sockPath := filepath.Join(dir, "missing.sock")

	// Missing index returns empty store with nil error.
	s, err := Load(idxPath)
	if err != nil || len(s.Entries) != 0 {
		t.Fatalf("empty Load = %+v, %v", s, err)
	}

	targetDir := filepath.Join(dir, "cacheA")
	targets := []paths.Target{{Name: "a", Dir: targetDir}}
	scans := []cache.ScanResult{{Dir: targetDir, Exists: true, TotalBytes: 4096}}
	errs := []error{nil}

	now := time.Now().UTC().Truncate(time.Second)
	updated := s.UpdateFromScans(targets, scans, errs, "scan", now)
	// UpdateFromScans must not mutate the receiver's map.
	if len(s.Entries) != 0 {
		t.Fatalf("UpdateFromScans mutated receiver: %+v", s.Entries)
	}
	if err := Save(idxPath, updated); err != nil {
		t.Fatalf("Save: %v", err)
	}

	// Default Lookup must NOT serve static index.json when no daemon is running (#1).
	if _, _, ok := Lookup(sockPath, targets); ok {
		t.Fatal("expected Lookup to miss without a live daemon")
	}

	// Explicit LookupFile serves static index.json for --cached.
	got, _, ok := LookupFile(idxPath, targets)
	if !ok || got[0].TotalBytes != 4096 {
		t.Fatalf("LookupFile = %+v, ok=%v", got, ok)
	}

	// Asking for an unindexed target must miss.
	if _, _, ok := LookupFile(idxPath, append(targets, paths.Target{Name: "b", Dir: filepath.Join(dir, "b")})); ok {
		t.Fatal("expected LookupFile miss when a target is absent")
	}

	// Failing scan must remove stale entry instead of retaining old bytes (LOW #4).
	afterErr := updated.UpdateFromScans(targets, []cache.ScanResult{{}}, []error{errors.New("boom")}, "daemon", now)
	if _, exists := afterErr.Entries[targetDir]; exists {
		t.Fatalf("expected failing target removed from store, got %+v", afterErr.Entries[targetDir])
	}
}
