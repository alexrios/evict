//go:build !linux && !darwin

package cache

import "io/fs"

type fileID struct {
	dev uint64
	ino uint64
}

func getFileID(_ fs.FileInfo) (fileID, bool) {
	return fileID{}, false
}
