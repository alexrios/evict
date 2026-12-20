// Package cache measures directory usage and evicts stale files using age and LRU size limits.
package cache

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"time"
)

// FileEntry holds metadata needed for age-based and LRU size-based eviction.
type FileEntry struct {
	Path       string
	Size       int64
	LastAccess time.Time
}

// ScanResult summarizes a cache directory scan.
type ScanResult struct {
	Dir        string
	TotalBytes int64
	Files      []FileEntry
	Exists     bool
}

// Scan walks dir and records all regular files with their size and last-access timestamp.
// Missing directories return Exists=false with a nil error.
func Scan(dir string) (ScanResult, error) {
	info, err := os.Stat(dir)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return ScanResult{Dir: dir, Exists: false}, nil
		}
		return ScanResult{}, fmt.Errorf("stat %s: %w", dir, err)
	}
	if !info.IsDir() {
		return ScanResult{}, fmt.Errorf("not a directory: %s", dir)
	}

	res := ScanResult{Dir: dir, Exists: true}
	seen := make(map[fileID]struct{})
	err = filepath.WalkDir(dir, func(path string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			if errors.Is(walkErr, os.ErrPermission) || errors.Is(walkErr, os.ErrNotExist) {
				return nil
			}
			return walkErr
		}
		if d.IsDir() || d.Type()&fs.ModeSymlink != 0 {
			return nil
		}
		fi, err := d.Info()
		if err != nil {
			if errors.Is(err, os.ErrNotExist) || errors.Is(err, os.ErrPermission) {
				return nil
			}
			return err
		}
		if !fi.Mode().IsRegular() {
			return nil
		}
		if id, ok := getFileID(fi); ok {
			if _, dup := seen[id]; !dup {
				seen[id] = struct{}{}
				res.TotalBytes += fi.Size()
			}
		} else {
			res.TotalBytes += fi.Size()
		}
		res.Files = append(res.Files, FileEntry{
			Path:       path,
			Size:       fi.Size(),
			LastAccess: lastAccessTime(fi),
		})
		return nil
	})
	if err != nil {
		return ScanResult{}, fmt.Errorf("walk %s: %w", dir, err)
	}
	return res, nil
}
