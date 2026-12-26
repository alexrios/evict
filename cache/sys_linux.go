//go:build linux && (amd64 || arm64)

package cache

import (
	"encoding/binary"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"sync"
	"syscall"
	"time"
	"unsafe"
)

const (
	direntHeaderSize = 19 // d_ino(8) + d_off(8) + d_reclen(2) + d_type(1)
	dtUnknown        = syscall.DT_UNKNOWN
	dtDir            = syscall.DT_DIR
	dtLnk            = syscall.DT_LNK
	dtReg            = syscall.DT_REG
)

type fileID struct {
	dev uint64
	ino uint64
}

func lastAccessTime(info fs.FileInfo) time.Time {
	if st, ok := info.Sys().(*syscall.Stat_t); ok {
		atime := time.Unix(st.Atim.Sec, st.Atim.Nsec)
		if atime.After(info.ModTime()) {
			return atime
		}
	}
	return info.ModTime()
}

func statLastAccess(st *syscall.Stat_t) time.Time {
	atime := time.Unix(st.Atim.Sec, st.Atim.Nsec)
	mtime := time.Unix(st.Mtim.Sec, st.Mtim.Nsec)
	if atime.After(mtime) {
		return atime
	}
	return mtime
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

func fstatatNoFollow(dirfd int, name *byte, st *syscall.Stat_t) syscall.Errno {
	for {
		_, _, errno := syscall.Syscall6(
			sysNewFstatat,
			uintptr(dirfd),
			uintptr(unsafe.Pointer(name)),
			uintptr(unsafe.Pointer(st)),
			uintptr(0x100), // AT_SYMLINK_NOFOLLOW
			0, 0,
		)
		if errno == syscall.EINTR {
			continue
		}
		return errno
	}
}

func joinPath(dir, name string) string {
	if dir == "/" {
		return "/" + name
	}
	return dir + "/" + name
}

// fstatatBytes ensures NUL termination before passing a pointer to newfstatat.
func fstatatBytes(dirfd int, nameBytes []byte, st *syscall.Stat_t) syscall.Errno {
	var cbuf [256]byte
	if len(nameBytes) < len(cbuf) {
		copy(cbuf[:], nameBytes)
		cbuf[len(nameBytes)] = 0
		return fstatatNoFollow(dirfd, &cbuf[0], st)
	}
	tmp := make([]byte, len(nameBytes)+1)
	copy(tmp, nameBytes)
	return fstatatNoFollow(dirfd, &tmp[0], st)
}

type rootTask struct {
	rootIdx int
	dir     string
	isRoot  bool
}

// walkLinux runs a single unified parallel ReadDirent + io_uring/newfstatat pool across dirs.
// When collectFiles is true, per-file FileEntry records are returned for Prune.
func walkLinux(dirs []string, collectFiles bool) ([]ScanResult, []error) {
	results := make([]ScanResult, len(dirs))
	rootErrs := make([]error, len(dirs))
	var queue []rootTask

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
		walkRoot := filepath.Clean(dir)
		if collectFiles {
			if li, lerr := os.Lstat(walkRoot); lerr == nil && li.Mode()&fs.ModeSymlink != 0 {
				resolved, rerr := filepath.EvalSymlinks(walkRoot)
				if rerr != nil {
					rootErrs[i] = fmt.Errorf("resolve symlink %s: %w", dir, rerr)
					continue
				}
				walkRoot = filepath.Clean(resolved)
			}
		}
		results[i].Exists = true
		queue = append(queue, rootTask{rootIdx: i, dir: walkRoot, isRoot: true})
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

	workers := max(1, min(runtime.GOMAXPROCS(0), 32))
	const readBufSize = 131072 // 128 KiB

	var wg sync.WaitGroup
	for range workers {
		wg.Go(func() {
			buf := make([]byte, readBufSize)
			localBytes := make([]int64, len(dirs))
			localSeen := make([]map[fileID]int64, len(dirs))
			localErrs := make([][]error, len(dirs))
			var localFiles [][]FileEntry
			if collectFiles {
				localFiles = make([][]FileEntry, len(dirs))
			}
			for i := range dirs {
				localSeen[i] = make(map[fileID]int64, 64)
			}
			var batch []rootTask
			var st syscall.Stat_t

			runtime.LockOSThread()
			defer runtime.UnlockOSThread()
			ring, useRing := newStatxRing(statxRingDepth, collectFiles)
			defer func() {
				if ring != nil {
					ring.close()
				}
			}()

			recordStatx := func(idx int, cur, name string, sx *statxBuf) {
				var id fileID
				sz := int64(sx.size)
				hardlinked := sx.nlink > 1
				if hardlinked {
					id = fileID{dev: sx.devID(), ino: sx.ino}
					if _, dup := localSeen[idx][id]; !dup {
						localSeen[idx][id] = sz
						localBytes[idx] += sz
					}
				} else {
					localBytes[idx] += sz
				}
				if collectFiles {
					localFiles[idx] = append(localFiles[idx], FileEntry{
						Path:       joinPath(cur, name),
						Size:       sz,
						LastAccess: sx.lastAccess(),
						id:         id,
						hasID:      hardlinked,
					})
				}
			}

			recordFile := func(idx int, cur, name string, st *syscall.Stat_t) {
				var id fileID
				hardlinked := st.Nlink > 1
				if hardlinked {
					id = fileID{dev: uint64(st.Dev), ino: uint64(st.Ino)}
					if _, dup := localSeen[idx][id]; !dup {
						localSeen[idx][id] = st.Size
						localBytes[idx] += st.Size
					}
				} else {
					localBytes[idx] += st.Size
				}
				if collectFiles {
					localFiles[idx] = append(localFiles[idx], FileEntry{
						Path:       joinPath(cur, name),
						Size:       st.Size,
						LastAccess: statLastAccess(st),
						id:         id,
						hasID:      hardlinked,
					})
				}
			}

			var activeFD int
			var fallbackStat func(fd int, idx int, cur string, nameBytes []byte, unknown bool)
			fallbackStat = func(fd int, idx int, cur string, nameBytes []byte, unknown bool) {
				if errno := fstatatBytes(fd, nameBytes, &st); errno == 0 {
					mode := st.Mode & syscall.S_IFMT
					if unknown && mode == syscall.S_IFDIR {
						batch = append(batch, rootTask{rootIdx: idx, dir: joinPath(cur, string(nameBytes))})
						return
					}
					if mode != syscall.S_IFREG {
						return
					}
					var name string
					if collectFiles {
						name = string(nameBytes)
					}
					recordFile(idx, cur, name, &st)
				} else if errno != syscall.ENOENT && errno != syscall.EACCES && errno != syscall.EPERM {
					localErrs[idx] = append(localErrs[idx], fmt.Errorf("stat %s: %w", joinPath(cur, string(nameBytes)), errno))
				}
			}

			handleCQE := func(_ int, res int32, sx *statxBuf, meta statxSlotMeta, nameBytes []byte) {
				if res < 0 {
					errno := syscall.Errno(-res)
					// Kernel/seccomp may allow io_uring_setup while rejecting IORING_OP_STATX.
					if errno == syscall.EINVAL || errno == syscall.ENOSYS || errno == syscall.EOPNOTSUPP {
						useRing = false
						fallbackStat(activeFD, meta.rootIdx, meta.dir, nameBytes, meta.unknown)
						return
					}
					if errno != syscall.ENOENT && errno != syscall.EACCES && errno != syscall.EPERM {
						localErrs[meta.rootIdx] = append(localErrs[meta.rootIdx], fmt.Errorf("statx %s: %w", joinPath(meta.dir, string(nameBytes)), errno))
					}
					return
				}
				mode := sx.mode & syscall.S_IFMT
				if meta.unknown && mode == syscall.S_IFDIR {
					batch = append(batch, rootTask{rootIdx: meta.rootIdx, dir: joinPath(meta.dir, string(nameBytes))})
					return
				}
				if mode != syscall.S_IFREG {
					return
				}
				var name string
				if collectFiles {
					name = string(nameBytes)
				}
				recordStatx(meta.rootIdx, meta.dir, name, sx)
			}

			flushRing := func(fd int) {
				activeFD = fd
				uncompleted := ring.flush(nil, handleCQE)
				if len(uncompleted) > 0 {
					// Close the ring before returning so no in-flight SQEs can observe a reused dirfd.
					useRing = false
					for _, slot := range uncompleted {
						meta := ring.meta[slot]
						fallbackStat(fd, meta.rootIdx, meta.dir, ring.names[slot][:meta.nameLen], meta.unknown)
					}
					ring.close()
					ring = nil
				} else if !useRing && ring != nil {
					ring.close()
					ring = nil
				}
			}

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
				batch = batch[:0]

				openFlags := syscall.O_RDONLY | syscall.O_DIRECTORY | syscall.O_CLOEXEC
				if !curTask.isRoot {
					openFlags |= syscall.O_NOFOLLOW
				}
				var fd int
				var openErr error
				for {
					fd, openErr = syscall.Open(cur, openFlags, 0)
					if !errors.Is(openErr, syscall.EINTR) {
						break
					}
				}
				if openErr != nil {
					if !errors.Is(openErr, os.ErrPermission) &&
						!errors.Is(openErr, os.ErrNotExist) &&
						!errors.Is(openErr, syscall.ELOOP) &&
						!errors.Is(openErr, syscall.ENOTDIR) {
						localErrs[idx] = append(localErrs[idx], fmt.Errorf("open %s: %w", cur, openErr))
					}
				} else {
					for {
						var n int
						var readErr error
						for {
							n, readErr = syscall.ReadDirent(fd, buf)
							if !errors.Is(readErr, syscall.EINTR) {
								break
							}
						}
						if n > 0 {
							off := 0
							for off+direntHeaderSize <= n {
								reclen := int(binary.NativeEndian.Uint16(buf[off+16 : off+18]))
								if reclen < direntHeaderSize || off+reclen > n {
									break
								}
								dType := buf[off+18]
								rawName := buf[off+direntHeaderSize : off+reclen]
								off += reclen

								nameLen := 0
								for nameLen < len(rawName) && rawName[nameLen] != 0 {
									nameLen++
								}
								if nameLen == 0 ||
									(nameLen == 1 && rawName[0] == '.') ||
									(nameLen == 2 && rawName[0] == '.' && rawName[1] == '.') {
									continue
								}
								nameBytes := rawName[:nameLen]

								switch dType {
								case dtDir:
									batch = append(batch, rootTask{rootIdx: idx, dir: joinPath(cur, string(nameBytes))})
								case dtLnk:
									continue
								case dtReg:
									if useRing && ring.enqueue(fd, idx, cur, nameBytes, false) {
										if ring.pending == ring.depth {
											flushRing(fd)
										}
										continue
									}
									fallbackStat(fd, idx, cur, nameBytes, false)
								default:
									if useRing && ring.enqueue(fd, idx, cur, nameBytes, true) {
										if ring.pending == ring.depth {
											flushRing(fd)
										}
										continue
									}
									fallbackStat(fd, idx, cur, nameBytes, true)
								}
							}
						}
						if readErr != nil {
							if !errors.Is(readErr, os.ErrPermission) && !errors.Is(readErr, os.ErrNotExist) {
								localErrs[idx] = append(localErrs[idx], fmt.Errorf("readdir %s: %w", cur, readErr))
							}
							break
						}
						if n <= 0 {
							break
						}
					}
					if useRing {
						flushRing(fd)
					}
					_ = syscall.Close(fd)
				}

				mu.Lock()
				if len(batch) > 0 {
					queue = append(queue, batch...)
					if len(batch) == 1 {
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
				if collectFiles && len(localFiles[i]) > 0 {
					results[i].Files = append(results[i].Files, localFiles[i]...)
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

func isTransientDirErr(err error) bool {
	return errors.Is(err, syscall.ENOTDIR) || errors.Is(err, syscall.ELOOP)
}

func scanTotalsFast(dir string) (ScanResult, error) {
	res, errs := walkLinux([]string{dir}, false)
	return res[0], errs[0]
}

func scanTotalsManyFast(dirs []string) ([]ScanResult, []error) {
	return walkLinux(dirs, false)
}

func scanFullFast(dir string) (ScanResult, error, bool) {
	res, errs := walkLinux([]string{dir}, true)
	return res[0], errs[0], true
}
