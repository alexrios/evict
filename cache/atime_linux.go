//go:build linux

package cache

import (
	"io/fs"
	"syscall"
	"time"
)

func lastAccessTime(info fs.FileInfo) time.Time {
	if st, ok := info.Sys().(*syscall.Stat_t); ok {
		atime := time.Unix(st.Atim.Sec, st.Atim.Nsec)
		if atime.After(info.ModTime()) {
			return atime
		}
	}
	return info.ModTime()
}
