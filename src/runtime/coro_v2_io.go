// Copyright 2026 The Go Authors. All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

//go:build goexperiment.coro && (darwin || linux)

package runtime

import (
	"internal/runtime/atomic"
	"unsafe"
)

const (
	coroPollErrorTag       = ^uintptr(0) ^ (^uintptr(0) >> 1)
	coroWriteNoProgressTag = coroPollErrorTag >> 1
	coroMaxRW              = 1 << 30
	coroIOAnchorShards     = 8
	coroBlockingWorkersMax = 16
)

// coroIOState holds lazy per-task I/O, timer, or select state. Pure CPU and
// single-channel send/recv tasks never allocate a coroIOState.
type coroIOState struct {
	// Direct netpoll socket/pipe I/O fields.
	pd        *pollDesc
	fd        int32
	mode      int32 // 'r' or 'w'
	buf       []byte
	written   int
	nOut      *int
	statusOut *uintptr
	readyNext uintptr // lock-free uintptr Treiber stack link (zero write barrier!)

	// GC anchor links (keeps task alive while parked in non-GC pollDesc.rg/wg).
	anchorShard    uint8
	hasShard       bool
	anchored       bool
	deferredWaiter bool
	anchorPrev     *coroTask
	anchorNext     *coroTask

	// Channel comma-ok destination.
	chanOK *bool

	// Parked synchronous coroRunFrame owner *g (0 when unparked or already woken).
	rootOwner atomic.Uintptr

	// Native timer for coroSleep.
	sleepTimer *timer

	// Multi-case select scratch.
	selectCasesInline [8]scase
	selectLockInline  [8]uint16
	selectCases       []scase
	selectLockOrder   []uint16
	selectSGList      *sudog
	selectWinner      *sudog
	selectNSends      int
	selectCase        int
	selectOK          bool
	selectChosen      *int
	selectOKOut       *bool
}

func (task *coroTask) ensureIOState() *coroIOState {
	if task.ioState == nil {
		task.ioState = new(coroIOState)
	}
	return task.ioState
}

// Balanced sharded FIFO GC-anchor table so tasks parked in non-GC pollDesc.{rg,wg}
// remain reachable to the GC and can be directly polled with deterministic clockwork
// fairness: each coroIOState gets a permanent round-robin shard once (zero hash-bucket
// skew, zero shard-jump jitter, zero hot-path RR atomic), immediate unlink on claim
// halves lock traffic, and coprime stride (+3 mod 8) avoids probing an adjacent peer
// immediately after a write.
var coroIOAnchors [coroIOAnchorShards]struct {
	lock mutex
	head *coroTask
	tail *coroTask
	_    [64]byte
}

var coroIOAnchorRR atomic.Uint32
var coroIOAnchorScan atomic.Uint32

// Lock-free uintptr Treiber stack of tasks woken directly by native netpollunblock.
var coroNetpollReady atomic.Uintptr

func init() {
	for i := range coroIOAnchors {
		lockInit(&coroIOAnchors[i].lock, lockRankCoroSched)
	}
	lockInit(&coroBlockPool.lock, lockRankCoroSched)
}

func coroIOAnchor(task *coroTask, io *coroIOState) {
	if io.anchored {
		return
	}
	if !io.hasShard {
		io.anchorShard = uint8((coroIOAnchorRR.Add(1) - 1) & (coroIOAnchorShards - 1))
		io.hasShard = true
	}
	sh := &coroIOAnchors[io.anchorShard]
	lock(&sh.lock)
	// Append to tail (FIFO) so oldest waiters in this shard sit at sh.head.
	io.anchorPrev = sh.tail
	io.anchorNext = nil
	if sh.tail != nil && sh.tail.ioState != nil {
		sh.tail.ioState.anchorNext = task
	} else {
		sh.head = task
	}
	sh.tail = task
	io.anchored = true
	unlock(&sh.lock)
}

func coroIOUnanchor(task *coroTask, io *coroIOState) {
	if !io.anchored {
		return
	}
	sh := &coroIOAnchors[io.anchorShard]
	lock(&sh.lock)
	if io.anchored {
		if io.anchorPrev != nil {
			io.anchorPrev.ioState.anchorNext = io.anchorNext
		} else {
			sh.head = io.anchorNext
		}
		if io.anchorNext != nil && io.anchorNext.ioState != nil {
			io.anchorNext.ioState.anchorPrev = io.anchorPrev
		} else {
			sh.tail = io.anchorPrev
		}
		io.anchorPrev = nil
		io.anchorNext = nil
		io.anchored = false
	}
	unlock(&sh.lock)
}

// coroTryPollParkedIO claims one parked I/O task (other than exclude1/exclude2)
// from the balanced sharded FIFO anchor table, unlinking it immediately (task
// remains GC-reachable on this driver's Go stack through coroCompleteIO) so
// successful I/O needs zero unanchor lock trip.
func coroTryPollParkedIO(exclude1, exclude2 *coroTask) *coroTask {
	if !netpollAnyWaiters() {
		return nil
	}
	start := int(coroIOAnchorScan.Load()) & (coroIOAnchorShards - 1)
	scanned := 0
	for off := 0; off < coroIOAnchorShards; off++ {
		idx := (start + off*3) & (coroIOAnchorShards - 1)
		sh := &coroIOAnchors[idx]
		if atomic.Loadp(unsafe.Pointer(&sh.head)) == nil {
			continue
		}
		lock(&sh.lock)
		for task := sh.head; task != nil; {
			io := task.ioState
			next := io.anchorNext
			if scanned >= 16 {
				coroIOAnchorScan.Store(uint32((idx + 3) & (coroIOAnchorShards - 1)))
				unlock(&sh.lock)
				return nil
			}
			scanned++
			if task == exclude1 || task == exclude2 || io.pd == nil || io.mode == 'a' || task.state.Load() != coroStateParked {
				task = next
				continue
			}
			gpp := &io.pd.rg
			if io.mode == 'w' {
				gpp = &io.pd.wg
			}
			tag := uintptr(unsafe.Pointer(task)) | 1
			if !gpp.CompareAndSwap(tag, pdNil) {
				task = next
				continue
			}
			// Defer netpollAdjustWaiters(-1) until coroCompleteIO finishes so an
			// EAGAIN miss re-arms pd.{rg,wg} with zero global netpollWaiters atomics.
			io.deferredWaiter = true
			if !task.state.CompareAndSwap(coroStateParked, coroStateRunning) {
				throw("runtime: coroTryPollParkedIO invalid task state")
			}
			if raceenabled {
				raceacquire(unsafe.Pointer(task))
			}
			if io.anchorPrev != nil {
				io.anchorPrev.ioState.anchorNext = io.anchorNext
			} else {
				sh.head = io.anchorNext
			}
			if io.anchorNext != nil && io.anchorNext.ioState != nil {
				io.anchorNext.ioState.anchorPrev = io.anchorPrev
			} else {
				sh.tail = io.anchorPrev
			}
			io.anchorPrev = nil
			io.anchorNext = nil
			io.anchored = false
			coroIOAnchorScan.Store(uint32((idx + 3) & (coroIOAnchorShards - 1)))
			unlock(&sh.lock)
			return task
		}
		unlock(&sh.lock)
	}
	coroIOAnchorScan.Store(uint32((start + 3) & (coroIOAnchorShards - 1)))
	return nil
}

func coroNetpollHasReady() bool {
	return coroNetpollReady.Load() != 0
}

// coroNetpollWake is called directly from netpollunblock (//go:nowritebarrier!)
// when native epoll/kqueue marks a coroutine's pollDesc ready, closed, or timed out.
// It pushes the task onto the lock-free uintptr ready stack and returns an idle
// coroutine driver *g for immediate inclusion in netpoll's toRun gList.
//
//go:nowritebarrier
func coroNetpollWake(taskPtr uintptr) *g {
	task := (*coroTask)(unsafe.Pointer(taskPtr))
	io := task.ioState
	for {
		head := coroNetpollReady.Load()
		io.readyNext = head
		if coroNetpollReady.CompareAndSwap(head, taskPtr) {
			break
		}
	}
	if coroSched.activeDriver.Load()+coroSched.startingDriver.Load() >= gomaxprocs {
		return nil
	}
	return coroPopIdleDriver()
}

// coroDrainNetpollOne atomically detaches all pending netpoll completions via
// ABA-free Swap(0), reverses the Treiber stack into FIFO arrival order so early
// connections are never starved in batches, claims the first Parked task
// directly into Running, and fans out the rest via coroEnqueueBatch.
func coroDrainNetpollOne() *coroTask {
	raw := coroNetpollReady.Swap(0)
	if raw == 0 {
		return nil
	}
	// Reverse LIFO Treiber stack into FIFO order in-place (zero allocation).
	var head uintptr
	for cur := raw; cur != 0; {
		io := (*coroTask)(unsafe.Pointer(cur)).ioState
		next := io.readyNext
		io.readyNext = head
		head = cur
		cur = next
	}
	var first *coroTask
	var batchHead, batchTail *coroTask
	var batchN int32
	for cur := head; cur != 0; {
		task := (*coroTask)(unsafe.Pointer(cur))
		next := task.ioState.readyNext
		task.ioState.readyNext = 0
		cur = next
		for {
			s := task.state.Load()
			if s == coroStateParked {
				if first == nil {
					if task.state.CompareAndSwap(coroStateParked, coroStateRunning) {
						if raceenabled {
							raceacquire(unsafe.Pointer(task))
						}
						first = task
						break
					}
					continue
				}
				if task.state.CompareAndSwap(coroStateParked, coroStateRunnable) {
					if raceenabled {
						raceacquire(unsafe.Pointer(task))
					}
					task.next = nil
					if batchTail == nil {
						batchHead = task
					} else {
						batchTail.next = task
					}
					batchTail = task
					batchN++
					break
				}
				continue
			}
			if s == coroStateWaiting {
				if task.state.CompareAndSwap(coroStateWaiting, coroStateWaiting|coroFlagReadyPending) {
					break
				}
				continue
			}
			throw("runtime: invalid coroDrainNetpoll state")
		}
	}
	if batchHead != nil {
		coroEnqueueBatch(batchHead, batchTail, batchN)
	}
	return first
}

//go:nosplit
func coroRawReadNoSplit(fd int32, p unsafe.Pointer, n int32) int32 {
	for {
		r := read(fd, p, n)
		if r != -_EINTR {
			return r
		}
	}
}

//go:nosplit
func coroRawWriteNoSplit(fd int32, p unsafe.Pointer, n int32) int32 {
	for {
		r := write(uintptr(fd), p, n)
		if r != -_EINTR {
			return r
		}
	}
}

func coroRawRead(fd int32, buf []byte) int32 {
	if len(buf) == 0 {
		return 0
	}
	n := len(buf)
	if n > coroMaxRW {
		n = coroMaxRW
	}
	r := coroRawReadNoSplit(fd, unsafe.Pointer(&buf[0]), int32(n))
	KeepAlive(buf)
	return r
}

func coroRawWrite(fd int32, buf []byte) int32 {
	var p unsafe.Pointer
	n := len(buf)
	if n > coroMaxRW {
		n = coroMaxRW
	}
	if n > 0 {
		p = unsafe.Pointer(&buf[0])
	}
	r := coroRawWriteNoSplit(fd, p, int32(n))
	KeepAlive(buf)
	return r
}

func coroPrepareRecycleIO(task *coroTask) {
	io := task.ioState
	if io == nil {
		return
	}
	if io.anchored {
		coroIOUnanchor(task, io)
	}
	if io.selectCases == nil && io.chanOK == nil && io.sleepTimer == nil {
		io.pd = nil
		io.buf = nil
		io.nOut = nil
		io.statusOut = nil
		io.readyNext = 0
		io.written = 0
		io.deferredWaiter = false
		io.rootOwner.Store(0)
		return
	}
	*io = coroIOState{}
}

// coroArmNetpoll installs task|1 into pd.rg or pd.wg. Returns (parked, pollErr).
func coroArmNetpoll(task *coroTask, io *coroIOState) (bool, int) {
	pd := io.pd
	mode := io.mode
	gpp := &pd.rg
	if mode == 'w' {
		gpp = &pd.wg
	}
	if gpp.Load() == pdReady && gpp.CompareAndSwap(pdReady, pdNil) {
		return false, pollNoError
	}
	coroIOAnchor(task, io)
	task.flags |= coroFlagIOPending
	task.state.Store(coroStateWaiting)
	if raceenabled {
		racereleasemerge(unsafe.Pointer(task))
	}
	tag := uintptr(unsafe.Pointer(task)) | 1
	for {
		v := gpp.Load()
		if v == pdReady {
			if gpp.CompareAndSwap(pdReady, pdNil) {
				// Edge arrived concurrently; unanchor and retry syscall immediately.
				coroIOUnanchor(task, io)
				task.flags &^= coroFlagIOPending
				task.state.Store(coroStateRunning)
				return false, pollNoError
			}
			continue
		}
		if v == pdNil {
			if gpp.CompareAndSwap(pdNil, tag) {
				if io.deferredWaiter {
					io.deferredWaiter = false
				} else {
					netpollAdjustWaiters(1)
				}
				break
			}
			continue
		}
		throw("runtime: double wait on pollDesc")
	}
	checkMode := mode
	if checkMode == 'a' {
		checkMode = 'r'
	}
	if errCode := netpollcheckerr(pd, checkMode); errCode != pollNoError {
		if gpp.CompareAndSwap(tag, pdNil) {
			netpollAdjustWaiters(-1)
			coroIOUnanchor(task, io)
			task.flags &^= coroFlagIOPending
			task.state.Store(coroStateRunning)
			return false, errCode
		}
		// netpollunblock already claimed tag and pushed task to coroNetpollReady.
	}
	return true, pollNoError
}

// coroCompleteIO runs on the driver exclusively owning task after netpoll wake.
// Returns true if EAGAIN required re-arming and parking again.
func coroCompleteIO(task *coroTask) bool {
	io := task.ioState
	pd := io.pd
	mode := io.mode
	if mode == 'a' {
		// Wait-only readiness (used by CoroAcceptStep): consume pdReady and unanchor.
		pd.rg.CompareAndSwap(pdReady, pdNil)
		coroIOUnanchor(task, io)
		task.flags &^= coroFlagIOPending
		return false
	}
	for {
		if errCode := netpollcheckerr(pd, mode); errCode != pollNoError {
			if mode == 'w' {
				*io.nOut = io.written
			} else {
				*io.nOut = 0
			}
			*io.statusOut = coroPollErrorTag | uintptr(errCode)
			if io.deferredWaiter {
				io.deferredWaiter = false
				netpollAdjustWaiters(-1)
			}
			coroIOUnanchor(task, io)
			task.flags &^= coroFlagIOPending
			io.buf = nil
			return false
		}
		if mode == 'r' {
			r := coroRawRead(io.fd, io.buf)
			if r == -_EAGAIN {
				parked, errCode := coroArmNetpoll(task, io)
				if errCode != pollNoError {
					*io.nOut = 0
					*io.statusOut = coroPollErrorTag | uintptr(errCode)
					if io.deferredWaiter {
						io.deferredWaiter = false
						netpollAdjustWaiters(-1)
					}
					io.buf = nil
					return false
				}
				if parked {
					return true
				}
				continue
			}
			if r < 0 {
				*io.nOut = -1
				*io.statusOut = uintptr(-r)
			} else {
				*io.nOut = int(r)
				*io.statusOut = 0
			}
			if io.deferredWaiter {
				io.deferredWaiter = false
				netpollAdjustWaiters(-1)
			}
			coroIOUnanchor(task, io)
			task.flags &^= coroFlagIOPending
			io.buf = nil
			return false
		}
		// Stream write loop.
		for {
			r := coroRawWrite(io.fd, io.buf[io.written:])
			if r == -_EAGAIN {
				parked, errCode := coroArmNetpoll(task, io)
				if errCode != pollNoError {
					*io.nOut = io.written
					*io.statusOut = coroPollErrorTag | uintptr(errCode)
					if io.deferredWaiter {
						io.deferredWaiter = false
						netpollAdjustWaiters(-1)
					}
					io.buf = nil
					return false
				}
				if parked {
					return true
				}
				break // retry immediately
			}
			if r < 0 {
				*io.nOut = io.written
				*io.statusOut = uintptr(-r)
				if io.deferredWaiter {
					io.deferredWaiter = false
					netpollAdjustWaiters(-1)
				}
				coroIOUnanchor(task, io)
				task.flags &^= coroFlagIOPending
				io.buf = nil
				return false
			}
			io.written += int(r)
			if io.written >= len(io.buf) {
				*io.nOut = io.written
				*io.statusOut = 0
				if io.deferredWaiter {
					io.deferredWaiter = false
					netpollAdjustWaiters(-1)
				}
				coroIOUnanchor(task, io)
				task.flags &^= coroFlagIOPending
				io.buf = nil
				return false
			}
			if r == 0 {
				*io.nOut = io.written
				*io.statusOut = coroWriteNoProgressTag
				if io.deferredWaiter {
					io.deferredWaiter = false
					netpollAdjustWaiters(-1)
				}
				coroIOUnanchor(task, io)
				task.flags &^= coroFlagIOPending
				io.buf = nil
				return false
			}
		}
	}
}

//go:linkname poll_runtime_coroWaitRead internal/poll.runtime_coroWaitRead
func poll_runtime_coroWaitRead(ctx unsafe.Pointer, pdPtr uintptr) (bool, int) {
	task := (*coroTask)(ctx)
	pd := (*pollDesc)(unsafe.Pointer(pdPtr))
	if errCode := netpollcheckerr(pd, 'r'); errCode != pollNoError {
		return false, errCode
	}
	io := task.ensureIOState()
	io.pd = pd
	io.mode = 'a'
	io.buf = nil
	io.nOut = nil
	io.statusOut = nil
	return coroArmNetpoll(task, io)
}

//go:linkname poll_runtime_coroSocketRead internal/poll.runtime_coroSocketRead
func poll_runtime_coroSocketRead(ctx unsafe.Pointer, pdPtr uintptr, fd int, p []byte, n *int, status *uintptr) bool {
	task := (*coroTask)(ctx)
	pd := (*pollDesc)(unsafe.Pointer(pdPtr))
	if errCode := netpollcheckerr(pd, 'r'); errCode != pollNoError {
		*n = 0
		*status = coroPollErrorTag | uintptr(errCode)
		return false
	}
	for {
		r := coroRawRead(int32(fd), p)
		if r != -_EAGAIN {
			if r < 0 {
				*n = -1
				*status = uintptr(-r)
			} else {
				*n = int(r)
				*status = 0
			}
			return false
		}
		io := task.ensureIOState()
		io.pd = pd
		io.fd = int32(fd)
		io.mode = 'r'
		io.buf = p
		io.nOut = n
		io.statusOut = status
		parked, errCode := coroArmNetpoll(task, io)
		if errCode != pollNoError {
			*n = 0
			*status = coroPollErrorTag | uintptr(errCode)
			io.buf = nil
			return false
		}
		if parked {
			return true
		}
	}
}

//go:linkname poll_runtime_coroSocketWrite internal/poll.runtime_coroSocketWrite
func poll_runtime_coroSocketWrite(ctx unsafe.Pointer, pdPtr uintptr, fd int, p []byte, n *int, status *uintptr) bool {
	task := (*coroTask)(ctx)
	pd := (*pollDesc)(unsafe.Pointer(pdPtr))
	if errCode := netpollcheckerr(pd, 'w'); errCode != pollNoError {
		*n = 0
		*status = coroPollErrorTag | uintptr(errCode)
		return false
	}
	written := 0
	for {
		r := coroRawWrite(int32(fd), p[written:])
		if r == -_EAGAIN {
			io := task.ensureIOState()
			io.pd = pd
			io.fd = int32(fd)
			io.mode = 'w'
			io.buf = p
			io.written = written
			io.nOut = n
			io.statusOut = status
			parked, errCode := coroArmNetpoll(task, io)
			if errCode != pollNoError {
				*n = written
				*status = coroPollErrorTag | uintptr(errCode)
				io.buf = nil
				return false
			}
			if parked {
				return true
			}
			continue
		}
		if r < 0 {
			*n = written
			*status = uintptr(-r)
			return false
		}
		written += int(r)
		if written >= len(p) {
			*n = written
			*status = 0
			return false
		}
		if r == 0 {
			*n = written
			*status = coroWriteNoProgressTag
			return false
		}
	}
}

// Blocking file I/O & fallback worker pool (used only for non-pollable files
// or contended FD locks).
type coroBlockJob struct {
	next *coroBlockJob
	task *coroTask
	fn   func()
}

var coroBlockPool struct {
	lock    mutex
	head    *coroBlockJob
	tail    *coroBlockJob
	workers int32
	wake    chan struct{}
}

func coroEnqueueBlockJob(task *coroTask, fn func()) {
	job := &coroBlockJob{task: task, fn: fn}
	task.state.Store(coroStateWaiting)
	if raceenabled {
		racereleasemerge(unsafe.Pointer(task))
	}
	lock(&coroBlockPool.lock)
	if coroBlockPool.wake == nil {
		unlock(&coroBlockPool.lock)
		ch := make(chan struct{}, coroBlockingWorkersMax)
		lock(&coroBlockPool.lock)
		if coroBlockPool.wake == nil {
			coroBlockPool.wake = ch
		}
	}
	if coroBlockPool.tail == nil {
		coroBlockPool.head = job
	} else {
		coroBlockPool.tail.next = job
	}
	coroBlockPool.tail = job
	spawn := coroBlockPool.workers < coroBlockingWorkersMax
	if spawn {
		coroBlockPool.workers++
	}
	wake := coroBlockPool.wake
	unlock(&coroBlockPool.lock)
	if spawn {
		go coroBlockWorkerLoop(wake)
	}
	select {
	case wake <- struct{}{}:
	default:
	}
}

func coroBlockWorkerLoop(wake chan struct{}) {
	for {
		lock(&coroBlockPool.lock)
		job := coroBlockPool.head
		if job != nil {
			coroBlockPool.head = job.next
			if coroBlockPool.head == nil {
				coroBlockPool.tail = nil
			}
		}
		unlock(&coroBlockPool.lock)
		if job == nil {
			<-wake
			continue
		}
		if raceenabled {
			raceacquire(unsafe.Pointer(job.task))
		}
		job.fn()
		if raceenabled {
			racereleasemerge(unsafe.Pointer(job.task))
		}
		coroReady(job.task)
	}
}

//go:linkname poll_runtime_coroFileRead internal/poll.runtime_coroFileRead
func poll_runtime_coroFileRead(ctx unsafe.Pointer, fd int, p []byte) (int, uintptr) {
	if len(p) == 0 {
		return 0, 0
	}
	n := len(p)
	if n > coroMaxRW {
		n = coroMaxRW
	}
	ptr := unsafe.Pointer(&p[0])
	// Ordinary blocking syscall on caller G (nosplit between entersyscall/exitsyscall).
	entersyscall()
	r := coroRawReadNoSplit(int32(fd), ptr, int32(n))
	exitsyscall()
	KeepAlive(p)
	if r < 0 {
		return -1, uintptr(-r)
	}
	return int(r), 0
}

//go:linkname poll_runtime_coroFileWrite internal/poll.runtime_coroFileWrite
func poll_runtime_coroFileWrite(ctx unsafe.Pointer, fd int, p []byte) (int, uintptr) {
	written := 0
	for {
		rem := p[written:]
		var ptr unsafe.Pointer
		n := len(rem)
		if n > coroMaxRW {
			n = coroMaxRW
		}
		if n > 0 {
			ptr = unsafe.Pointer(&rem[0])
		}
		entersyscall()
		r := coroRawWriteNoSplit(int32(fd), ptr, int32(n))
		exitsyscall()
		KeepAlive(p)
		if r < 0 {
			return written, uintptr(-r)
		}
		written += int(r)
		if written >= len(p) {
			return written, 0
		}
		if r == 0 {
			return written, coroWriteNoProgressTag
		}
	}
}

//go:linkname poll_runtime_coroCallRead internal/poll.runtime_coroCallRead
func poll_runtime_coroCallRead(ctx unsafe.Pointer, call func()) {
	task := (*coroTask)(ctx)
	coroEnqueueBlockJob(task, call)
}

// coroSleep suspends the current coroutine for ns nanoseconds using Go's native timer.
func coroSleep(ctx unsafe.Pointer, ns int64) bool {
	if ns <= 0 {
		return false
	}
	task := (*coroTask)(ctx)
	when := nanotime() + ns
	if when < 0 {
		when = maxWhen
	}
	io := task.ensureIOState()
	t := io.sleepTimer
	if t == nil {
		t = new(timer)
		io.sleepTimer = t
	}
	task.state.Store(coroStateWaiting)
	if raceenabled {
		racereleasemerge(unsafe.Pointer(task))
	}
	t.init(coroTimerWake, task)
	t.modify(when, 0, coroTimerWake, task, 0)
	return true
}

func coroTimerWake(arg any, seq uintptr, delay int64) {
	task := arg.(*coroTask)
	coroReady(task)
}

func coroGC(ctx unsafe.Pointer) {
	GC()
}
