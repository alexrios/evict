//go:build linux && !(amd64 || arm64)

package cache

import (
	"errors"
	"io/fs"
	"syscall"
	"time"
)

type fileID struct {
	dev uint64
	ino uint64
}

func lastAccessTime(info fs.FileInfo) time.Time {
	if st, ok := info.Sys().(*syscall.Stat_t); ok {
		atime := time.Unix(int64(st.Atim.Sec), int64(st.Atim.Nsec))
		if atime.After(info.ModTime()) {
			return atime
		}
	}
	return info.ModTime()
}

func getHardlinkID(info fs.FileInfo) (fileID, bool, bool) {
	st, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		return fileID{}, false, false
	}
	if st.Nlink <= 1 {
		return fileID{}, false, true
	}
	return fileID{dev: uint64(st.Dev), ino: uint64(st.Ino)}, true, true
}

func isTransientDirErr(err error) bool {
	return errors.Is(err, syscall.ENOTDIR) || errors.Is(err, syscall.ELOOP)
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
