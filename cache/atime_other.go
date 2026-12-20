//go:build !linux && !darwin

package cache

import (
	"io/fs"
	"time"
)

func lastAccessTime(info fs.FileInfo) time.Time {
	return info.ModTime()
}
