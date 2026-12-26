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

	files := scan.Files
	// Only sort when LRU size-cap eviction is active; age-only eviction is order-independent.
	if in.MaxBytes > 0 {
		slices.SortFunc(files, func(a, b FileEntry) int {
			if c := a.LastAccess.Compare(b.LastAccess); c != 0 {
				return c
			}
			return cmp.Compare(a.Path, b.Path)
		})
	}

	// Track per-inode link counts only when at least one entry may be hardlinked.
	var linkCounts map[fileID]int
	for _, f := range files {
		if f.hasID {
			if linkCounts == nil {
				linkCounts = make(map[fileID]int)
			}
			linkCounts[f.id]++
		}
	}

	hasCutoff := in.MaxAge > 0
	var cutoff time.Time
	if hasCutoff {
		cutoff = now.Add(-in.MaxAge)
	}

	remaining := scan.TotalBytes
	var errs []error
	var removed int

	for _, f := range files {
		tooOld := hasCutoff && f.LastAccess.Before(cutoff)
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
		if f.hasID {
			linkCounts[f.id]--
			if linkCounts[f.id] == 0 {
				remaining -= f.Size
			}
		} else {
			remaining -= f.Size
		}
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
