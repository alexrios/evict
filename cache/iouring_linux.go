//go:build linux && (amd64 || arm64)

package cache

import (
	"runtime"
	"sync/atomic"
	"syscall"
	"time"
	"unsafe"
)

const (
	sysIOUringSetup = 425
	sysIOUringEnter = 426

	ioUringOpStatx = 21

	ioUringOffSQRing = 0
	ioUringOffCQRing = 0x8000000
	ioUringOffSQEs   = 0x10000000

	ioUringEnterGetEvents   = 1 << 0
	ioUringFeatSingleMmap   = 1 << 0
	ioUringSetupCoopTaskrun = 1 << 8
	ioUringSetupSingleIss   = 1 << 12

	statxType       = 0x0001
	statxNlink      = 0x0004
	statxAtime      = 0x0020
	statxMtime      = 0x0040
	statxIno        = 0x0100
	statxSize       = 0x0200
	statxDontSync   = 0x4000
	atSymlinkNoFlw  = 0x100
	statxBaseMask   = statxType | statxNlink | statxIno | statxSize
	statxFullMask   = statxBaseMask | statxAtime | statxMtime
	statxRingDepth  = 128
	statxNameMaxLen = 256
)

type ioUringSQRingOffsets struct {
	head        uint32
	tail        uint32
	ringMask    uint32
	ringEntries uint32
	flags       uint32
	dropped     uint32
	array       uint32
	resv1       uint32
	userAddr    uint64
}

type ioUringCQRingOffsets struct {
	head        uint32
	tail        uint32
	ringMask    uint32
	ringEntries uint32
	overflow    uint32
	cqes        uint32
	flags       uint32
	resv1       uint32
	userAddr    uint64
}

type ioUringParams struct {
	sqEntries    uint32
	cqEntries    uint32
	flags        uint32
	sqThreadCPU  uint32
	sqThreadIdle uint32
	features     uint32
	wqFD         uint32
	resv         [3]uint32
	sqOff        ioUringSQRingOffsets
	cqOff        ioUringCQRingOffsets
}

type ioUringSQE struct {
	opcode      uint8
	flags       uint8
	ioprio      uint16
	fd          int32
	off         uint64 // addr2: *statx
	addr        uint64 // *name
	len         uint32 // statx mask
	statxFlags  uint32
	userData    uint64
	bufIndex    uint16
	personality uint16
	spliceFDIn  int32
	addr3       uint64
	pad2        uint64
}

type ioUringCQE struct {
	userData uint64
	res      int32
	flags    uint32
}

type statxTimestamp struct {
	sec      int64
	nsec     uint32
	reserved int32
}

type statxBuf struct {
	mask           uint32
	blksize        uint32
	attributes     uint64
	nlink          uint32
	uid            uint32
	gid            uint32
	mode           uint16
	spare0         uint16
	ino            uint64
	size           uint64
	blocks         uint64
	attributesMask uint64
	atime          statxTimestamp
	btime          statxTimestamp
	ctime          statxTimestamp
	mtime          statxTimestamp
	rdevMajor      uint32
	rdevMinor      uint32
	devMajor       uint32
	devMinor       uint32
	mntID          uint64
	pad            [104]byte
}

func (sx *statxBuf) lastAccess() time.Time {
	atime := time.Unix(sx.atime.sec, int64(sx.atime.nsec))
	mtime := time.Unix(sx.mtime.sec, int64(sx.mtime.nsec))
	if atime.After(mtime) {
		return atime
	}
	return mtime
}

// devID encodes (devMajor, devMinor) using standard Linux makedev layout so it
// matches syscall.Stat_t.Dev bit-for-bit across mixed io_uring/fstatat workers.
func (sx *statxBuf) devID() uint64 {
	maj := uint64(sx.devMajor)
	min := uint64(sx.devMinor)
	return (min & 0xff) | ((maj & 0xfff) << 8) | ((min &^ 0xff) << 12) | ((maj &^ 0xfff) << 32)
}

type statxSlotMeta struct {
	rootIdx int
	dir     string
	nameLen int
	unknown bool
}

// statxRing is a per-worker pure-Go Linux io_uring ring specialized for batched
// IORING_OP_STATX operations. Zero CGO, zero external dependencies.
type statxRing struct {
	fd     int
	sqMem  []byte
	cqMem  []byte
	sqeMem []byte
	single bool

	sqHead  *uint32
	sqTail  *uint32
	sqMask  uint32
	sqArray *uint32
	sqes    *ioUringSQE

	cqHead *uint32
	cqTail *uint32
	cqMask uint32
	cqes   *ioUringCQE

	depth   int
	pending int
	mask    uint32

	statxs []statxBuf
	names  [][statxNameMaxLen]byte
	meta   []statxSlotMeta
	seen   []bool
}

func newStatxRing(depth int, collectFiles bool) (*statxRing, bool) {
	// Prefer COOP_TASKRUN | SINGLE_ISSUER (caller must LockOSThread) to eliminate
	// ring spinlocks and task-work IPIs; fall back to plain setup on older kernels.
	var p ioUringParams
	p.flags = ioUringSetupCoopTaskrun | ioUringSetupSingleIss
	r1, _, errno := syscall.Syscall(
		sysIOUringSetup,
		uintptr(depth),
		uintptr(unsafe.Pointer(&p)),
		0,
	)
	if errno != 0 {
		p = ioUringParams{}
		r1, _, errno = syscall.Syscall(
			sysIOUringSetup,
			uintptr(depth),
			uintptr(unsafe.Pointer(&p)),
			0,
		)
		if errno != 0 {
			return nil, false
		}
	}
	ringFD := int(r1)

	sqSize := int(p.sqOff.array) + int(p.sqEntries)*4
	cqSize := int(p.cqOff.cqes) + int(p.cqEntries)*int(unsafe.Sizeof(ioUringCQE{}))
	single := p.features&ioUringFeatSingleMmap != 0
	if single && cqSize > sqSize {
		sqSize = cqSize
	}

	sqMem, err := syscall.Mmap(ringFD, ioUringOffSQRing, sqSize, syscall.PROT_READ|syscall.PROT_WRITE, syscall.MAP_SHARED|syscall.MAP_POPULATE)
	if err != nil {
		_ = syscall.Close(ringFD)
		return nil, false
	}

	var cqMem []byte
	if single {
		cqMem = sqMem
	} else {
		cqMem, err = syscall.Mmap(ringFD, ioUringOffCQRing, cqSize, syscall.PROT_READ|syscall.PROT_WRITE, syscall.MAP_SHARED|syscall.MAP_POPULATE)
		if err != nil {
			_ = syscall.Munmap(sqMem)
			_ = syscall.Close(ringFD)
			return nil, false
		}
	}

	sqeSize := int(p.sqEntries) * int(unsafe.Sizeof(ioUringSQE{}))
	sqeMem, err := syscall.Mmap(ringFD, ioUringOffSQEs, sqeSize, syscall.PROT_READ|syscall.PROT_WRITE, syscall.MAP_SHARED|syscall.MAP_POPULATE)
	if err != nil {
		if !single {
			_ = syscall.Munmap(cqMem)
		}
		_ = syscall.Munmap(sqMem)
		_ = syscall.Close(ringFD)
		return nil, false
	}

	actualDepth := int(p.sqEntries)
	mask := uint32(statxBaseMask)
	if collectFiles {
		mask = statxFullMask
	}

	return &statxRing{
		fd:      ringFD,
		sqMem:   sqMem,
		cqMem:   cqMem,
		sqeMem:  sqeMem,
		single:  single,
		sqHead:  (*uint32)(unsafe.Pointer(&sqMem[p.sqOff.head])),
		sqTail:  (*uint32)(unsafe.Pointer(&sqMem[p.sqOff.tail])),
		sqMask:  *(*uint32)(unsafe.Pointer(&sqMem[p.sqOff.ringMask])),
		sqArray: (*uint32)(unsafe.Pointer(&sqMem[p.sqOff.array])),
		sqes:    (*ioUringSQE)(unsafe.Pointer(&sqeMem[0])),
		cqHead:  (*uint32)(unsafe.Pointer(&cqMem[p.cqOff.head])),
		cqTail:  (*uint32)(unsafe.Pointer(&cqMem[p.cqOff.tail])),
		cqMask:  *(*uint32)(unsafe.Pointer(&cqMem[p.cqOff.ringMask])),
		cqes:    (*ioUringCQE)(unsafe.Pointer(&cqMem[p.cqOff.cqes])),
		depth:   actualDepth,
		mask:    mask,
		statxs:  make([]statxBuf, actualDepth),
		names:   make([][statxNameMaxLen]byte, actualDepth),
		meta:    make([]statxSlotMeta, actualDepth),
		seen:    make([]bool, actualDepth),
	}, true
}

func (r *statxRing) close() {
	if r == nil {
		return
	}
	_ = syscall.Munmap(r.sqeMem)
	if !r.single {
		_ = syscall.Munmap(r.cqMem)
	}
	_ = syscall.Munmap(r.sqMem)
	_ = syscall.Close(r.fd)
	runtime.KeepAlive(r)
}

func (r *statxRing) enqueue(dirfd int, rootIdx int, dir string, nameBytes []byte, unknown bool) bool {
	if len(nameBytes) >= statxNameMaxLen {
		return false
	}
	slot := r.pending
	copy(r.names[slot][:len(nameBytes)], nameBytes)
	r.names[slot][len(nameBytes)] = 0
	r.meta[slot] = statxSlotMeta{
		rootIdx: rootIdx,
		dir:     dir,
		nameLen: len(nameBytes),
		unknown: unknown,
	}

	sqTail := atomic.LoadUint32(r.sqTail)
	sqIdx := sqTail & r.sqMask
	sqe := (*ioUringSQE)(unsafe.Add(unsafe.Pointer(r.sqes), uintptr(sqIdx)*unsafe.Sizeof(ioUringSQE{})))
	*sqe = ioUringSQE{
		opcode:     ioUringOpStatx,
		fd:         int32(dirfd),
		off:        uint64(uintptr(unsafe.Pointer(&r.statxs[slot]))),
		addr:       uint64(uintptr(unsafe.Pointer(&r.names[slot][0]))),
		len:        r.mask,
		statxFlags: atSymlinkNoFlw | statxDontSync,
		userData:   uint64(slot),
	}
	*(*uint32)(unsafe.Add(unsafe.Pointer(r.sqArray), uintptr(sqIdx)*4)) = sqIdx
	atomic.StoreUint32(r.sqTail, sqTail+1)
	r.pending++
	return true
}

func (r *statxRing) drainCQ(onDone func(slot int, res int32, sx *statxBuf, meta statxSlotMeta, name []byte), seen []bool) int {
	cqHead := atomic.LoadUint32(r.cqHead)
	cqTail := atomic.LoadUint32(r.cqTail)
	count := 0
	for cqHead != cqTail {
		cqe := (*ioUringCQE)(unsafe.Add(unsafe.Pointer(r.cqes), uintptr(cqHead&r.cqMask)*unsafe.Sizeof(ioUringCQE{})))
		slot := int(cqe.userData)
		if slot >= 0 && slot < len(r.meta) {
			if seen != nil {
				seen[slot] = true
			}
			meta := r.meta[slot]
			onDone(slot, cqe.res, &r.statxs[slot], meta, r.names[slot][:meta.nameLen])
		}
		cqHead++
		count++
	}
	atomic.StoreUint32(r.cqHead, cqHead)
	return count
}

// flush submits all queued SQEs and reaps their CQEs.
// If io_uring_enter fails with a persistent error (or repeated empty EAGAIN/EBUSY),
// it drains any completed CQEs and returns the slots that did not complete so the
// caller can close the ring before closing dirfd and fall back to fstatatBytes.
func (r *statxRing) flush(
	enterFn func(ringFD, toSubmit, minComplete, flags uint32) (int, syscall.Errno),
	onDone func(slot int, res int32, sx *statxBuf, meta statxSlotMeta, name []byte),
) (uncompleted []int) {
	if r.pending == 0 {
		return nil
	}
	if enterFn == nil {
		enterFn = ioUringEnter
	}
	toSubmit := r.pending
	clear(r.seen[:toSubmit])
	unsubmitted := toSubmit
	reaped := 0
	emptyRetries := 0
	const maxEmptyRetries = 8
	fatalErr := false

	for reaped < toSubmit {
		want := toSubmit - reaped
		n, errno := enterFn(uint32(r.fd), uint32(unsubmitted), uint32(want), ioUringEnterGetEvents)
		switch errno {
		case 0:
			unsubmitted = max(0, unsubmitted-n)
			emptyRetries = 0
		case syscall.EINTR:
			unsubmitted = int(atomic.LoadUint32(r.sqTail) - atomic.LoadUint32(r.sqHead))
		case syscall.EAGAIN, syscall.EBUSY:
			unsubmitted = int(atomic.LoadUint32(r.sqTail) - atomic.LoadUint32(r.sqHead))
			drained := r.drainCQ(onDone, r.seen)
			reaped += drained
			if drained == 0 {
				emptyRetries++
				if unsubmitted == 0 || emptyRetries >= maxEmptyRetries {
					fatalErr = true
					break
				}
			} else {
				emptyRetries = 0
			}
			continue
		default:
			fatalErr = true
		}

		reaped += r.drainCQ(onDone, r.seen)
		if fatalErr {
			break
		}
	}

	if fatalErr && reaped < toSubmit {
		for slot := range toSubmit {
			if !r.seen[slot] {
				uncompleted = append(uncompleted, slot)
			}
		}
	}
	r.pending = 0
	runtime.KeepAlive(r)
	return uncompleted
}

func ioUringEnter(ringFD, toSubmit, minComplete, flags uint32) (int, syscall.Errno) {
	r1, _, errno := syscall.Syscall6(
		sysIOUringEnter,
		uintptr(ringFD),
		uintptr(toSubmit),
		uintptr(minComplete),
		uintptr(flags),
		0, 0,
	)
	return int(r1), errno
}
