//go:build linux && (amd64 || arm64)

package cache

import (
	"os"
	"path/filepath"
	"runtime"
	"syscall"
	"testing"
)

func TestRegression_StatxDevIDMatchesStatDev(t *testing.T) {
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()

	dir := t.TempDir()
	p := filepath.Join(dir, "f.bin")
	if err := os.WriteFile(p, []byte("hello"), 0o644); err != nil {
		t.Fatal(err)
	}
	var st syscall.Stat_t
	if err := syscall.Stat(p, &st); err != nil {
		t.Fatal(err)
	}

	ring, ok := newStatxRing(8, false)
	if !ok {
		t.Skip("io_uring unavailable in this environment")
	}
	defer ring.close()

	fd, err := syscall.Open(dir, syscall.O_RDONLY|syscall.O_DIRECTORY|syscall.O_CLOEXEC, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = syscall.Close(fd) }()

	if !ring.enqueue(fd, 0, dir, []byte("f.bin"), false) {
		t.Fatal("enqueue failed")
	}
	var gotDev uint64
	var gotRes int32 = -1
	ring.flush(nil, func(_ int, res int32, sx *statxBuf, _ statxSlotMeta, _ []byte) {
		gotRes = res
		gotDev = sx.devID()
	})
	if gotRes != 0 {
		t.Fatalf("statx res = %d", gotRes)
	}
	if gotDev != uint64(st.Dev) {
		t.Fatalf("devID mismatch: statx=%#x stat_t=%#x", gotDev, uint64(st.Dev))
	}
}

func TestRegression_FlushReturnsUncompletedOnFatalError(t *testing.T) {
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()

	ring, ok := newStatxRing(4, false)
	if !ok {
		t.Skip("io_uring unavailable in this environment")
	}
	defer ring.close()

	dir := t.TempDir()
	fd, err := syscall.Open(dir, syscall.O_RDONLY|syscall.O_DIRECTORY|syscall.O_CLOEXEC, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = syscall.Close(fd) }()

	ring.enqueue(fd, 0, dir, []byte("a"), false)
	ring.enqueue(fd, 0, dir, []byte("b"), false)

	uncompleted := ring.flush(func(_, _, _, _ uint32) (int, syscall.Errno) {
		return 0, syscall.EPERM
	}, func(_ int, _ int32, _ *statxBuf, _ statxSlotMeta, _ []byte) {})
	if len(uncompleted) != 2 {
		t.Fatalf("expected 2 uncompleted slots on EPERM, got %v", uncompleted)
	}
}

func TestRegression_FlushExitsOnPersistentEAGAIN(t *testing.T) {
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()

	ring, ok := newStatxRing(4, false)
	if !ok {
		t.Skip("io_uring unavailable in this environment")
	}
	defer ring.close()

	dir := t.TempDir()
	fd, err := syscall.Open(dir, syscall.O_RDONLY|syscall.O_DIRECTORY|syscall.O_CLOEXEC, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = syscall.Close(fd) }()

	ring.enqueue(fd, 0, dir, []byte("a"), false)
	calls := 0
	uncompleted := ring.flush(func(_, _, _, _ uint32) (int, syscall.Errno) {
		calls++
		return 0, syscall.EAGAIN
	}, func(_ int, _ int32, _ *statxBuf, _ statxSlotMeta, _ []byte) {})
	if len(uncompleted) != 1 || calls > 16 {
		t.Fatalf("expected bounded exit on EAGAIN, uncompleted=%v calls=%d", uncompleted, calls)
	}
}

func TestRegression_FlushDoesNotDoubleCountPartialCompletion(t *testing.T) {
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()

	ring, ok := newStatxRing(4, false)
	if !ok {
		t.Skip("io_uring unavailable in this environment")
	}
	defer ring.close()

	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "a"), []byte("1"), 0o644); err != nil {
		t.Fatal(err)
	}
	fd, err := syscall.Open(dir, syscall.O_RDONLY|syscall.O_DIRECTORY|syscall.O_CLOEXEC, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = syscall.Close(fd) }()

	ring.enqueue(fd, 0, dir, []byte("a"), false)
	ring.enqueue(fd, 0, dir, []byte("b"), false)

	call := 0
	doneCount := 0
	uncompleted := ring.flush(func(ringFD, toSubmit, _, flags uint32) (int, syscall.Errno) {
		call++
		if call == 1 {
			// Submit slot 0 and reap it cleanly; fail on the second call before slot 1 completes.
			return ioUringEnter(ringFD, 1, 1, flags)
		}
		return 0, syscall.EPERM
	}, func(_ int, _ int32, _ *statxBuf, _ statxSlotMeta, _ []byte) {
		doneCount++
	})
	if doneCount != 1 || len(uncompleted) != 1 || uncompleted[0] != 1 {
		t.Fatalf("expected slot 0 done and only slot 1 uncompleted, doneCount=%d uncompleted=%v", doneCount, uncompleted)
	}
}
