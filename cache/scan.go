// Package cache measures directory usage and evicts stale files using age and LRU size limits.
package cache

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"sync"
	"time"
)

// FileEntry holds metadata needed for age-based and LRU size-based eviction.
type FileEntry struct {
	Path       string
	Size       int64
	LastAccess time.Time
	id         fileID
	hasID      bool
}

// ScanResult summarizes a cache directory scan.
type ScanResult struct {
	Dir        string
	TotalBytes int64
	Files      []FileEntry
	Exists     bool
}

// ScanTotals computes Exists and hardlink-deduplicated TotalBytes for dir without
// allocating or retaining per-file FileEntry records.
func ScanTotals(dir string) (ScanResult, error) {
	return scanTotalsFast(dir)
}

// ScanTotalsMany scans all dirs concurrently using a shared worker pool (on Linux)
// and returns per-directory results and errors aligned with dirs.
func ScanTotalsMany(dirs []string) ([]ScanResult, []error) {
	return scanTotalsManyFast(dirs)
}

func scanTotalsManyPortable(dirs []string) ([]ScanResult, []error) {
	results := make([]ScanResult, len(dirs))
	rootErrs := make([]error, len(dirs))
	type dirTask struct {
		rootIdx int
		dir     string
	}
	var queue []dirTask
	for i, dir := range dirs {
		results[i] = ScanResult{Dir: dir}
		info, err := os.Stat(dir)
		if err != nil {
			if errors.Is(err, os.ErrNotExist) {
				continue
			}
			rootErrs[i] = fmt.Errorf("stat %s: %w", dir, err)
			continue
		}
		if !info.IsDir() {
			rootErrs[i] = fmt.Errorf("not a directory: %s", dir)
			continue
		}
		results[i].Exists = true
		queue = append(queue, dirTask{rootIdx: i, dir: filepath.Clean(dir)})
	}
	if len(queue) == 0 {
		return results, rootErrs
	}

	var (
		mu      sync.Mutex
		cond    = sync.NewCond(&mu)
		active  int
		done    bool
		seens   = make([]map[fileID]struct{}, len(dirs))
		errList = make([][]error, len(dirs))
	)
	for i := range dirs {
		seens[i] = make(map[fileID]struct{})
	}

	// Single bounded worker pool shared across all dirs (prevents len(dirs)*16 fd explosion).
	workers := max(1, min(runtime.GOMAXPROCS(0), 16))
	var wg sync.WaitGroup
	for range workers {
		wg.Go(func() {
			localSeen := make([]map[fileID]int64, len(dirs))
			localBytes := make([]int64, len(dirs))
			localErrs := make([][]error, len(dirs))
			for i := range dirs {
				localSeen[i] = make(map[fileID]int64, 64)
			}
			var subdirs []dirTask

			for {
				mu.Lock()
				for len(queue) == 0 && !done {
					if active == 0 {
						done = true
						cond.Broadcast()
						break
					}
					cond.Wait()
				}
				if done {
					mu.Unlock()
					break
				}
				curTask := queue[len(queue)-1]
				queue = queue[:len(queue)-1]
				active++
				mu.Unlock()

				idx := curTask.rootIdx
				cur := curTask.dir
				subdirs = subdirs[:0]
				f, openErr := os.Open(cur)
				if openErr != nil {
					if !errors.Is(openErr, os.ErrPermission) && !errors.Is(openErr, os.ErrNotExist) && !isTransientDirErr(openErr) {
						localErrs[idx] = append(localErrs[idx], openErr)
					}
				} else {
					entries, readErr := f.ReadDir(-1)
					_ = f.Close()
					if readErr != nil && !errors.Is(readErr, os.ErrPermission) && !errors.Is(readErr, os.ErrNotExist) && !isTransientDirErr(readErr) {
						localErrs[idx] = append(localErrs[idx], readErr)
					}
					for _, d := range entries {
						if d.Type()&fs.ModeSymlink != 0 {
							continue
						}
						if d.IsDir() {
							subdirs = append(subdirs, dirTask{rootIdx: idx, dir: filepath.Join(cur, d.Name())})
							continue
						}
						fi, err := d.Info()
						if err != nil {
							if errors.Is(err, os.ErrNotExist) || errors.Is(err, os.ErrPermission) {
								continue
							}
							localErrs[idx] = append(localErrs[idx], err)
							continue
						}
						if !fi.Mode().IsRegular() {
							continue
						}
						if id, hardlinked, _ := getHardlinkID(fi); hardlinked {
							if _, dup := localSeen[idx][id]; !dup {
								localSeen[idx][id] = fi.Size()
								localBytes[idx] += fi.Size()
							}
						} else {
							localBytes[idx] += fi.Size()
						}
					}
				}

				mu.Lock()
				if len(subdirs) > 0 {
					queue = append(queue, subdirs...)
					if len(subdirs) == 1 {
						cond.Signal()
					} else {
						cond.Broadcast()
					}
				}
				active--
				if len(queue) == 0 && active == 0 {
					done = true
					cond.Broadcast()
				}
				mu.Unlock()
			}

			mu.Lock()
			for i := range dirs {
				results[i].TotalBytes += localBytes[i]
				for id, sz := range localSeen[i] {
					if _, dup := seens[i][id]; dup {
						results[i].TotalBytes -= sz
					} else {
						seens[i][id] = struct{}{}
					}
				}
				if len(localErrs[i]) > 0 {
					errList[i] = append(errList[i], localErrs[i]...)
				}
			}
			mu.Unlock()
		})
	}

	wg.Wait()
	for i := range dirs {
		if rootErrs[i] != nil {
			continue
		}
		if err := errors.Join(errList[i]...); err != nil {
			results[i] = ScanResult{}
			rootErrs[i] = fmt.Errorf("walk %s: %w", dirs[i], err)
		}
	}
	return results, rootErrs
}

// Scan walks dir and records all regular files with their size and last-access timestamp.
// Missing directories return Exists=false with a nil error.
func Scan(dir string) (ScanResult, error) {
	if res, err, ok := scanFullFast(dir); ok {
		return res, err
	}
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

	// filepath.WalkDir uses Lstat on the root, so it stops immediately when dir itself
	// is a symlink to a directory. Resolve only the root symlink while keeping
	// symlink-skipping semantics for entries underneath it.
	walkRoot := dir
	if li, lerr := os.Lstat(dir); lerr == nil && li.Mode()&fs.ModeSymlink != 0 {
		resolved, rerr := filepath.EvalSymlinks(dir)
		if rerr != nil {
			return ScanResult{}, fmt.Errorf("resolve symlink %s: %w", dir, rerr)
		}
		walkRoot = resolved
	}

	res := ScanResult{Dir: dir, Exists: true}
	seen := make(map[fileID]struct{})
	err = filepath.WalkDir(walkRoot, func(path string, d fs.DirEntry, walkErr error) error {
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
		id, hardlinked, known := getHardlinkID(fi)
		if hardlinked {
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
			id:         id,
			hasID:      hardlinked && known,
		})
		return nil
	})
	if err != nil {
		return ScanResult{}, fmt.Errorf("walk %s: %w", dir, err)
	}
	return res, nil
}

// scanTotalsPortable computes hardlink-deduplicated totals in parallel using unsorted
// ReadDir(-1) calls without retaining FileEntry slices. Used on non-Linux platforms.
func scanTotalsPortable(dir string) (ScanResult, error) {
	res, errs := scanTotalsManyPortable([]string{dir})
	return res[0], errs[0]
}
