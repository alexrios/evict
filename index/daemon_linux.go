//go:build linux

package index

import (
	"bufio"
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io/fs"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"
	"unsafe"

	"github.com/alexrios/evict/cache"
	"github.com/alexrios/evict/paths"
)

const (
	inotifyBaseMask = syscall.IN_CREATE |
		syscall.IN_DELETE |
		syscall.IN_CLOSE_WRITE |
		syscall.IN_MOVED_FROM |
		syscall.IN_MOVED_TO |
		syscall.IN_ATTRIB |
		syscall.IN_DELETE_SELF |
		syscall.IN_MOVE_SELF
	inotifyChildMask    = inotifyBaseMask | syscall.IN_DONT_FOLLOW | syscall.IN_ONLYDIR
	inotifyAncestorMask = syscall.IN_CREATE | syscall.IN_MOVED_TO | syscall.IN_DELETE_SELF | syscall.IN_MOVE_SELF | syscall.IN_ONLYDIR
	debounceWindow      = 150 * time.Millisecond
)

type watchRef struct {
	targetIdx  int
	dir        string
	dev        uint64
	ino        uint64
	hasID      bool
	isRoot     bool
	isAncestor bool
	waitFor    string // next path component under dir when isAncestor is true
}

func statDevIno(path string) (dev, ino uint64, ok bool) {
	fi, err := os.Lstat(path)
	if err != nil {
		return 0, 0, false
	}
	st, ok := fi.Sys().(*syscall.Stat_t)
	if !ok {
		return 0, 0, false
	}
	return uint64(st.Dev), uint64(st.Ino), true
}

func daemonLockFree(lockPath string) bool {
	f, err := os.OpenFile(lockPath, os.O_RDWR, 0)
	if err != nil {
		return true
	}
	defer func() { _ = f.Close() }()
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		return false
	}
	_ = syscall.Flock(int(f.Fd()), syscall.LOCK_UN)
	return true
}

func sameFile(a, b os.FileInfo) bool {
	if a == nil || b == nil {
		return false
	}
	sa, okA := a.Sys().(*syscall.Stat_t)
	sb, okB := b.Sys().(*syscall.Stat_t)
	if !okA || !okB {
		return false
	}
	return sa.Dev == sb.Dev && sa.Ino == sb.Ino
}

// RunDaemon starts the unprivileged Linux inotify + Unix socket cache index daemon.
// It blocks until ctx is canceled or STOP is received over the socket.
func RunDaemon(ctx context.Context, targets []paths.Target, socketPath, indexPath string) error {
	if socketPath == "" {
		return errors.New("could not determine daemon socket path")
	}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()

	// Serialize startup/shutdown with an exclusive flock so stop+restart cannot
	// unlink a newly started daemon's live socket.
	sockDir := filepath.Dir(socketPath)
	if err := os.MkdirAll(sockDir, 0o700); err != nil {
		return fmt.Errorf("mkdir socket dir %s: %w", sockDir, err)
	}
	lockPath := socketPath + ".lock"
	lockFile, err := os.OpenFile(lockPath, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return fmt.Errorf("open lock %s: %w", lockPath, err)
	}
	defer func() { _ = lockFile.Close() }()
	if err := syscall.Flock(int(lockFile.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		return fmt.Errorf("daemon already running at %s", socketPath)
	}
	defer func() { _ = syscall.Flock(int(lockFile.Fd()), syscall.LOCK_UN) }()

	// Initialize inotify BEFORE the initial scan so changes during startup are not missed.
	ifd, err := syscall.InotifyInit1(syscall.IN_CLOEXEC | syscall.IN_NONBLOCK)
	if err != nil {
		return fmt.Errorf("inotify_init1: %w", err)
	}
	inotifyFile := os.NewFile(uintptr(ifd), "inotify")
	defer func() { _ = inotifyFile.Close() }()

	var (
		mu          sync.RWMutex
		store       = NewStore()
		lastUpdated time.Time
		degraded    bool
		lastErr     string
		rescans     atomic.Int64
		watchedDirs atomic.Int64
		enospcOnce  sync.Once
	)

	markDegraded := func(msg string) {
		mu.Lock()
		degraded = true
		lastErr = msg
		store.Degraded = true
		store.LastError = msg
		mu.Unlock()
		enospcOnce.Do(func() {
			fmt.Fprintf(os.Stderr, "evict daemon: %s\n", msg)
		})
	}

	var wmu sync.Mutex
	wdMap := make(map[int][]watchRef)

	addRefLocked := func(wd int, ref watchRef) {
		refs := wdMap[wd]
		for i := range refs {
			if refs[i].targetIdx == ref.targetIdx && refs[i].isAncestor == ref.isAncestor && refs[i].waitFor == ref.waitFor {
				refs[i].dir = ref.dir
				if ref.hasID {
					refs[i].dev, refs[i].ino, refs[i].hasID = ref.dev, ref.ino, true
				}
				if ref.isRoot {
					refs[i].isRoot = true
				}
				return
			}
		}
		if len(refs) == 0 {
			watchedDirs.Add(1)
		}
		wdMap[wd] = append(refs, ref)
	}

	// Remove any ancestor watches previously registered for targetIdx once the target exists.
	removeAncestorsLocked := func(targetIdx int) {
		for wd, refs := range wdMap {
			kept := refs[:0]
			for _, r := range refs {
				if r.isAncestor && r.targetIdx == targetIdx {
					continue
				}
				kept = append(kept, r)
			}
			if len(kept) == 0 {
				delete(wdMap, wd)
				watchedDirs.Add(-1)
				_, _ = syscall.InotifyRmWatch(ifd, uint32(wd))
			} else {
				wdMap[wd] = kept
			}
		}
	}

	// Remove non-ancestor watches for targetIdx (e.g. when its root disappeared during overflow).
	removeNonAncestorTargetWatchesLocked := func(targetIdx int) {
		for wd, refs := range wdMap {
			kept := refs[:0]
			for _, r := range refs {
				if r.targetIdx == targetIdx && !r.isAncestor {
					continue
				}
				kept = append(kept, r)
			}
			if len(kept) == 0 {
				delete(wdMap, wd)
				watchedDirs.Add(-1)
				_, _ = syscall.InotifyRmWatch(ifd, uint32(wd))
			} else {
				wdMap[wd] = kept
			}
		}
	}

	// Remove all watches belonging to targetIdx (e.g. when its root is moved away).
	removeTargetWatchesLocked := func(targetIdx int) {
		for wd, refs := range wdMap {
			kept := refs[:0]
			for _, r := range refs {
				if r.targetIdx == targetIdx {
					continue
				}
				kept = append(kept, r)
			}
			if len(kept) == 0 {
				delete(wdMap, wd)
				watchedDirs.Add(-1)
				_, _ = syscall.InotifyRmWatch(ifd, uint32(wd))
			} else {
				wdMap[wd] = kept
			}
		}
	}

	// Hold wmu across InotifyAddWatch + addRefLocked so concurrent IN_IGNORED
	// processing cannot interleave and leave a stale wd in wdMap.
	addWatchLocked := func(path string, mask uint32, ref watchRef) error {
		// If this wd already tracks a full (non-ancestor) ref, OR with IN_MASK_ADD
		// so an ancestor watch never downgrades a full target watch mask.
		wd, werr := syscall.InotifyAddWatch(ifd, path, mask|syscall.IN_MASK_ADD)
		if werr != nil {
			return werr
		}
		addRefLocked(wd, ref)
		return nil
	}

	addAncestorWatch := func(targetIdx int, targetDir string) {
		cleanTarget := filepath.Clean(targetDir)
		for attempt := range 8 {
			cur := cleanTarget
			watched := false
			for {
				parent := filepath.Dir(cur)
				if parent == cur {
					return
				}
				base := filepath.Base(cur)
				wmu.Lock()
				werr := addWatchLocked(parent, inotifyAncestorMask, watchRef{
					targetIdx:  targetIdx,
					dir:        parent,
					isAncestor: true,
					waitFor:    base,
				})
				wmu.Unlock()
				if werr == nil {
					watched = true
					break
				}
				if errors.Is(werr, syscall.ENOSPC) {
					markDegraded("inotify watch limit reached (ENOSPC); raise fs.inotify.max_user_watches")
					return
				}
				cur = parent
			}
			if !watched {
				return
			}
			// Only retry closer to the leaf if an intermediate ancestor (not targetDir itself)
			// appeared as a directory mid-ascent, and never drop the watch on the final attempt.
			if cur != cleanTarget && attempt < 7 {
				if info, serr := os.Stat(cur); serr == nil && info.IsDir() {
					wmu.Lock()
					removeAncestorsLocked(targetIdx)
					wmu.Unlock()
					continue
				}
			}
			return
		}
	}

	addWatchTree := func(targetIdx int, root string, followRootSymlink bool) bool {
		walkRoot := filepath.Clean(root)
		if followRootSymlink {
			if li, lerr := os.Lstat(walkRoot); lerr == nil && li.Mode()&fs.ModeSymlink != 0 {
				if resolved, rerr := filepath.EvalSymlinks(walkRoot); rerr == nil {
					walkRoot = filepath.Clean(resolved)
				}
			}
		}
		rootWatched := false
		_ = filepath.WalkDir(walkRoot, func(p string, d fs.DirEntry, walkErr error) error {
			if walkErr != nil {
				return nil
			}
			if !d.IsDir() || d.Type()&fs.ModeSymlink != 0 {
				return nil
			}
			mask := uint32(inotifyChildMask)
			isRoot := followRootSymlink && p == walkRoot
			if isRoot {
				mask = uint32(inotifyBaseMask | syscall.IN_ONLYDIR)
			}
			dev, ino, hasID := statDevIno(p)
			wmu.Lock()
			werr := addWatchLocked(p, mask, watchRef{
				targetIdx: targetIdx,
				dir:       p,
				dev:       dev,
				ino:       ino,
				hasID:     hasID,
				isRoot:    isRoot,
			})
			wmu.Unlock()
			if werr != nil {
				if errors.Is(werr, syscall.ENOSPC) {
					markDegraded("inotify watch limit reached (ENOSPC); raise fs.inotify.max_user_watches")
					return filepath.SkipAll
				}
				return nil
			}
			if isRoot {
				rootWatched = true
			}
			return nil
		})
		return rootWatched
	}

	var attachMu sync.Mutex
	attachTarget := func(i int) {
		attachMu.Lock()
		defer attachMu.Unlock()
		for range 4 {
			if info, serr := os.Stat(targets[i].Dir); serr == nil && info.IsDir() {
				wmu.Lock()
				removeAncestorsLocked(i)
				wmu.Unlock()
				if addWatchTree(i, targets[i].Dir, true) {
					return
				}
				mu.RLock()
				deg := degraded
				mu.RUnlock()
				if deg {
					return
				}
			}
			wmu.Lock()
			removeNonAncestorTargetWatchesLocked(i)
			removeAncestorsLocked(i)
			wmu.Unlock()
			addAncestorWatch(i, targets[i].Dir)
			if info, serr := os.Stat(targets[i].Dir); serr == nil && info.IsDir() {
				continue
			}
			return
		}
	}

	for i := range targets {
		attachTarget(i)
	}

	// Now run the initial scan (events occurring during this scan are already queued in ifd).
	dirs := make([]string, len(targets))
	for i, t := range targets {
		dirs[i] = t.Dir
	}
	scans, errs := cache.ScanTotalsMany(dirs)
	now := time.Now().UTC()
	mu.Lock()
	store = store.UpdateFromScans(targets, scans, errs, "daemon", now)
	store.Degraded = degraded
	store.LastError = lastErr
	lastUpdated = now
	initialSnap := store.Clone()
	mu.Unlock()
	if err := Save(indexPath, initialSnap); err != nil {
		return err
	}

	// Bind Unix socket (0600 inside 0700 dir).
	_ = os.Remove(socketPath)
	ln, err := net.Listen("unix", socketPath)
	if err != nil {
		return fmt.Errorf("listen %s: %w", socketPath, err)
	}
	// Disable auto-unlink on Close so socketPath stays present until wg.Wait() finishes
	// and deferred Flock(LOCK_UN) is about to run; otherwise StopDaemon returns early.
	if ul, ok := ln.(*net.UnixListener); ok {
		ul.SetUnlinkOnClose(false)
	}
	_ = os.Chmod(socketPath, 0o600)
	sockInfo, _ := os.Stat(socketPath)
	defer func() {
		_ = ln.Close()
		if cur, statErr := os.Stat(socketPath); statErr == nil && sameFile(sockInfo, cur) {
			_ = os.Remove(socketPath)
		}
	}()

	// Lossless dirty set + single wakeup channel.
	var (
		dirtyMu      sync.Mutex
		dirtySet     = make(map[int]struct{})
		resyncNeeded bool
		wakeCh       = make(chan struct{}, 1)
	)
	signalWake := func() {
		select {
		case wakeCh <- struct{}{}:
		default:
		}
	}
	markDirty := func(idx int) {
		dirtyMu.Lock()
		dirtySet[idx] = struct{}{}
		dirtyMu.Unlock()
		signalWake()
	}
	markResyncAll := func() {
		dirtyMu.Lock()
		resyncNeeded = true
		for i := range targets {
			dirtySet[i] = struct{}{}
		}
		dirtyMu.Unlock()
		signalWake()
	}

	var (
		wg      sync.WaitGroup
		readErr error
		errMu   sync.Mutex
	)
	setRunErr := func(err error) {
		errMu.Lock()
		if readErr == nil {
			readErr = err
		}
		errMu.Unlock()
		cancel()
	}

	// Goroutine 1: inotify event reader.
	wg.Go(func() {
		buf := make([]byte, 64*1024)
		consecutiveErrs := 0
		for {
			if ctx.Err() != nil {
				return
			}
			_ = inotifyFile.SetReadDeadline(time.Now().Add(250 * time.Millisecond))
			n, rerr := inotifyFile.Read(buf)
			if rerr != nil {
				if errors.Is(rerr, os.ErrDeadlineExceeded) || errors.Is(rerr, syscall.EINTR) {
					consecutiveErrs = 0
					continue
				}
				if ctx.Err() != nil {
					return
				}
				consecutiveErrs++
				if consecutiveErrs >= 3 {
					setRunErr(fmt.Errorf("inotify read failed: %w", rerr))
					return
				}
				time.Sleep(25 * time.Millisecond)
				continue
			}
			consecutiveErrs = 0
			off := 0
			for off+syscall.SizeofInotifyEvent <= n {
				ev := (*syscall.InotifyEvent)(unsafe.Pointer(&buf[off]))
				nameEnd := off + syscall.SizeofInotifyEvent + int(ev.Len)
				if nameEnd > n {
					break
				}
				if ev.Mask&syscall.IN_Q_OVERFLOW != 0 {
					markResyncAll()
					off = nameEnd
					continue
				}
				var name string
				if ev.Len > 0 {
					nameBytes := buf[off+syscall.SizeofInotifyEvent : nameEnd]
					name = strings.TrimRight(string(nameBytes), "\x00")
				}
				wd := int(ev.Wd)

				wmu.Lock()
				refs := append([]watchRef(nil), wdMap[wd]...)
				if ev.Mask&syscall.IN_IGNORED != 0 && len(refs) > 0 {
					delete(wdMap, wd)
					watchedDirs.Add(-1)
				}
				wmu.Unlock()

				for _, ref := range refs {
					if ref.isAncestor {
						if ev.Mask&(syscall.IN_IGNORED|syscall.IN_DELETE_SELF|syscall.IN_MOVE_SELF) != 0 {
							wmu.Lock()
							removeAncestorsLocked(ref.targetIdx)
							wmu.Unlock()
							attachTarget(ref.targetIdx)
							markDirty(ref.targetIdx)
							continue
						}
						if ev.Mask&(syscall.IN_CREATE|syscall.IN_MOVED_TO) != 0 && name == ref.waitFor {
							attachTarget(ref.targetIdx)
							markDirty(ref.targetIdx)
						}
						continue
					}
					if ref.isRoot && ev.Mask&(syscall.IN_IGNORED|syscall.IN_MOVE_SELF|syscall.IN_DELETE_SELF) != 0 {
						// Root moved or deleted: reclaim old subtree watches and re-attach target/ancestor.
						wmu.Lock()
						removeTargetWatchesLocked(ref.targetIdx)
						wmu.Unlock()
						attachTarget(ref.targetIdx)
						markDirty(ref.targetIdx)
						continue
					}
					if !ref.isRoot && ev.Mask&syscall.IN_MOVE_SELF != 0 {
						// Linux emits IN_MOVED_TO on parent BEFORE IN_MOVE_SELF on the moved dir.
						// Keep the watch if curRef.dir still resolves to the same (dev, ino)
						// (in-cache rename); otherwise remove only this ref to avoid leaks and
						// preserve any sibling targets sharing the same wd.
						wmu.Lock()
						curRefs := wdMap[wd]
						keep := false
						for _, cr := range curRefs {
							if cr.targetIdx == ref.targetIdx && !cr.isAncestor && !cr.isRoot && cr.hasID {
								if d, i, ok := statDevIno(cr.dir); ok && d == cr.dev && i == cr.ino {
									keep = true
									break
								}
							}
						}
						if !keep && len(curRefs) > 0 {
							prefix := ref.dir + string(filepath.Separator)
							for otherWD, oRefs := range wdMap {
								kept := oRefs[:0]
								for _, cr := range oRefs {
									if cr.targetIdx == ref.targetIdx && !cr.isAncestor && !cr.isRoot &&
										(otherWD == wd || strings.HasPrefix(cr.dir, prefix)) {
										continue
									}
									kept = append(kept, cr)
								}
								if len(kept) == 0 {
									delete(wdMap, otherWD)
									watchedDirs.Add(-1)
									_, _ = syscall.InotifyRmWatch(ifd, uint32(otherWD))
								} else {
									wdMap[otherWD] = kept
								}
							}
						}
						wmu.Unlock()
						markDirty(ref.targetIdx)
						continue
					}
					if ev.Mask&(syscall.IN_CREATE|syscall.IN_MOVED_TO) != 0 && ev.Mask&syscall.IN_ISDIR != 0 && name != "" {
						addWatchTree(ref.targetIdx, filepath.Join(ref.dir, name), false)
					}
					markDirty(ref.targetIdx)
				}
				off = nameEnd
			}
		}
	})

	// Goroutine 2: debounced rescan worker (lossless dirty set + overflow resync).
	wg.Go(func() {
		timer := time.NewTimer(time.Hour)
		if !timer.Stop() {
			<-timer.C
		}
		defer timer.Stop()
		armed := false

		flush := func() {
			dirtyMu.Lock()
			if len(dirtySet) == 0 && !resyncNeeded {
				dirtyMu.Unlock()
				return
			}
			doResync := resyncNeeded
			resyncNeeded = false
			dirtyTargets := make([]paths.Target, 0, len(dirtySet))
			dirtyDirs := make([]string, 0, len(dirtySet))
			dirtyIdxs := make([]int, 0, len(dirtySet))
			for idx := range dirtySet {
				dirtyIdxs = append(dirtyIdxs, idx)
				dirtyTargets = append(dirtyTargets, targets[idx])
				dirtyDirs = append(dirtyDirs, targets[idx].Dir)
			}
			clear(dirtySet)
			dirtyMu.Unlock()

			if doResync {
				for _, idx := range dirtyIdxs {
					// Drop stale watches for any subdirs moved out while IN_Q_OVERFLOW dropped events.
					wmu.Lock()
					removeTargetWatchesLocked(idx)
					wmu.Unlock()
					attachTarget(idx)
				}
			}

			dScans, dErrs := cache.ScanTotalsMany(dirtyDirs)
			ts := time.Now().UTC()
			mu.Lock()
			store = store.UpdateFromScans(dirtyTargets, dScans, dErrs, "daemon", ts)
			store.Degraded = degraded
			store.LastError = lastErr
			lastUpdated = ts
			snapshot := store.Clone()
			mu.Unlock()
			rescans.Add(1)
			_ = Save(indexPath, snapshot)
		}

		for {
			select {
			case <-ctx.Done():
				return
			case <-wakeCh:
				if !armed {
					timer.Reset(debounceWindow)
					armed = true
				}
			case <-timer.C:
				armed = false
				flush()
			}
		}
	})

	// Goroutine 3: unblock both Accept and inotifyFile.Read immediately on shutdown.
	wg.Go(func() {
		<-ctx.Done()
		_ = ln.Close()
		_ = inotifyFile.SetReadDeadline(time.Now())
	})

	acceptErrs := 0
	for {
		conn, aerr := ln.Accept()
		if aerr != nil {
			if ctx.Err() != nil {
				break
			}
			acceptErrs++
			if acceptErrs >= 5 {
				setRunErr(fmt.Errorf("accept loop failed: %w", aerr))
				break
			}
			time.Sleep(25 * time.Millisecond)
			continue
		}
		acceptErrs = 0
		go func(c net.Conn) {
			defer func() { _ = c.Close() }()
			_ = c.SetDeadline(time.Now().Add(time.Second))
			line, rerr := bufio.NewReader(c).ReadString('\n')
			if rerr != nil {
				return
			}
			switch strings.TrimSpace(line) {
			case "PING":
				_, _ = c.Write([]byte("OK\n"))
			case "STATUS":
				mu.RLock()
				snap := store.Clone()
				mu.RUnlock()
				if data, merr := json.Marshal(snap); merr == nil {
					_, _ = c.Write(append(data, '\n'))
				}
			case "STATS":
				mu.RLock()
				lu := lastUpdated
				deg := degraded
				le := lastErr
				mu.RUnlock()
				stats := DaemonStats{
					PID:         os.Getpid(),
					WatchedDirs: int(watchedDirs.Load()),
					Targets:     len(targets),
					Rescans:     rescans.Load(),
					Degraded:    deg,
					LastError:   le,
					LastUpdated: lu,
					IndexPath:   indexPath,
					SocketPath:  socketPath,
				}
				if data, merr := json.Marshal(stats); merr == nil {
					_, _ = c.Write(append(data, '\n'))
				}
			case "STOP":
				_, _ = c.Write([]byte("OK\n"))
				cancel()
			}
		}(conn)
	}

	wg.Wait()
	return readErr
}
