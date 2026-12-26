package cache

import (
	"fmt"
	"math/rand/v2"
	"os"
	"path/filepath"
	"testing"
	"time"
)

// Property I1: Hardlink accounting conservation.
// After Prune, AfterBytes must match a fresh Scan(dir).TotalBytes,
// AfterBytes must be >= 0, and ReclaimedBytes must equal BeforeBytes - actualAfter.
func TestCounterexample_HardlinkAccountingAndCap(t *testing.T) {
	dir := t.TempDir()
	now := time.Date(2026, 12, 20, 12, 0, 0, 0, time.UTC)

	oldLink := filepath.Join(dir, "a-old.bin")
	newLink := filepath.Join(dir, "b-new.bin")
	writeSizedFile(t, oldLink, 100, now.Add(-10*24*time.Hour))
	if err := os.Link(oldLink, newLink); err != nil {
		t.Fatalf("hardlink: %v", err)
	}
	// Note: setting timestamps on hardlinks updates the shared inode.
	// Use MaxAge=0, MaxBytes=50 so "a-old.bin" is chosen first lexicographically.
	out, err := Prune(PruneInput{
		Dir:      dir,
		MaxAge:   0,
		MaxBytes: 50,
		Now:      now,
	})
	if err != nil {
		t.Fatalf("prune: %v", err)
	}
	after, err := Scan(dir)
	if err != nil {
		t.Fatalf("scan after: %v", err)
	}
	if out.AfterBytes != after.TotalBytes {
		t.Errorf("COUNTEREXAMPLE I1/I2: Prune reported Before=%d After=%d Reclaimed=%d Removed=%d, but fresh Scan(dir).TotalBytes=%d (limit=50)",
			out.BeforeBytes, out.AfterBytes, out.ReclaimedBytes, out.RemovedFiles, after.TotalBytes)
	}

	// Idempotency check (I9): running Prune again with identical inputs must remove 0 files.
	out2, err := Prune(PruneInput{
		Dir:      dir,
		MaxAge:   0,
		MaxBytes: 50,
		Now:      now,
	})
	if err != nil {
		t.Fatalf("second prune: %v", err)
	}
	if out2.RemovedFiles != 0 {
		t.Errorf("COUNTEREXAMPLE I9: Prune is NOT idempotent with hardlinks: second run removed %d file(s), reclaimed %d B",
			out2.RemovedFiles, out2.ReclaimedBytes)
	}
}

// Property I1b: Hardlink age eviction drives AfterBytes negative and ReclaimedBytes > BeforeBytes.
func TestCounterexample_HardlinkNegativeAfterBytes(t *testing.T) {
	dir := t.TempDir()
	now := time.Date(2026, 12, 20, 12, 0, 0, 0, time.UTC)

	p1 := filepath.Join(dir, "link1.bin")
	p2 := filepath.Join(dir, "link2.bin")
	writeSizedFile(t, p1, 100, now.Add(-40*24*time.Hour))
	if err := os.Link(p1, p2); err != nil {
		t.Fatalf("hardlink: %v", err)
	}

	out, err := Prune(PruneInput{
		Dir:    dir,
		MaxAge: 30 * 24 * time.Hour,
		Now:    now,
	})
	if err != nil {
		t.Fatalf("prune: %v", err)
	}
	if out.AfterBytes < 0 || out.ReclaimedBytes > out.BeforeBytes {
		t.Errorf("COUNTEREXAMPLE I1b: Before=%d After=%d Reclaimed=%d (negative AfterBytes / reclaimed > before)",
			out.BeforeBytes, out.AfterBytes, out.ReclaimedBytes)
	}
}

// Property I5: If os.Stat(dir) says dir is an existing directory (including a symlink to a dir),
// Scan must walk the entries inside it.
func TestCounterexample_ScanRootSymlinkToDir(t *testing.T) {
	realDir := t.TempDir()
	writeSizedFile(t, filepath.Join(realDir, "item.bin"), 4096, time.Now())

	linkDir := filepath.Join(t.TempDir(), "cache-link")
	if err := os.Symlink(realDir, linkDir); err != nil {
		t.Fatalf("symlink: %v", err)
	}

	res, err := Scan(linkDir)
	if err != nil {
		t.Fatalf("scan symlink root: %v", err)
	}
	if !res.Exists || res.TotalBytes != 4096 {
		t.Errorf("COUNTEREXAMPLE I5: Scan(symlink-to-dir) returned Exists=%v TotalBytes=%d Files=%d (expected Exists=true TotalBytes=4096)",
			res.Exists, res.TotalBytes, len(res.Files))
	}
}

// Property I4: When MaxAge > 0 and Now is near year 0001 (or huge MaxAge hits time.Time{}),
// age eviction must not silently disable itself via cutoff.IsZero().
func TestCounterexample_CutoffIsZeroDisablesMaxAge(t *testing.T) {
	dir := t.TempDir()
	now := time.Date(1, 1, 2, 0, 0, 0, 0, time.UTC)
	cutoff := now.Add(-24 * time.Hour) // == time.Time{}
	writeSizedFile(t, filepath.Join(dir, "old.bin"), 64, time.Date(0, 12, 31, 0, 0, 0, 0, time.UTC))

	// Check whether the filesystem clamped the pre-1901 timestamp (e.g. ext4 clamps to 1901-12-13).
	scan, err := Scan(dir)
	if err != nil {
		t.Fatalf("scan: %v", err)
	}
	if len(scan.Files) != 1 || !scan.Files[0].LastAccess.Before(cutoff) {
		t.Skipf("filesystem clamped timestamp to %v (cannot store time before %v)", scan.Files[0].LastAccess, cutoff)
	}

	out, err := Prune(PruneInput{
		Dir:    dir,
		MaxAge: 24 * time.Hour,
		Now:    now,
	})
	if err != nil {
		t.Fatalf("prune: %v", err)
	}
	if out.RemovedFiles != 1 {
		t.Errorf("cutoff == time.Time{} silently disabled age eviction (RemovedFiles=%d, expected 1)",
			out.RemovedFiles)
	}
}

// Property test (no hardlinks, normal timestamps): verifies I2 (size cap), I3 (dry-run eq),
// I4 (age cap), and I9 (idempotency) hold across 200 randomized directory states.
func TestProperty_PruneNoHardlinks(t *testing.T) {
	rng := rand.New(rand.NewPCG(42, 7))
	now := time.Date(2026, 12, 20, 12, 0, 0, 0, time.UTC)

	for trial := range 200 {
		dir := t.TempDir()
		nFiles := rng.IntN(15)
		for i := range nFiles {
			sz := rng.IntN(500)
			ageHours := rng.IntN(2000)
			mt := now.Add(-time.Duration(ageHours) * time.Hour)
			writeSizedFile(t, filepath.Join(dir, fmt.Sprintf("f%02d.bin", i)), sz, mt)
		}
		maxAge := time.Duration(rng.IntN(1000)) * time.Hour
		maxBytes := int64(rng.IntN(2000))

		dry, err := Prune(PruneInput{Dir: dir, MaxAge: maxAge, MaxBytes: maxBytes, DryRun: true, Now: now})
		if err != nil {
			t.Fatalf("trial %d dry-run err: %v", trial, err)
		}
		realOut, err := Prune(PruneInput{Dir: dir, MaxAge: maxAge, MaxBytes: maxBytes, DryRun: false, Now: now})
		if err != nil {
			t.Fatalf("trial %d real err: %v", trial, err)
		}
		if dry.BeforeBytes != realOut.BeforeBytes || dry.AfterBytes != realOut.AfterBytes ||
			dry.ReclaimedBytes != realOut.ReclaimedBytes || dry.RemovedFiles != realOut.RemovedFiles {
			t.Fatalf("trial %d I3 violated: dry=%+v real=%+v", trial, dry, realOut)
		}
		after, err := Scan(dir)
		if err != nil {
			t.Fatalf("trial %d scan after: %v", trial, err)
		}
		if realOut.AfterBytes != after.TotalBytes {
			t.Fatalf("trial %d I1 violated: out.After=%d scan=%d", trial, realOut.AfterBytes, after.TotalBytes)
		}
		if maxBytes > 0 && after.TotalBytes > maxBytes {
			t.Fatalf("trial %d I2 violated: after=%d > maxBytes=%d", trial, after.TotalBytes, maxBytes)
		}
		if maxAge > 0 {
			cutoff := now.Add(-maxAge)
			for _, f := range after.Files {
				if f.LastAccess.Before(cutoff) {
					t.Fatalf("trial %d I4 violated: file %s atime=%v < cutoff=%v", trial, f.Path, f.LastAccess, cutoff)
				}
			}
		}
		if realOut.AfterBytes < 0 || realOut.ReclaimedBytes < 0 || realOut.BeforeBytes-realOut.AfterBytes != realOut.ReclaimedBytes {
			t.Fatalf("trial %d arithmetic invariant violated: %+v", trial, realOut)
		}
		idem, err := Prune(PruneInput{Dir: dir, MaxAge: maxAge, MaxBytes: maxBytes, DryRun: false, Now: now})
		if err != nil {
			t.Fatalf("trial %d idempotency err: %v", trial, err)
		}
		if idem.RemovedFiles != 0 || idem.ReclaimedBytes != 0 {
			t.Fatalf("trial %d I9 violated: second prune removed %d files (%d B)", trial, idem.RemovedFiles, idem.ReclaimedBytes)
		}
	}
}

// Property: ScanTotals agrees exactly with Scan on missing dirs, symlinked roots,
// nested directories, and hardlinked files.
func TestProperty_ScanTotalsMatchesScan(t *testing.T) {
	missing := filepath.Join(t.TempDir(), "missing")
	tot, err := ScanTotals(missing)
	if err != nil || tot.Exists {
		t.Fatalf("missing dir: got %+v, %v", tot, err)
	}

	realDir := t.TempDir()
	now := time.Date(2026, 12, 20, 12, 0, 0, 0, time.UTC)
	a := filepath.Join(realDir, "sub1", "a.bin")
	b := filepath.Join(realDir, "sub2", "b.bin")
	c := filepath.Join(realDir, "sub3", "c.bin")
	writeSizedFile(t, a, 1234, now)
	if err := os.MkdirAll(filepath.Dir(b), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Link(a, b); err != nil {
		t.Fatal(err)
	}
	writeSizedFile(t, c, 567, now)
	if err := os.Symlink(c, filepath.Join(realDir, "sym.bin")); err != nil {
		t.Fatal(err)
	}

	full, err := Scan(realDir)
	if err != nil {
		t.Fatalf("Scan: %v", err)
	}
	fast, err := ScanTotals(realDir)
	if err != nil {
		t.Fatalf("ScanTotals: %v", err)
	}
	portable, err := scanTotalsPortable(realDir)
	if err != nil {
		t.Fatalf("scanTotalsPortable: %v", err)
	}
	if full.TotalBytes != 1234+567 {
		t.Fatalf("expected 1801, Scan=%d", full.TotalBytes)
	}
	if fast.TotalBytes != full.TotalBytes || portable.TotalBytes != full.TotalBytes {
		t.Fatalf("mismatch: Scan=%d ScanTotals=%d Portable=%d", full.TotalBytes, fast.TotalBytes, portable.TotalBytes)
	}

	// Symlinked root must match real dir.
	linkDir := filepath.Join(t.TempDir(), "root-link")
	if err := os.Symlink(realDir, linkDir); err != nil {
		t.Fatal(err)
	}
	fastLink, err := ScanTotals(linkDir)
	if err != nil {
		t.Fatalf("ScanTotals(link): %v", err)
	}
	fullLink, err := Scan(linkDir)
	if err != nil {
		t.Fatalf("Scan(link): %v", err)
	}
	if !fastLink.Exists || fastLink.TotalBytes != full.TotalBytes || fullLink.TotalBytes != full.TotalBytes {
		t.Fatalf("symlink mismatch: fullLink=%+v fastLink=%+v want=%d", fullLink, fastLink, full.TotalBytes)
	}
}

// Regression #2: Scanning >4,000 entries in a single directory must not trigger
// checkptr straddling crashes under -race.
func TestRegression_LargeDirCheckptr(t *testing.T) {
	dir := t.TempDir()
	const n = 4500
	for i := range n {
		p := filepath.Join(dir, fmt.Sprintf("entry_%05d.bin", i))
		if err := os.WriteFile(p, []byte("x"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	tot, err := ScanTotals(dir)
	if err != nil || !tot.Exists || tot.TotalBytes != n {
		t.Fatalf("ScanTotals large dir = %+v, err=%v (want %d)", tot, err, n)
	}
	full, err := Scan(dir)
	if err != nil || len(full.Files) != n || full.TotalBytes != n {
		t.Fatalf("Scan large dir files=%d bytes=%d err=%v (want %d)", len(full.Files), full.TotalBytes, err, n)
	}
}

// Regression #13: Trailing slash on root dir must not emit double slashes.
func TestRegression_TrailingSlashPath(t *testing.T) {
	dir := t.TempDir()
	writeSizedFile(t, filepath.Join(dir, "f.bin"), 10, time.Now())
	res, err := Scan(dir + string(filepath.Separator))
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Files) != 1 || res.Files[0].Path != filepath.Join(dir, "f.bin") {
		t.Fatalf("unexpected path: %+v", res.Files)
	}
}
