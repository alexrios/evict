package cache

import (
	"cmp"
	"errors"
	"os"
	"slices"
	"time"
)

// PruneInput configures an eviction pass for a single directory.
type PruneInput struct {
	Dir      string
	MaxAge   time.Duration
	MaxBytes int64
	DryRun   bool
	Now      time.Time
}

// PruneOutput summarizes files and bytes removed (or eligible in dry-run mode).
type PruneOutput struct {
	Exists         bool
	BeforeBytes    int64
	AfterBytes     int64
	ReclaimedBytes int64
	RemovedFiles   int
	DryRun         bool
}

// Prune evicts files older than MaxAge first, then evicts least-recently-used files
// until total size is at or below MaxBytes.
func Prune(in PruneInput) (PruneOutput, error) {
	scan, err := Scan(in.Dir)
	if err != nil {
		return PruneOutput{}, err
	}
	if !scan.Exists {
		return PruneOutput{Exists: false, DryRun: in.DryRun}, nil
	}

	now := in.Now
	if now.IsZero() {
		now = time.Now()
	}

	files := slices.Clone(scan.Files)
	// Oldest last-access first for deterministic LRU eviction.
	slices.SortFunc(files, func(a, b FileEntry) int {
		if c := a.LastAccess.Compare(b.LastAccess); c != 0 {
			return c
		}
		return cmp.Compare(a.Path, b.Path)
	})

	cutoff := time.Time{}
	if in.MaxAge > 0 {
		cutoff = now.Add(-in.MaxAge)
	}

	remaining := scan.TotalBytes
	var errs []error
	var removed int

	for _, f := range files {
		tooOld := !cutoff.IsZero() && f.LastAccess.Before(cutoff)
		overCap := in.MaxBytes > 0 && remaining > in.MaxBytes
		if !tooOld && !overCap {
			continue
		}
		if !in.DryRun {
			if err := os.Remove(f.Path); err != nil && !errors.Is(err, os.ErrNotExist) {
				errs = append(errs, err)
				continue
			}
		}
		remaining -= f.Size
		removed++
	}

	return PruneOutput{
		Exists:         true,
		BeforeBytes:    scan.TotalBytes,
		AfterBytes:     remaining,
		ReclaimedBytes: scan.TotalBytes - remaining,
		RemovedFiles:   removed,
		DryRun:         in.DryRun,
	}, errors.Join(errs...)
}
