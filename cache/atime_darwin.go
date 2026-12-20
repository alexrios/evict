//go:build darwin

package cache

import (
	"io/fs"
	"syscall"
	"time"
)

func lastAccessTime(info fs.FileInfo) time.Time {
	if st, ok := info.Sys().(*syscall.Stat_t); ok {
		atime := time.Unix(st.Atimespec.Sec, st.Atimespec.Nsec)
		if atime.After(info.ModTime()) {
			return atime
		}
	}
	return info.ModTime()
}
