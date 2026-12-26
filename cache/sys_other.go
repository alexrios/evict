//go:build !linux && !darwin

package cache

import (
	"io/fs"
	"time"
)

type fileID struct {
	dev uint64
	ino uint64
}

func lastAccessTime(info fs.FileInfo) time.Time {
	return info.ModTime()
}

func getHardlinkID(_ fs.FileInfo) (fileID, bool, bool) {
	return fileID{}, false, false
}

func isTransientDirErr(_ error) bool {
	return false
}

func scanTotalsFast(dir string) (ScanResult, error) {
	return scanTotalsPortable(dir)
}

func scanTotalsManyFast(dirs []string) ([]ScanResult, []error) {
	return scanTotalsManyPortable(dirs)
}

func scanFullFast(_ string) (ScanResult, error, bool) {
	return ScanResult{}, nil, false
}
