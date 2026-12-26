//go:build linux

package index

import (
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/alexrios/evict/paths"
)

func waitForDaemon(t *testing.T, sockPath string) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if _, err := QueryDaemonStats(sockPath); err == nil {
			return
		}
		time.Sleep(15 * time.Millisecond)
	}
	t.Fatalf("daemon did not start at %s", sockPath)
}

func waitForBytes(t *testing.T, sockPath, dir string, want int64) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	var got int64
	for time.Now().Before(deadline) {
		if s, err := QueryDaemon(sockPath); err == nil {
			if e, ok := s.Entries[dir]; ok {
				got = e.TotalBytes
				if got == want && e.Exists {
					return
				}
			}
		}
		time.Sleep(25 * time.Millisecond)
	}
	t.Fatalf("expected %s TotalBytes=%d, got %d", dir, want, got)
}

func TestDaemonLiveUpdateAndEdgeCases(t *testing.T) {
	root := t.TempDir()
	cacheA := filepath.Join(root, "cacheA")
	cacheB := filepath.Join(root, "cacheB")
	missingLater := filepath.Join(root, "missingLater")
	if err := os.MkdirAll(cacheA, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(cacheB, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(cacheA, "a.bin"), make([]byte, 100), 0o644); err != nil {
		t.Fatal(err)
	}

	sockPath := filepath.Join(root, "evict.sock")
	idxPath := filepath.Join(root, "index.json")
	targets := []paths.Target{
		{Name: "a", Dir: cacheA},
		{Name: "b", Dir: cacheB},
		{Name: "m", Dir: missingLater},
	}

	done := make(chan error, 1)
	go func() {
		done <- RunDaemon(t.Context(), targets, sockPath, idxPath)
	}()
	waitForDaemon(t, sockPath)

	// Second daemon startup must fail cleanly due to flock (#11).
	if err := RunDaemon(t.Context(), targets, sockPath, idxPath); err == nil {
		t.Fatal("expected second concurrent daemon to fail flock")
	}

	scans, _, ok := Lookup(sockPath, targets)
	if !ok || scans[0].TotalBytes != 100 || scans[2].Exists {
		t.Fatalf("initial Lookup = %+v ok=%v", scans, ok)
	}

	// #9: Create temp dir, rename it, wait PAST debounceWindow, then write inside final/
	// to prove in-cache IN_MOVE_SELF did not delete the renamed subdirectory's watch!
	tmpSub := filepath.Join(cacheA, "tmp123")
	finalSub := filepath.Join(cacheA, "final")
	if err := os.MkdirAll(tmpSub, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(tmpSub, finalSub); err != nil {
		t.Fatal(err)
	}
	time.Sleep(debounceWindow + 100*time.Millisecond)
	nested := filepath.Join(finalSub, "deep")
	if err := os.MkdirAll(nested, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(nested, "b.bin"), make([]byte, 250), 0o644); err != nil {
		t.Fatal(err)
	}
	waitForBytes(t, sockPath, cacheA, 350)

	// #8: Burst >128 events on cacheA followed by a single event on cacheB must not drop cacheB.
	for i := range 200 {
		_ = os.WriteFile(filepath.Join(cacheA, fmt.Sprintf("burst-%d", i)), []byte("x"), 0o644)
	}
	if err := os.WriteFile(filepath.Join(cacheB, "one.bin"), make([]byte, 77), 0o644); err != nil {
		t.Fatal(err)
	}
	waitForBytes(t, sockPath, cacheB, 77)

	// #7: Target created after daemon starts must be detected and watched.
	if err := os.MkdirAll(missingLater, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(missingLater, "m.bin"), make([]byte, 42), 0o644); err != nil {
		t.Fatal(err)
	}
	waitForBytes(t, sockPath, missingLater, 42)

	// #7: Delete and recreate target root.
	if err := os.RemoveAll(missingLater); err != nil {
		t.Fatal(err)
	}
	time.Sleep(250 * time.Millisecond)
	if err := os.MkdirAll(missingLater, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(missingLater, "m2.bin"), make([]byte, 88), 0o644); err != nil {
		t.Fatal(err)
	}
	waitForBytes(t, sockPath, missingLater, 88)

	// #4: Target root renamed away (IN_MOVE_SELF) and recreated.
	movedAway := filepath.Join(root, "missingLater.old")
	if err := os.Rename(missingLater, movedAway); err != nil {
		t.Fatal(err)
	}
	time.Sleep(250 * time.Millisecond)
	if err := os.MkdirAll(missingLater, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(missingLater, "m3.bin"), make([]byte, 123), 0o644); err != nil {
		t.Fatal(err)
	}
	waitForBytes(t, sockPath, missingLater, 123)

	// Immediate StopDaemon -> RunDaemon restart WITHOUT waiting on <-done first.
	if err := StopDaemon(sockPath); err != nil {
		t.Fatalf("StopDaemon: %v", err)
	}
	done2 := make(chan error, 1)
	go func() {
		done2 <- RunDaemon(t.Context(), targets, sockPath, idxPath)
	}()
	waitForDaemon(t, sockPath)
	if err := <-done; err != nil {
		t.Fatalf("first daemon exited with error: %v", err)
	}
	if err := StopDaemon(sockPath); err != nil {
		t.Fatalf("second StopDaemon: %v", err)
	}
	select {
	case err := <-done2:
		if err != nil {
			t.Fatalf("second daemon exited with error: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("second daemon did not shut down within 5s")
	}
}

func TestDaemonPrunesMovedOutDescendantWatches(t *testing.T) {
	root := t.TempDir()
	cacheDir := filepath.Join(root, "cache")
	outside := filepath.Join(root, "outside")
	sub := filepath.Join(cacheDir, "pkg")
	if err := os.MkdirAll(filepath.Join(sub, "bin"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(sub, "lib"), 0o755); err != nil {
		t.Fatal(err)
	}

	sockPath := filepath.Join(root, "evict.sock")
	idxPath := filepath.Join(root, "index.json")
	targets := []paths.Target{{Name: "c", Dir: cacheDir}}

	done := make(chan error, 1)
	go func() {
		done <- RunDaemon(t.Context(), targets, sockPath, idxPath)
	}()
	waitForDaemon(t, sockPath)

	before, err := QueryDaemonStats(sockPath)
	if err != nil {
		t.Fatal(err)
	}
	if before.WatchedDirs < 4 {
		t.Fatalf("expected >=4 watched dirs (cache, pkg, bin, lib), got %d", before.WatchedDirs)
	}

	// Move pkg tree outside cache; pkg, bin, and lib watches must all be pruned.
	if err := os.Rename(sub, outside); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(5 * time.Second)
	var after DaemonStats
	for time.Now().Before(deadline) {
		after, err = QueryDaemonStats(sockPath)
		if err == nil && after.WatchedDirs == 1 {
			break
		}
		time.Sleep(25 * time.Millisecond)
	}
	if after.WatchedDirs != 1 {
		t.Fatalf("expected 1 watched dir after moving subtree out, got %d (before=%d)", after.WatchedDirs, before.WatchedDirs)
	}
	if err := StopDaemon(sockPath); err != nil {
		t.Fatalf("StopDaemon: %v", err)
	}
	<-done
}

func TestDaemonTracksDeletedAncestor(t *testing.T) {
	root := t.TempDir()
	parent := filepath.Join(root, "parent")
	target := filepath.Join(parent, "cache")
	if err := os.MkdirAll(parent, 0o755); err != nil {
		t.Fatal(err)
	}
	sockPath := filepath.Join(root, "evict.sock")
	idxPath := filepath.Join(root, "index.json")
	targets := []paths.Target{{Name: "t", Dir: target}}

	done := make(chan error, 1)
	go func() {
		done <- RunDaemon(t.Context(), targets, sockPath, idxPath)
	}()
	waitForDaemon(t, sockPath)

	// Delete parent while daemon is watching parent for "cache", then recreate parent/cache.
	if err := os.RemoveAll(parent); err != nil {
		t.Fatal(err)
	}
	time.Sleep(250 * time.Millisecond)
	if err := os.MkdirAll(target, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(target, "f.bin"), make([]byte, 55), 0o644); err != nil {
		t.Fatal(err)
	}
	waitForBytes(t, sockPath, target, 55)

	if err := StopDaemon(sockPath); err != nil {
		t.Fatalf("StopDaemon: %v", err)
	}
	<-done
}
