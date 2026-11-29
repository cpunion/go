// Copyright 2026 The Go Authors. All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package coro_test

import (
	"context"
	"internal/testenv"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

const e2eProgram = `package main

import (
	"fmt"
	"io"
	"net"
	"os"
	"runtime"
	"sync"
	"sync/atomic"
	"time"
)

// Regression for a discarded outer call whose argument suspends.
//go:noinline
func addValue(dst *int, v int) int {
	*dst += v
	return *dst
}

func testDiscardedCall() {
	ch := make(chan int, 1)
	ch <- 7
	total := 2
	_ = addValue(&total, <-ch)
	if total != 9 {
		panic("discarded call lost its side effect")
	}
}

type directReceiver struct{ value *int }

func (r directReceiver) SendValue(out chan<- int) {
	runtime.Gosched()
	out <- *r.value
}

//go:noinline
func sendViaInterface(r interface{ SendValue(chan<- int) }, out chan<- int) {
	r.SendValue(out)
	go r.SendValue(out)
}

func testDirectReceiver() {
	v := 37
	r := directReceiver{&v}
	out := make(chan int, 4)
	sendViaInterface(r, out)
	sendViaInterface(&r, out)
	for i := 0; i < 4; i++ {
		if <-out != v {
			panic("incorrect interface receiver")
		}
	}
}

func testInlinedAtomicLoad() {
	var slot atomic.Value
	slot.Store(42)
	runtime.Gosched()
	if got := slot.Load(); got != 42 {
		panic(fmt.Sprintf("atomic.Value.Load() = %v, want 42", got))
	}
}

func makeReader(value int) func() int {
	runtime.Gosched()
	return func() int {
		runtime.Gosched()
		return value
	}
}

func testClosureAfterReturn() {
	first, second := makeReader(11), makeReader(22)
	runtime.GC()
	if first() != 11 || second() != 22 {
		panic("closure captured a recycled frame")
	}
}

// 1. Channels, close, comma-ok, range over chan
func testChannels() {
	ch := make(chan int)
	go func() {
		for i := 1; i <= 10; i++ {
			runtime.Gosched()
			ch <- i
		}
		close(ch)
	}()
	sum := 0
	for v := range ch {
		sum += v
	}
	if sum != 55 {
		panic(fmt.Sprintf("range chan sum=%d want 55", sum))
	}
	v, ok := <-ch
	if v != 0 || ok {
		panic(fmt.Sprintf("closed chan got (%d, %v)", v, ok))
	}
}

// 2. Multi-case select with sends, recvs, nil chan, default, closed chan
func testSelect() {
	c1 := make(chan int, 1)
	c2 := make(chan int)
	var nilCh chan int
	gotDefault := false
	select {
	case <-nilCh:
		panic("nil chan selected")
	case <-c2:
		panic("empty c2 selected")
	default:
		gotDefault = true
	}
	if !gotDefault {
		panic("default not taken")
	}

	go func() {
		time.Sleep(2 * time.Millisecond)
		c2 <- 99
	}()
	var got int
	var ok bool
	select {
	case <-nilCh:
		panic("nil chan selected")
	case got, ok = <-c2:
	}
	if got != 99 || !ok {
		panic(fmt.Sprintf("select recv got (%d, %v)", got, ok))
	}

	// Select send
	select {
	case c1 <- 42:
	case nilCh <- 1:
		panic("nil send selected")
	}
	if x := <-c1; x != 42 {
		panic(fmt.Sprintf("select send got %d", x))
	}
}

// 3. Real os.Pipe and net.TCPConn I/O across suspension points
func pipeReadFull(f *os.File, b []byte) error {
	for off := 0; off < len(b); {
		n, err := f.Read(b[off:])
		off += n
		if err != nil {
			return err
		}
		if n == 0 {
			return io.ErrNoProgress
		}
	}
	return nil
}

func pipeWriteFull(f *os.File, b []byte) error {
	for off := 0; off < len(b); {
		n, err := f.Write(b[off:])
		off += n
		if err != nil {
			return err
		}
		if n == 0 {
			return io.ErrShortWrite
		}
	}
	return nil
}

func runPipeEcho(r1, w1, r2, w2 *os.File) error {
	done := make(chan error, 2)
	go func() {
		var buf [64]byte
		for i := 0; i < 8; i++ {
			if err := pipeReadFull(r1, buf[:]); err != nil {
				done <- err
				return
			}
			buf[0] ^= 0x55
			if err := pipeWriteFull(w2, buf[:]); err != nil {
				done <- err
				return
			}
		}
		done <- nil
	}()
	go func() {
		var sbuf, rbuf [64]byte
		for i := 0; i < 8; i++ {
			sbuf[0] = byte(i + 1)
			if err := pipeWriteFull(w1, sbuf[:]); err != nil {
				done <- err
				return
			}
			if err := pipeReadFull(r2, rbuf[:]); err != nil {
				done <- err
				return
			}
			if rbuf[0] != sbuf[0]^0x55 {
				done <- io.ErrUnexpectedEOF
				return
			}
		}
		done <- nil
	}()
	if err := <-done; err != nil {
		return err
	}
	return <-done
}

func tcpReadFull(c *net.TCPConn, b []byte) error {
	for off := 0; off < len(b); {
		n, err := c.Read(b[off:])
		off += n
		if err != nil {
			return err
		}
		if n == 0 {
			return io.ErrNoProgress
		}
	}
	return nil
}

func tcpWriteFull(c *net.TCPConn, b []byte) error {
	for off := 0; off < len(b); {
		n, err := c.Write(b[off:])
		off += n
		if err != nil {
			return err
		}
		if n == 0 {
			return io.ErrShortWrite
		}
	}
	return nil
}

func runTCPEcho(c, s *net.TCPConn) error {
	done := make(chan error, 2)
	go func() {
		var buf [64]byte
		for i := 0; i < 8; i++ {
			if err := tcpReadFull(s, buf[:]); err != nil {
				done <- err
				return
			}
			buf[0] ^= 0xaa
			if err := tcpWriteFull(s, buf[:]); err != nil {
				done <- err
				return
			}
		}
		done <- nil
	}()
	go func() {
		var sbuf, rbuf [64]byte
		for i := 0; i < 8; i++ {
			sbuf[0] = byte(i + 7)
			if err := tcpWriteFull(c, sbuf[:]); err != nil {
				done <- err
				return
			}
			if err := tcpReadFull(c, rbuf[:]); err != nil {
				done <- err
				return
			}
			if rbuf[0] != sbuf[0]^0xaa {
				done <- io.ErrUnexpectedEOF
				return
			}
		}
		done <- nil
	}()
	if err := <-done; err != nil {
		return err
	}
	return <-done
}

// 4. Open interface & dynamic func value dispatch + opaque fallback
type workerIface interface {
	Work(x int, out chan int)
}

type addWorker struct{ base int }

func (w *addWorker) Work(x int, out chan int) {
	runtime.Gosched()
	out <- w.base + x
}

type mulWorker struct{ factor int }

func (w *mulWorker) Work(x int, out chan int) {
	runtime.Gosched()
	out <- w.factor * x
}

func dynTopFunc(x int, out chan int) {
	runtime.Gosched()
	out <- x * 10
}

func plainTopFunc(x int, out chan int) {
	// Does not suspend directly if we only do atomic? Wait: sending on ch suspends!
	// Use atomic for a truly plain unlowered function tested via coroSpawnOpaque.
	_ = x
	_ = out
}

func testDynamicDispatch() {
	out := make(chan int, 8)
	ws := []workerIface{&addWorker{base: 100}, &mulWorker{factor: 3}}
	for i, w := range ws {
		go w.Work(i+2, out)
	}
	fn := dynTopFunc
	go fn(5, out)

	var plainDone atomic.Int32
	plainFn := func(v int32) { plainDone.Add(v) }
	go plainFn(7)

	sum := 0
	for i := 0; i < 3; i++ {
		sum += <-out
	}
	// (100+2) + (3*3) + (5*10) = 102 + 9 + 50 = 161
	if sum != 161 {
		panic(fmt.Sprintf("dynamic dispatch sum=%d want 161", sum))
	}
	for plainDone.Load() != 7 {
		runtime.Gosched()
	}
}

// 5. Structured await, multi-return, recursion, closures (by-val & by-ref)
func fibCoro(n int) (int, int) {
	runtime.Gosched()
	if n <= 1 {
		return n, 1
	}
	a, ca := fibCoro(n - 1)
	b, cb := fibCoro(n - 2)
	return a + b, ca + cb + 1
}

func testClosuresAndRecursion() {
	val, calls := fibCoro(7)
	if val != 13 || calls != 41 {
		panic(fmt.Sprintf("fibCoro(7)=(%d,%d) want (13,41)", val, calls))
	}
	// Mutated by-ref capture + loopvar capture
	ch := make(chan int, 10)
	for i := 0; i < 10; i++ {
		go func() {
			runtime.Gosched()
			ch <- i
		}()
	}
	sum := 0
	for i := 0; i < 10; i++ {
		sum += <-ch
	}
	if sum != 45 {
		panic(fmt.Sprintf("loopvar capture sum=%d want 45", sum))
	}
}

// 6. Control flow across suspension: range (slice, int, string, map), switch, fallthrough, type switch, &&/||, goto
func yieldTrue(cnt *int) bool {
	*cnt++
	runtime.Gosched()
	return true
}

func yieldFalse(cnt *int) bool {
	*cnt++
	runtime.Gosched()
	return false
}

func testControlFlow() {
	// Range over slice, int, string (UTF-8), map (with delete during iteration)
	sl := []int{10, 20, 30}
	sSum := 0
	for i, v := range sl {
		runtime.Gosched()
		sSum += i*100 + v
	}
	if sSum != 360 {
		panic(fmt.Sprintf("slice range %d", sSum))
	}

	iSum := 0
	for i := range 5 {
		runtime.Gosched()
		iSum += i
	}
	if iSum != 10 {
		panic(fmt.Sprintf("int range %d", iSum))
	}

	runes := 0
	for _, r := range "a世b" {
		runtime.Gosched()
		runes += int(r)
	}
	if runes != int('a')+int('世')+int('b') {
		panic(fmt.Sprintf("string range %d", runes))
	}

	m := map[string]int{"a": 1, "b": 2, "c": 3}
	mSum := 0
	for k, v := range m {
		runtime.Gosched()
		mSum += v
		if k == "b" {
			delete(m, "b")
		}
	}
	if mSum != 6 || len(m) != 2 {
		panic(fmt.Sprintf("map range sum=%d len=%d", mSum, len(m)))
	}

	// Switch with fallthrough & labeled break
	swAcc := 0
outer:
	for k := 0; k < 3; k++ {
		switch k {
		case 0:
			runtime.Gosched()
			swAcc += 1
			fallthrough
		case 1:
			runtime.Gosched()
			swAcc += 10
		default:
			break outer
		}
	}
	if swAcc != 21 {
		panic(fmt.Sprintf("switch acc=%d want 21", swAcc))
	}

	// Type switch across suspension
	var items = []any{int(5), "ok", nil}
	tsAcc := 0
	for _, it := range items {
		switch v := it.(type) {
		case int:
			runtime.Gosched()
			tsAcc += v
		case string:
			runtime.Gosched()
			tsAcc += len(v)
		case nil:
			runtime.Gosched()
			tsAcc += 100
		}
	}
	if tsAcc != 107 {
		panic(fmt.Sprintf("type switch %d", tsAcc))
	}

	// Short-circuit && and ||
	cnt := 0
	if yieldFalse(&cnt) && yieldTrue(&cnt) {
		panic("short-circuit && failed")
	}
	if cnt != 1 {
		panic(fmt.Sprintf("&& evaluated rhs: cnt=%d", cnt))
	}
	if !(yieldTrue(&cnt) || yieldFalse(&cnt)) {
		panic("short-circuit || failed")
	}
	if cnt != 2 {
		panic(fmt.Sprintf("|| evaluated rhs: cnt=%d", cnt))
	}

	// Goto across suspension
	gStep := 0
	goto mid
end:
	if gStep != 2 {
		panic("goto failed")
	}
	return
mid:
	runtime.Gosched()
	gStep = 2
	goto end
}

// 7. Defer (LIFO, arg eval order, named return mutation, suspending defer), Panic (explicit + runtime + cross-await), Recover, Goexit
func deferNamedRet() (res int) {
	x := 10
	defer func(snap int) {
		res += snap
	}(x)
	x = 20
	defer func() {
		res += x
	}()
	runtime.Gosched()
	res = 1
	return
}

func panicChild() {
	runtime.Gosched()
	panic("child-boom")
}

func recoverCrossAwait() (got any) {
	defer func() {
		got = recover()
	}()
	panicChild()
	return "unreachable"
}

func recoverRuntimePanic() (got any) {
	defer func() {
		got = recover()
	}()
	runtime.Gosched()
	s := []int{1, 2}
	_ = s[5]
	return nil
}

func suspendingDeferRecover(out chan any) {
	defer func() {
		r := recover()
		runtime.Gosched()
		out <- r
	}()
	runtime.Gosched()
	panic("susp-defer")
}

func testDeferPanicRecoverGoexit() {
	if got := deferNamedRet(); got != 31 {
		panic(fmt.Sprintf("deferNamedRet=%d want 31", got))
	}
	if got := recoverCrossAwait(); got != "child-boom" {
		panic(fmt.Sprintf("recoverCrossAwait=%v", got))
	}
	if got := recoverRuntimePanic(); got == nil {
		panic("recoverRuntimePanic missed slice bounds panic")
	}
	ch := make(chan any, 1)
	suspendingDeferRecover(ch)
	if got := <-ch; got != "susp-defer" {
		panic(fmt.Sprintf("suspendingDeferRecover=%v", got))
	}

	// runtime.Goexit runs defers without crashing
	goexitDone := make(chan string, 1)
	go func() {
		defer func() {
			goexitDone <- "clean-goexit"
		}()
		runtime.Gosched()
		runtime.Goexit()
		goexitDone <- "unreachable"
	}()
	if got := <-goexitDone; got != "clean-goexit" {
		panic(fmt.Sprintf("goexit=%q", got))
	}
}

// Regression for escaping interior addresses (&local, arr[:]) and by-ref go captures
// across suspension points: recycled frames must never clobber escaped pointers.
//go:noinline
func returnEscapingPtr(v int) *int {
	x := v
	runtime.Gosched()
	return &x
}

//go:noinline
func returnEscapingArrSlice(v byte) []byte {
	var arr [16]byte
	arr[0] = v
	runtime.Gosched()
	arr[15] = v ^ 0x5a
	return arr[:]
}

//go:noinline
func spawnByRefAfterReturn(v int, gate chan struct{}, out chan int) {
	x := v
	runtime.Gosched()
	go func() {
		<-gate
		out <- x
	}()
}

// Regression for suspending defer capturing named return (PPARAMOUT),
// short-decl reassignment (n, err := ...), and sibling-closure mutations.
//go:noinline
func namedReturnSuspendingDefer(fail bool, observed *error) (_ int, err error) {
	defer func() {
		runtime.Gosched()
		*observed = err
	}()
	runtime.Gosched()
	if fail {
		return 0, fmt.Errorf("named-ret-err")
	}
	return 7, nil
}

//go:noinline
func shortDeclReassignDefer(observed *error) error {
	var err error
	defer func() {
		runtime.Gosched()
		*observed = err
	}()
	n, err := func() (int, error) {
		runtime.Gosched()
		return 1, fmt.Errorf("short-decl-err")
	}()
	_ = n
	return err
}

func testNamedReturnAndReassignDeferCapture() {
	var obs1 error
	_, err1 := namedReturnSuspendingDefer(true, &obs1)
	if err1 == nil || obs1 == nil || obs1.Error() != "named-ret-err" {
		panic(fmt.Sprintf("namedReturnSuspendingDefer: err=%v obs=%v", err1, obs1))
	}
	var obs2 error
	err2 := shortDeclReassignDefer(&obs2)
	if err2 == nil || obs2 == nil || obs2.Error() != "short-decl-err" {
		panic(fmt.Sprintf("shortDeclReassignDefer: err=%v obs=%v", err2, obs2))
	}
}

func testEscapingFrameAddrs() {
	testNamedReturnAndReassignDeferCapture()
	ptrs := make([]*int, 64)
	slices := make([][]byte, 64)
	for i := range ptrs {
		ptrs[i] = returnEscapingPtr(1000 + i)
		slices[i] = returnEscapingArrSlice(byte(i + 1))
	}
	for i, p := range ptrs {
		if *p != 1000+i {
			panic(fmt.Sprintf("returnEscapingPtr[%d]=%d want %d", i, *p, 1000+i))
		}
		b := slices[i]
		if b[0] != byte(i+1) || b[15] != byte(i+1)^0x5a {
			panic(fmt.Sprintf("returnEscapingArrSlice[%d]=%x,%x", i, b[0], b[15]))
		}
	}

	gate := make(chan struct{})
	out := make(chan int, 32)
	for i := 0; i < 32; i++ {
		spawnByRefAfterReturn(2000+i, gate, out)
	}
	close(gate)
	sum := 0
	for i := 0; i < 32; i++ {
		sum += <-out
	}
	want := 32*2000 + 31*32/2
	if sum != want {
		panic(fmt.Sprintf("spawnByRefAfterReturn sum=%d want %d", sum, want))
	}
}

// Unlowered helper (sync.Once.Do disqualifies lowering) that blocks in ordinary gopark.
//go:noinline
func ordinaryBlockOnChan(gate <-chan struct{}) {
	var once sync.Once
	once.Do(func() {
		<-gate
	})
}

// Regression for ordinary gopark driver handoff and >128 slot-pooled idleDrivers overflow.
func testOrdinaryBlockingHandoff() {
	const blockers = 144 // exceeds coroMaxWorkers (128)
	gate := make(chan struct{})
	doneBlock := make(chan struct{}, blockers)
	for i := 0; i < blockers; i++ {
		go func() {
			runtime.Gosched()
			ordinaryBlockOnChan(gate)
			doneBlock <- struct{}{}
		}()
	}
	// Spawn independent coroutine work that must complete while all 144 blockers are parked.
	const workers = 16
	res := make(chan int, workers)
	for i := 0; i < workers; i++ {
		id := i
		go func() {
			runtime.Gosched()
			res <- id + 1
		}()
	}
	got := 0
	for i := 0; i < workers; i++ {
		got += <-res
	}
	if got != workers*(workers+1)/2 {
		panic(fmt.Sprintf("ordinaryBlockingHandoff got=%d", got))
	}
	close(gate)
	for i := 0; i < blockers; i++ {
		<-doneBlock
	}
}

func main() {
	for _, p := range []int{1, 2, 4} {
		runtime.GOMAXPROCS(p)
		testDiscardedCall()
		testDirectReceiver()
		testClosureAfterReturn()
		testInlinedAtomicLoad()
		testEscapingFrameAddrs()
		testOrdinaryBlockingHandoff()
		testChannels()
		testSelect()
		testDynamicDispatch()
		testClosuresAndRecursion()
		testControlFlow()
		testDeferPanicRecoverGoexit()

		r1, w1, err := os.Pipe()
		if err != nil {
			panic(err)
		}
		r2, w2, err := os.Pipe()
		if err != nil {
			panic(err)
		}
		if err := runPipeEcho(r1, w1, r2, w2); err != nil {
			panic(err)
		}
		r1.Close()
		w1.Close()
		r2.Close()
		w2.Close()

		ln, err := net.ListenTCP("tcp4", &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1)})
		if err != nil {
			panic(err)
		}
		sch := make(chan *net.TCPConn, 1)
		go func() {
			s, _ := ln.AcceptTCP()
			sch <- s
		}()
		c, err := net.DialTCP("tcp4", nil, ln.Addr().(*net.TCPAddr))
		if err != nil {
			panic(err)
		}
		s := <-sch
		if err := runTCPEcho(c, s); err != nil {
			panic(err)
		}
		c.Close()
		s.Close()
		ln.Close()
	}
	fmt.Println("CORO_V2_E2E_OK")
}
`

func TestCoroV2EndToEnd(t *testing.T) {
	testenv.MustHaveGoBuild(t)
	dir := t.TempDir()
	src := filepath.Join(dir, "main.go")
	if err := os.WriteFile(src, []byte(e2eProgram), 0644); err != nil {
		t.Fatal(err)
	}
	goBin := testenv.GoToolPath(t)

	runMode := func(name, goexp string, extra []string) {
		t.Run(name, func(t *testing.T) {
			bin := filepath.Join(dir, "app_"+name)
			args := append([]string{"build"}, extra...)
			args = append(args, "-o", bin, src)
			cmd := exec.Command(goBin, args...)
			cmd.Env = append(os.Environ(), "GOEXPERIMENT="+goexp)
			out, err := cmd.CombinedOutput()
			if err != nil {
				t.Fatalf("build failed: %v\n%s", err, out)
			}
			if goexp == "coro" && !strings.Contains(string(out), "coro: phase=lower") {
				t.Fatalf("expected lowering diagnostics in build output:\n%s", out)
			}
			run := exec.Command(bin)
			runOut, err := run.CombinedOutput()
			if err != nil {
				t.Fatalf("run failed: %v\n%s", err, runOut)
			}
			if strings.TrimSpace(string(runOut)) != "CORO_V2_E2E_OK" {
				t.Fatalf("unexpected output: %q", runOut)
			}
		})
	}

	runMode("coro_noinline", "coro", []string{"-gcflags=-l -d=coro=4"})
	runMode("coro_inline", "coro", []string{"-gcflags=-d=coro=4"})
	runMode("coro_staticlockranking", "coro,staticlockranking", []string{"-gcflags=-d=coro=4"})
	runMode("coro_race", "coro", []string{"-race", "-gcflags=-d=coro=4"})
	runMode("nocoro", "nocoro", nil)
}

func TestCoroV2HTTPKeepAliveGzipAndCrossPkgMethod(t *testing.T) {
	testenv.MustHaveGoBuild(t)
	dir := t.TempDir()
	goBin := testenv.GoToolPath(t)

	if err := os.WriteFile(filepath.Join(dir, "go.mod"), []byte("module corotest\n\ngo 1.24\n"), 0644); err != nil {
		t.Fatal(err)
	}
	subDir := filepath.Join(dir, "sub")
	if err := os.MkdirAll(subDir, 0755); err != nil {
		t.Fatal(err)
	}
	subSrc := `package sub

import (
	"runtime"
	"strings"
)

type Worker struct {
	Bias int
}

//go:noinline
func (w *Worker) Ping(ch chan int) (int, bool) {
	v := <-ch
	var pcs [32]uintptr
	n := runtime.Callers(1, pcs[:])
	frames := runtime.CallersFrames(pcs[:n])
	coroRunFrameCount := 0
	for {
		f, more := frames.Next()
		if strings.HasSuffix(f.Function, "runtime.coroRunFrame") {
			coroRunFrameCount++
		}
		if !more {
			break
		}
	}
	// When called via cross-package OMETHEXPR termDynAwait from a lowered caller,
	// there must be at most 1 outer coroRunFrame (0 nested coroRunFrame).
	return v + w.Bias, coroRunFrameCount <= 1
}
`
	if err := os.WriteFile(filepath.Join(subDir, "sub.go"), []byte(subSrc), 0644); err != nil {
		t.Fatal(err)
	}
	mainSrc := `package main

import (
	"bytes"
	"compress/gzip"
	"context"
	"corotest/sub"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"runtime"
	"sync"
	"time"
)

func testCrossPkgMethod() {
	w := &sub.Worker{Bias: 7}
	ch := make(chan int, 1)
	ch <- 35
	got, stackless := w.Ping(ch)
	if got != 42 {
		panic(fmt.Sprintf("Ping got=%d want 42", got))
	}
	if os.Getenv("CHECK_STACKLESS") == "1" && !stackless {
		panic("cross-package concrete method call nested coroRunFrame instead of termDynAwait")
	}
}

func testGzipRoundTrip() {
	for i := 0; i < 8; i++ {
		var buf bytes.Buffer
		zw := gzip.NewWriter(&buf)
		msg := fmt.Sprintf("coro gzip payload %d", i)
		if _, err := zw.Write([]byte(msg)); err != nil {
			panic(err)
		}
		if err := zw.Close(); err != nil {
			panic(err)
		}
		zr, err := gzip.NewReader(&buf)
		if err != nil {
			panic(err)
		}
		out, err := io.ReadAll(zr)
		zr.Close()
		if err != nil || string(out) != msg {
			panic(fmt.Sprintf("gzip mismatch: got=%q err=%v", out, err))
		}
	}
}

func testHTTPKeepAlive() {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/plain")
		_, _ = io.WriteString(w, "hello")
	}))
	defer srv.Close()

	client := &http.Client{Timeout: 5 * time.Second}
	// Sequential keep-alive reuse on the same connection.
	for i := 0; i < 4; i++ {
		resp, err := client.Get(srv.URL)
		if err != nil {
			panic(err)
		}
		body, err := io.ReadAll(resp.Body)
		resp.Body.Close()
		if err != nil || resp.StatusCode != 200 || string(body) != "hello" {
			panic(fmt.Sprintf("seq %d: status=%d body=%q err=%v", i, resp.StatusCode, body, err))
		}
	}
	// Concurrent keep-alive fan-out.
	var wg sync.WaitGroup
	errCh := make(chan error, 16)
	for i := 0; i < 16; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := 0; j < 4; j++ {
				resp, err := client.Get(srv.URL)
				if err != nil {
					errCh <- err
					return
				}
				body, err := io.ReadAll(resp.Body)
				resp.Body.Close()
				if err != nil || resp.StatusCode != 200 || string(body) != "hello" {
					errCh <- fmt.Errorf("status=%d body=%q err=%v", resp.StatusCode, body, err)
					return
				}
			}
		}()
	}
	wg.Wait()
	close(errCh)
	for err := range errCh {
		panic(err)
	}
	client.CloseIdleConnections()
}

// Regression for MaxConnsPerHost connection cleanup under cancellation
// (exercises net/http.(*Transport).getConn's suspending defer reading named return err).
func testHTTPMaxConnsCancel() {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("slow") == "1" {
			select {
			case <-time.After(10 * time.Millisecond):
			case <-r.Context().Done():
				return
			}
		}
		w.WriteHeader(200)
		_, _ = w.Write([]byte("ok"))
	}))
	defer srv.Close()

	tr := &http.Transport{
		MaxIdleConns:        8,
		MaxIdleConnsPerHost: 8,
		MaxConnsPerHost:     8,
		DisableCompression:  true,
	}
	client := &http.Client{Transport: tr}

	var wg sync.WaitGroup
	for w := 0; w < 12; w++ {
		wg.Add(1)
		go func(wid int) {
			defer wg.Done()
			for i := 0; i < 40; i++ {
				ctx := context.Background()
				var cancel context.CancelFunc
				u := srv.URL
				if (wid+i)%2 == 0 {
					u = srv.URL + "?slow=1"
					ctx, cancel = context.WithTimeout(ctx, time.Duration(1+(i%3))*time.Millisecond)
				}
				req, _ := http.NewRequestWithContext(ctx, "GET", u, nil)
				resp, err := client.Do(req)
				if err == nil {
					_, _ = io.Copy(io.Discard, resp.Body)
					resp.Body.Close()
				}
				if cancel != nil {
					cancel()
				}
			}
		}(w)
	}
	wg.Wait()
	tr.CloseIdleConnections()
}

func main() {
	testCrossPkgMethod()
	testGzipRoundTrip()
	testHTTPKeepAlive()
	testHTTPMaxConnsCancel()
	fmt.Printf("HTTP_GZIP_OK P=%d\n", runtime.GOMAXPROCS(0))
}
`
	if err := os.WriteFile(filepath.Join(dir, "main.go"), []byte(mainSrc), 0644); err != nil {
		t.Fatal(err)
	}

	cases := []struct {
		name           string
		gcflags        string
		checkStackless bool
	}{
		{name: "net_http_only", gcflags: "net/http=-d=coro=4", checkStackless: false},
		{name: "all_default_inline", gcflags: "all=-d=coro=4", checkStackless: true},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			bin := filepath.Join(dir, "app_"+tc.name)
			build := exec.Command(goBin, "build", "-gcflags="+tc.gcflags, "-o", bin, ".")
			build.Dir = dir
			build.Env = append(os.Environ(), "GOEXPERIMENT=coro")
			if out, err := build.CombinedOutput(); err != nil {
				t.Fatalf("build failed: %v\n%s", err, out)
			}
			for _, p := range []string{"1", "2", "4"} {
				ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
				run := exec.CommandContext(ctx, bin)
				env := append(os.Environ(), "GOMAXPROCS="+p)
				if tc.checkStackless {
					env = append(env, "CHECK_STACKLESS=1")
				}
				run.Env = env
				out, err := run.CombinedOutput()
				cancel()
				if err != nil {
					t.Fatalf("P=%s failed: %v\n%s", p, err, out)
				}
				want := "HTTP_GZIP_OK P=" + p
				if strings.TrimSpace(string(out)) != want {
					t.Fatalf("P=%s output=%q want %q", p, out, want)
				}
			}
		})
	}
}

// multiAssignProgram exercises Go's two-phase assignment semantics across
// suspension points: phase 1 evaluates LHS index/indirection operands and the
// RHS in the usual order; phase 2 performs the writes left to right.
const multiAssignProgram = `package main

import (
	"fmt"
	"runtime"
)

var trace int
var sendDest, sendSecond chan int

//go:noinline
func chooseChan() chan int { trace = trace*10 + 1; return sendDest }

//go:noinline
func sendVal() int { runtime.Gosched(); trace = trace*10 + 2; sendDest = sendSecond; return 7 }

//go:noinline
func index() int { trace = trace*10 + 1; return 0 }

//go:noinline
func key() int { trace = trace*10 + 3; return 9 }

//go:noinline
func pause() int { runtime.Gosched(); trace = trace*10 + 2; return 7 }

//go:noinline
func first() int { trace = trace*10 + 1; return 0 }

//go:noinline
func suspendIndex() int { runtime.Gosched(); trace = trace*10 + 2; return 0 }

//go:noinline
func combine(a, b int) int { return a + b }

//go:noinline
func result() (int, int) { runtime.Gosched(); trace = trace*10 + 3; return 7, 8 }

//go:noinline
func pairL2(a, b int) (int, int) { runtime.Gosched(); trace = trace*10 + 3; return a + 7, b + 8 }

type box struct{ base int }

//go:noinline
func getBox() *box { trace = trace*10 + 4; return &box{base: 0} }

//go:noinline
func (b *box) add(x, y int) int { return b.base + x + y }

// pair is inlinable and does not suspend by itself.
func pair(v int) (int, int) { return 1, v }

// pairS is inlinable and suspends inside its body.
func pairS(v int) (int, int) { runtime.Gosched(); return 1, v }

// pairL is a lowered callee reached through an await.
//go:noinline
func pairL(v int) (int, int) { runtime.Gosched(); return 1, v }

func caseA() string { trace = 0; i := 0; a := [3]int{}; i, a[i] = pair(pause()); return fmt.Sprint("A i=", i, " a=", a, " t=", trace) }
func caseB() string { trace = 0; x := 0; a := [3]int{}; a[index()], x = pair(pause()); return fmt.Sprint("B a=", a, " x=", x, " t=", trace) }
func caseC() string { trace = 0; i := 0; a := [3]int{}; i, a[i] = pairL(7); return fmt.Sprint("C i=", i, " a=", a) }
func caseD() string { trace = 0; x := 0; a := [3]int{}; a[index()], x = pairL(pause()); return fmt.Sprint("D a=", a, " x=", x, " t=", trace) }
func caseE() string { trace = 0; i := 0; a := [3]int{}; i, a[i] = pairS(pause()); return fmt.Sprint("E i=", i, " a=", a, " t=", trace) }
func caseF() string { trace = 0; x := 0; a := [3]int{}; a[index()], x = pairS(pause()); return fmt.Sprint("F a=", a, " x=", x, " t=", trace) }
func caseG() string { trace = 0; i := 0; a := [3]int{}; i, a[i] = 1, pause(); return fmt.Sprint("G i=", i, " a=", a) }
func caseH() string { trace = 0; x := 0; a := [3]int{}; a[index()], x = 1, pause(); return fmt.Sprint("H a=", a, " x=", x, " t=", trace) }
func caseI() string { var x0, x1 int; p := &x0; p, *p = &x1, pause(); return fmt.Sprint("I x0=", x0, " x1=", x1) }
func caseJ() string {
	ch := make(chan int)
	go func() { runtime.Gosched(); ch <- 5 }()
	j := 0
	var ok [3]bool
	j, ok[j] = <-ch
	return fmt.Sprint("J j=", j, " ok=", ok)
}
func caseK() string { trace = 0; a := [3]int{}; a[index()] = pause(); return fmt.Sprint("K a=", a, " t=", trace) }
func caseL() string { trace = 0; x := 0; m := map[int]int{}; m[key()], x = pair(pause()); return fmt.Sprint("L m9=", m[9], " x=", x, " t=", trace) }
func caseM() string { trace = 0; a := [3]int{}; a[index()] += pause(); return fmt.Sprint("M a=", a, " t=", trace) }
func caseN() string { s := []int{0, 0}; old := s; s2 := []int{0, 0}; s, s[0] = s2, pause(); return fmt.Sprint("N old=", old, " s2=", s2) }
func caseO() string {
	trace = 0
	var a [2]int
	var x int
	a[combine(first(), suspendIndex())], x = result()
	return fmt.Sprint("O a=", a, " x=", x, " t=", trace)
}
func caseP() string {
	trace = 0
	x, y := pairL2(first(), suspendIndex())
	return fmt.Sprint("P x=", x, " y=", y, " t=", trace)
}
func caseQ() string {
	trace = 0
	var a [2]int
	var x int
	a[getBox().add(first(), suspendIndex())], x = result()
	return fmt.Sprint("Q a=", a, " x=", x, " t=", trace)
}
func caseR() string {
	trace = 0
	arr := [2]int{first(), suspendIndex()}
	s := arr[first() : 1+suspendIndex()]
	return fmt.Sprint("R len=", len(s), " t=", trace)
}
func caseS() string {
	firstCh := make(chan int, 1)
	sendSecond = make(chan int, 1)
	sendDest, trace = firstCh, 0
	chooseChan() <- sendVal()
	got := 0
	if len(firstCh) == 1 {
		got = <-firstCh
	}
	return fmt.Sprint("S got=", got, " l1=", len(firstCh), " l2=", len(sendSecond), " t=", trace)
}
func caseT() string {
	firstCh := make(chan int, 1)
	sendSecond = make(chan int, 1)
	sendDest, trace = firstCh, 0
	select {
	case chooseChan() <- sendVal():
	default:
	}
	got := 0
	if len(firstCh) == 1 {
		got = <-firstCh
	}
	return fmt.Sprint("T got=", got, " l1=", len(firstCh), " l2=", len(sendSecond), " t=", trace)
}
func caseU() string {
	ch := make(chan int, 1)
	ch <- 5
	j := 0
	var ok [3]bool
	select {
	case j, ok[j] = <-ch:
	}
	return fmt.Sprint("U j=", j, " ok=", ok)
}
func caseV() string {
	s := []int{99}
	v := -1
	for s[0], v = range s {
		runtime.Gosched()
		break
	}
	return fmt.Sprint("V s0=", s[0], " v=", v)
}
func caseW() string {
	m := map[int]int{7: 99}
	v := -1
	for m[7], v = range m {
		runtime.Gosched()
		break
	}
	return fmt.Sprint("W m7=", m[7], " v=", v)
}

func main() {
	for _, p := range []int{1, 2, 4} {
		runtime.GOMAXPROCS(p)
		for _, f := range []func() string{caseA, caseB, caseC, caseD, caseE, caseF, caseG, caseH, caseI, caseJ, caseK, caseL, caseM, caseN, caseO, caseP, caseQ, caseR, caseS, caseT, caseU, caseV, caseW} {
			fmt.Println(f())
		}
	}
}
`

const multiAssignWant = `A i=1 a=[7 0 0] t=2
B a=[1 0 0] x=7 t=12
C i=1 a=[7 0 0]
D a=[1 0 0] x=7 t=12
E i=1 a=[7 0 0] t=2
F a=[1 0 0] x=7 t=12
G i=1 a=[7 0 0]
H a=[1 0 0] x=7 t=12
I x0=7 x1=0
J j=5 ok=[true false false]
K a=[7 0 0] t=12
L m9=1 x=7 t=32
M a=[7 0 0] t=12
N old=[7 0] s2=[0 0]
O a=[7 0] x=8 t=123
P x=7 y=8 t=123
Q a=[7 0] x=8 t=4123
R len=1 t=1212
S got=7 l1=0 l2=0 t=12
T got=7 l1=0 l2=0 t=12
U j=5 ok=[true false false]
V s0=0 v=99
W m7=7 v=99`

func TestCoroV2MultiAssignTwoPhase(t *testing.T) {
	testenv.MustHaveGoBuild(t)
	dir := t.TempDir()
	src := filepath.Join(dir, "main.go")
	if err := os.WriteFile(src, []byte(multiAssignProgram), 0644); err != nil {
		t.Fatal(err)
	}
	goBin := testenv.GoToolPath(t)
	want := strings.Repeat(multiAssignWant+"\n", 3)

	caseFuncs := []string{"caseA", "caseB", "caseC", "caseD", "caseE", "caseF", "caseG",
		"caseH", "caseI", "caseJ", "caseK", "caseL", "caseM", "caseN", "caseO", "caseP", "caseQ", "caseR",
		"caseS", "caseT", "caseU", "caseV", "caseW",
		"pause", "pairL", "suspendIndex", "result", "pairL2", "sendVal"}

	// inlined lists callees that must be inlined at the call sites under test.
	// Under -d=coro=4, AnalyzePreserve keeps suspending callees such as pairS
	// out of line so they are awaited; pair (non-suspending, with a suspending
	// argument) is inlined and exercises the inlined OAS2FUNC path.
	runMode := func(name, goexp, gcflags string, inlined []string) {
		t.Run(name, func(t *testing.T) {
			bin := filepath.Join(dir, "app_"+name)
			args := []string{"build"}
			if gcflags != "" {
				args = append(args, "-gcflags="+gcflags)
			}
			args = append(args, "-o", bin, src)
			cmd := exec.Command(goBin, args...)
			cmd.Env = append(os.Environ(), "GOEXPERIMENT="+goexp)
			out, err := cmd.CombinedOutput()
			if err != nil {
				t.Fatalf("build failed: %v\n%s", err, out)
			}
			log := strings.ReplaceAll(string(out), "\r\n", "\n")
			if goexp == "coro" {
				// Every function under test must actually be converted.
				for _, fn := range caseFuncs {
					if !strings.Contains(log, "coro: func=main."+fn+" effect=may-suspend status=lower") {
						t.Fatalf("main.%s was not converted to a coroutine state machine:\n%s", fn, log)
					}
				}
			}
			for _, callee := range inlined {
				if !strings.Contains(log, "inlining call to "+callee+"\n") {
					t.Fatalf("expected %s to be inlined:\n%s", callee, log)
				}
			}
			runOut, err := exec.Command(bin).CombinedOutput()
			if err != nil {
				t.Fatalf("run failed: %v\n%s", err, runOut)
			}
			if got := strings.ReplaceAll(string(runOut), "\r\n", "\n"); got != want {
				t.Fatalf("output mismatch:\n--- got ---\n%s--- want ---\n%s", got, want)
			}
		})
	}

	runMode("nocoro_inline", "nocoro", "-m", []string{"pair", "pairS"})
	runMode("nocoro_noinline", "nocoro", "-l", nil)
	runMode("coro_inline", "coro", "-m -d=coro=4", []string{"pair"})
	runMode("coro_noinline", "coro", "-l -d=coro=4", nil)
}

const stdSoundnessProgram = `package main

import (
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
)

func writeInlinedHelper(f *os.File, s string) (int, error) {
	return f.Write([]byte(s))
}

// Case 1: inlined termIO receiver (os/exec ICE regression)
func inlinedTermIORecv(f *os.File) string {
	n, err := writeInlinedHelper(f, "hello-coro")
	if err != nil {
		panic(err)
	}
	return fmt.Sprintf("io=%d", n)
}

// Case 2: deferred builtins (go/types defer delete ICE regression + defer recover semantics)
func deferBuiltins() string {
	m := map[string]int{"a": 1, "b": 2}
	ch := make(chan int, 1)
	func() {
		defer delete(m, "a")
		defer close(ch)
		runtime.Gosched()
	}()
	_, okCh := <-ch
	// defer recover() must NOT recover a panic per Go spec.
	escaped := false
	func() {
		defer func() {
			if r := recover(); r == "boom-direct" {
				escaped = true
			}
		}()
		func() {
			defer recover()
			runtime.Gosched()
			panic("boom-direct")
		}()
	}()
	return fmt.Sprintf("del=%d,closed=%v,escaped=%v", len(m), !okCh, escaped)
}

// Case 3: suspending defer with recover in both plain-body and disqualified parents
func suspendingDeferRecoverPropagate() string {
	ch := make(chan bool, 1)
	done := make(chan struct{})
	go func() {
		defer func() {
			ch <- recover() != nil
			close(done)
		}()
		panic("from-plain-callee")
	}()
	<-done
	got1 := <-ch

	ch2 := make(chan bool, 1)
	done2 := make(chan struct{})
	go func() {
		runtime.LockOSThread()
		defer runtime.UnlockOSThread()
		defer func() {
			ch2 <- recover() != nil
			close(done2)
		}()
		panic("from-disqualified-parent")
	}()
	<-done2
	got2 := <-ch2
	return fmt.Sprintf("rec1=%v,rec2=%v", got1, got2)
}

// Case 4: runtime.Caller skip depth preservation (net/http ServeMux.register regression)
var callerMu sync.Mutex

func recordCaller() string {
	_, file, _, ok := runtime.Caller(1)
	callerMu.Lock()
	defer callerMu.Unlock()
	if !ok {
		return "none"
	}
	return filepath.Base(file)
}

func checkCallerDepth() string {
	return "caller=" + recordCaller()
}

// Case 5: loop-declared address-taken locals & inlined clone across suspensions (go/types regression)
func cloneInt(p *int) *int {
	c := *p
	return &c
}

func loopAddrIdentity() string {
	var ptrs1 []*int
	for i := range 4 {
		x := i + 10
		ptrs1 = append(ptrs1, &x)
		runtime.Gosched()
		_ = x
	}
	var ptrs2 []*int
	for i := range 4 {
		v := i + 20
		ptrs2 = append(ptrs2, cloneInt(&v))
		runtime.Gosched()
	}
	var defOut []int
	func() {
		for i := range 4 {
			x := i + 30
			defer func() { defOut = append(defOut, x) }()
			runtime.Gosched()
			_ = &x
		}
	}()
	return fmt.Sprintf("p1=%d,%d,%d,%d;p2=%d,%d,%d,%d;d=%d,%d,%d,%d",
		*ptrs1[0], *ptrs1[1], *ptrs1[2], *ptrs1[3],
		*ptrs2[0], *ptrs2[1], *ptrs2[2], *ptrs2[3],
		defOut[0], defOut[1], defOut[2], defOut[3])
}

// Case 6: Frame-pooling soundness negative tests (escaping ptr, escaping array slice,
// escaping read-only/mutable closures, non-escaping buffer helper, nil defer panic).
func escapingPtr(v int) *int {
	x := v
	runtime.Gosched()
	return &x
}

func escapingArrSlice(b byte) []byte {
	var a [32]byte
	a[0] = b
	a[31] = b ^ 0x5a
	runtime.Gosched()
	return a[:]
}

type boxVal struct{ v int }

func escapingReadOnlyClosure(v int) func() int {
	c := &boxVal{v: v}
	runtime.Gosched()
	return func() int { return c.v }
}

func escapingMutClosure(v int) func() int {
	x := v
	runtime.Gosched()
	return func() int {
		x++
		return x
	}
}

func fillSliceHelper(buf []byte, v byte) {
	runtime.Gosched()
	for i := range buf {
		buf[i] = v
	}
}

func nonEscapingBuf(v byte) byte {
	var buf [64]byte
	fillSliceHelper(buf[:], v)
	return buf[0] ^ buf[63]
}

func nilDeferPanics() (panicked bool) {
	defer func() {
		if recover() != nil {
			panicked = true
		}
	}()
	var f func()
	defer f()
	runtime.Gosched()
	return false
}

func poolingSoundness() string {
	const N = 200
	ptrs := make([]*int, N)
	slices := make([][]byte, N)
	roClos := make([]func() int, N)
	mutClos := make([]func() int, N)
	for i := range N {
		ptrs[i] = escapingPtr(1000 + i)
		slices[i] = escapingArrSlice(byte(i))
		roClos[i] = escapingReadOnlyClosure(2000 + i)
		mutClos[i] = escapingMutClosure(3000 + i)
		if nonEscapingBuf(byte(i)) != 0 {
			panic("nonEscapingBuf mismatch")
		}
	}
	for i := range N {
		if *ptrs[i] != 1000+i {
			panic(fmt.Sprintf("ptr[%d]=%d", i, *ptrs[i]))
		}
		if slices[i][0] != byte(i) || slices[i][31] != byte(i)^0x5a {
			panic(fmt.Sprintf("slice[%d]=%v", i, slices[i]))
		}
		if got := roClos[i](); got != 2000+i {
			panic(fmt.Sprintf("roClos[%d]=%d", i, got))
		}
		if got := mutClos[i](); got != 3001+i {
			panic(fmt.Sprintf("mutClos[%d]=%d", i, got))
		}
		if got := mutClos[i](); got != 3002+i {
			panic(fmt.Sprintf("mutClos2[%d]=%d", i, got))
		}
	}
	return fmt.Sprintf("pool=ok,nilDefer=%v", nilDeferPanics())
}

func main() {
	tmp := filepath.Join(os.TempDir(), fmt.Sprintf("coro-sound-%d.txt", os.Getpid()))
	defer os.Remove(tmp)
	for _, p := range []int{1, 2, 4} {
		runtime.GOMAXPROCS(p)
		f, err := os.Create(tmp)
		if err != nil {
			panic(err)
		}
		ioRes := inlinedTermIORecv(f)
		f.Close()
		parts := []string{
			ioRes,
			deferBuiltins(),
			suspendingDeferRecoverPropagate(),
			checkCallerDepth(),
			loopAddrIdentity(),
			poolingSoundness(),
		}
		fmt.Println(strings.Join(parts, " | "))
	}
}
`

const stdSoundnessWant = "io=10 | del=1,closed=true,escaped=true | rec1=true,rec2=true | caller=main.go | p1=10,11,12,13;p2=20,21,22,23;d=33,32,31,30 | pool=ok,nilDefer=true"

func TestCoroV2StdSoundnessAndPooling(t *testing.T) {
	testenv.MustHaveGoBuild(t)
	dir := t.TempDir()
	src := filepath.Join(dir, "main.go")
	if err := os.WriteFile(src, []byte(stdSoundnessProgram), 0644); err != nil {
		t.Fatal(err)
	}
	goBin := testenv.GoToolPath(t)
	want := strings.Repeat(stdSoundnessWant+"\n", 3)

	loweredFuncs := []string{
		"deferBuiltins",
		"loopAddrIdentity",
		"escapingPtr",
		"escapingArrSlice",
		"escapingReadOnlyClosure",
		"escapingMutClosure",
		"nonEscapingBuf",
		"nilDeferPanics",
	}
	if runtime.GOOS == "linux" || runtime.GOOS == "darwin" {
		loweredFuncs = append(loweredFuncs, "inlinedTermIORecv")
	}

	runMode := func(name, goexp, gcflags string) {
		t.Run(name, func(t *testing.T) {
			bin := filepath.Join(dir, "app_"+name)
			args := []string{"build"}
			if gcflags != "" {
				args = append(args, "-gcflags="+gcflags)
			}
			args = append(args, "-o", bin, src)
			cmd := exec.Command(goBin, args...)
			cmd.Env = append(os.Environ(), "GOEXPERIMENT="+goexp)
			out, err := cmd.CombinedOutput()
			if err != nil {
				t.Fatalf("build failed: %v\n%s", err, out)
			}
			log := strings.ReplaceAll(string(out), "\r\n", "\n")
			if goexp == "coro" {
				for _, fn := range loweredFuncs {
					if !strings.Contains(log, "coro: func=main."+fn+" effect=may-suspend status=lower") {
						t.Fatalf("main.%s was not converted to a coroutine state machine:\n%s", fn, log)
					}
				}
				if !strings.Contains(log, "coro: func=main.recordCaller effect=nosuspend status=skip(calls runtime host op)") &&
					!strings.Contains(log, "coro: func=main.recordCaller effect=may-suspend status=skip(calls runtime host op)") {
					t.Fatalf("main.recordCaller should be skipped for runtime.Caller:\n%s", log)
				}
			}
			runCmd := exec.Command(bin)
			runCmd.Env = append(os.Environ(), "GOGC=1")
			runOut, err := runCmd.CombinedOutput()
			if err != nil {
				t.Fatalf("run failed: %v\n%s", err, runOut)
			}
			if got := strings.ReplaceAll(string(runOut), "\r\n", "\n"); got != want {
				t.Fatalf("output mismatch:\n--- got ---\n%s--- want ---\n%s", got, want)
			}
		})
	}

	runMode("nocoro_inline", "nocoro", "")
	runMode("nocoro_noinline", "nocoro", "-l")
	runMode("coro_inline", "coro", "-d=coro=4")
	runMode("coro_noinline", "coro", "-l -d=coro=4")
}

const closureSharingAndDeferLoopProgram = `package main

import (
	"fmt"
	"runtime"
	"strings"
)

type box struct {
	n int
}

// 1. Sibling closures sharing a struct parameter where one writes a field.
//go:noinline
func aggregateField(p box) (func() int, func()) {
	runtime.Gosched()
	return func() int { return p.n }, func() { p.n = 17 }
}

// 2. Sibling closures sharing an array parameter mutated via element index and array slice.
//go:noinline
func aggregateArray(a [3]int) (func() (int, int), func()) {
	runtime.Gosched()
	return func() (int, int) { return a[1], a[2] }, func() {
		a[1] = 29
		s := a[:]
		s[2] = 31
	}
}

// 3. Escaping reader created before a strictly local non-escaping writer closure (PPARAM).
//go:noinline
func returnedCaptureParam(n int) func() int {
	read := func() int { return n }
	set := func() { n = 7 }
	runtime.Gosched()
	set()
	return read
}

// 4. Escaping reader created before a strictly local non-escaping writer closure (PAUTO).
//go:noinline
func returnedCaptureLocal() func() int {
	n := 3
	read := func() int { return n }
	set := func() { n = 7 }
	runtime.Gosched()
	set()
	return read
}

// 5. Escaping reader mutated by a sibling defer closure before return.
//go:noinline
func deferMutatesParam(n int) func() int {
	read := func() int { return n }
	defer func() { n = 7 }()
	runtime.Gosched()
	return read
}

// 6. Escaping reader whose captured parameter is written by a channel receive.
//go:noinline
func recvCapture(n int, ch chan int) func() int {
	read := func() int { return n }
	n = <-ch
	return read
}

// 7. Escaping reader whose captured struct field is written by a channel receive.
//go:noinline
func recvFieldCapture(p box, ch chan int) func() int {
	read := func() int { return p.n }
	p.n = <-ch
	return read
}

// 8a. Top-level deferred loop capturing a per-iteration local x := i.
var topDigits int

//go:noinline
func deferredLoopTop() {
	for i := 1; i <= 3; i++ {
		x := i
		defer func() { topDigits = topDigits*10 + x }()
		runtime.Gosched()
	}
}

// 8b. Deferred closure inside a loop capturing a per-iteration local x := i.
//go:noinline
func deferredLoopLocal() int {
	digits := 0
	func() {
		for i := 1; i <= 3; i++ {
			x := i
			defer func() { digits = digits*10 + x }()
			runtime.Gosched()
		}
	}()
	return digits
}

// 9. Deferred closure inside a loop where per-iteration local x is mutated after defer.
//go:noinline
func deferredLoopLocalPostMut() string {
	var out []string
	func() {
		for i := 1; i <= 3; i++ {
			x := i
			defer func() { out = append(out, fmt.Sprintf("%d", x)) }()
			x = i * 10
			runtime.Gosched()
		}
	}()
	return strings.Join(out, ",")
}

// 10. Deferred closure inside a loop capturing Go 1.22+ per-iteration for variable i.
//go:noinline
func deferredLoopVar() int {
	digits := 0
	func() {
		for i := 1; i <= 3; i++ {
			defer func() { digits = digits*10 + i }()
			runtime.Gosched()
		}
	}()
	return digits
}

// 11. Deferred closure inside a range loop capturing Go 1.22+ per-iteration value v.
//go:noinline
func deferredRangeVar() int {
	digits := 0
	func() {
		for _, v := range []int{1, 2, 3} {
			defer func() { digits = digits*10 + v }()
			runtime.Gosched()
		}
	}()
	return digits
}

func main() {
	for _, p := range []int{1, 2, 4} {
		runtime.GOMAXPROCS(p)
		rf, wf := aggregateField(box{13})
		wf()
		ra, wa := aggregateArray([3]int{1, 2, 3})
		wa()
		a1, a2 := ra()
		ch1 := make(chan int, 1)
		ch1 <- 11
		ch2 := make(chan int, 1)
		ch2 <- 19
		topDigits = 0
		deferredLoopTop()
		fmt.Printf("field=%d arr=%d,%d param=%d local=%d defmut=%d recv=%d recvf=%d dtop=%d dloop=%d dpost=%s dvar=%d drange=%d\n",
			rf(), a1, a2,
			returnedCaptureParam(3)(),
			returnedCaptureLocal()(),
			deferMutatesParam(3)(),
			recvCapture(3, ch1)(),
			recvFieldCapture(box{5}, ch2)(),
			topDigits,
			deferredLoopLocal(),
			deferredLoopLocalPostMut(),
			deferredLoopVar(),
			deferredRangeVar(),
		)
	}
}
`

const closureSharingAndDeferLoopWant = "field=17 arr=29,31 param=7 local=7 defmut=7 recv=11 recvf=19 dtop=321 dloop=321 dpost=30,20,10 dvar=321 drange=321"

func TestCoroV2ClosureSharingAndDeferredLoop(t *testing.T) {
	testenv.MustHaveGoBuild(t)
	dir := t.TempDir()
	src := filepath.Join(dir, "main.go")
	if err := os.WriteFile(src, []byte(closureSharingAndDeferLoopProgram), 0644); err != nil {
		t.Fatal(err)
	}
	goBin := testenv.GoToolPath(t)
	want := strings.Repeat(closureSharingAndDeferLoopWant+"\n", 3)

	loweredFuncs := []string{
		"aggregateField",
		"aggregateArray",
		"returnedCaptureParam",
		"returnedCaptureLocal",
		"deferMutatesParam",
		"recvCapture",
		"recvFieldCapture",
		"deferredLoopTop",
		"deferredLoopLocal.func1",
		"deferredLoopLocalPostMut.func1",
		"deferredLoopVar.func1",
		"deferredRangeVar.func1",
	}

	runMode := func(name, goexp, gcflags string) {
		t.Run(name, func(t *testing.T) {
			bin := filepath.Join(dir, "app_"+name)
			args := []string{"build"}
			if gcflags != "" {
				args = append(args, "-gcflags="+gcflags)
			}
			args = append(args, "-o", bin, src)
			cmd := exec.Command(goBin, args...)
			cmd.Env = append(os.Environ(), "GOEXPERIMENT="+goexp)
			out, err := cmd.CombinedOutput()
			if err != nil {
				t.Fatalf("build failed: %v\n%s", err, out)
			}
			log := strings.ReplaceAll(string(out), "\r\n", "\n")
			if goexp == "coro" {
				for _, fn := range loweredFuncs {
					if !strings.Contains(log, "coro: func=main."+fn+" effect=may-suspend status=lower") {
						t.Fatalf("main.%s was not converted to a coroutine state machine:\n%s", fn, log)
					}
				}
			}
			runCmd := exec.Command(bin)
			runCmd.Env = append(os.Environ(), "GOGC=1")
			runOut, err := runCmd.CombinedOutput()
			if err != nil {
				t.Fatalf("run failed: %v\n%s", err, runOut)
			}
			if got := strings.ReplaceAll(string(runOut), "\r\n", "\n"); got != want {
				t.Fatalf("output mismatch:\n--- got ---\n%s--- want ---\n%s", got, want)
			}
		})
	}

	runMode("nocoro_inline", "nocoro", "")
	runMode("nocoro_noinline", "nocoro", "-l")
	runMode("coro_inline", "coro", "-d=coro=4")
	runMode("coro_noinline", "coro", "-l -d=coro=4")
}

const helperAddressEscapeProgram = `package main

import (
	"fmt"
	"runtime"
)

type box struct {
	pad int
	n   int
}

//go:noinline
func firstElemNoInline(s []int) *int {
	return &s[0]
}

func firstElemInlineable(s []int) *int {
	return &s[0]
}

//go:noinline
func fieldAddrHelper(b *box) *int {
	return &b.n
}

//go:noinline
func derefAddrHelper(p *int) *int {
	return &*p
}

//go:noinline
func nestedFieldAddrHelper(s []box) *int {
	return &s[0].n
}

//go:noinline
func nestedArraySliceHelper(s [][4]int) []int {
	return s[0][:]
}

//go:noinline
func ptrArrayDerefSliceHelper(p *[4]int) []int {
	return (*p)[:]
}

//go:noinline
func sliceElemEscapeNoInline(v int) *int {
	var arr [4]int
	arr[0] = v
	runtime.Gosched()
	return firstElemNoInline(arr[:])
}

//go:noinline
func sliceElemEscapeInlineable(v int) *int {
	var arr [4]int
	arr[0] = v
	runtime.Gosched()
	return firstElemInlineable(arr[:])
}

//go:noinline
func fieldAddrEscape(v int) *int {
	var b box
	b.n = v
	runtime.Gosched()
	return fieldAddrHelper(&b)
}

//go:noinline
func derefAddrEscape(v int) *int {
	x := v
	runtime.Gosched()
	return derefAddrHelper(&x)
}

//go:noinline
func nestedFieldAddrEscape(v int) *int {
	var arr [2]box
	arr[0].n = v
	runtime.Gosched()
	return nestedFieldAddrHelper(arr[:])
}

//go:noinline
func nestedArraySliceEscape(v int) []int {
	var arr [2][4]int
	arr[0][1] = v
	runtime.Gosched()
	return nestedArraySliceHelper(arr[:])
}

//go:noinline
func ptrArrayDerefSliceEscape(v int) []int {
	var arr [4]int
	arr[2] = v
	runtime.Gosched()
	return ptrArrayDerefSliceHelper(&arr)
}

//go:noinline
func chanSendAliasEscape(v int, ch chan *int) {
	var arr [4]int
	arr[0] = v
	p := &arr[0]
	runtime.Gosched()
	ch <- p
}

//go:noinline
func chanSendSubsliceEscape(v int, ch chan []int) {
	var arr [4]int
	arr[1] = v
	runtime.Gosched()
	ch <- arr[:][1:]
}

func main() {
	const N = 64
	for _, p := range []int{1, 2, 4} {
		runtime.GOMAXPROCS(p)
		p1 := make([]*int, N)
		p2 := make([]*int, N)
		p3 := make([]*int, N)
		p4 := make([]*int, N)
		p5 := make([]*int, N)
		s6 := make([][]int, N)
		s7 := make([][]int, N)
		chP := make(chan *int, N)
		chS := make(chan []int, N)
		for i := range N {
			p1[i] = sliceElemEscapeNoInline(1000 + i)
			p2[i] = sliceElemEscapeInlineable(2000 + i)
			p3[i] = fieldAddrEscape(3000 + i)
			p4[i] = derefAddrEscape(4000 + i)
			p5[i] = nestedFieldAddrEscape(5000 + i)
			s6[i] = nestedArraySliceEscape(6000 + i)
			s7[i] = ptrArrayDerefSliceEscape(7000 + i)
			chanSendAliasEscape(8000+i, chP)
			chanSendSubsliceEscape(9000+i, chS)
		}
		runtime.GC()
		for i := range N {
			if *p1[i] != 1000+i {
				panic(fmt.Sprintf("p1[%d]=%d", i, *p1[i]))
			}
			if *p2[i] != 2000+i {
				panic(fmt.Sprintf("p2[%d]=%d", i, *p2[i]))
			}
			if *p3[i] != 3000+i {
				panic(fmt.Sprintf("p3[%d]=%d", i, *p3[i]))
			}
			if *p4[i] != 4000+i {
				panic(fmt.Sprintf("p4[%d]=%d", i, *p4[i]))
			}
			if *p5[i] != 5000+i {
				panic(fmt.Sprintf("p5[%d]=%d", i, *p5[i]))
			}
			if s6[i][1] != 6000+i {
				panic(fmt.Sprintf("s6[%d]=%d", i, s6[i][1]))
			}
			if s7[i][2] != 7000+i {
				panic(fmt.Sprintf("s7[%d]=%d", i, s7[i][2]))
			}
			if got := *(<-chP); got != 8000+i {
				panic(fmt.Sprintf("chP[%d]=%d", i, got))
			}
			if got := (<-chS)[0]; got != 9000+i {
				panic(fmt.Sprintf("chS[%d]=%d", i, got))
			}
		}
		fmt.Println("ok")
	}
}
`

func TestCoroV2HelperAddressEscape(t *testing.T) {
	testenv.MustHaveGoBuild(t)
	dir := t.TempDir()
	src := filepath.Join(dir, "main.go")
	if err := os.WriteFile(src, []byte(helperAddressEscapeProgram), 0644); err != nil {
		t.Fatal(err)
	}
	goBin := testenv.GoToolPath(t)
	want := "ok\nok\nok\n"

	loweredFuncs := []string{
		"sliceElemEscapeNoInline",
		"sliceElemEscapeInlineable",
		"fieldAddrEscape",
		"derefAddrEscape",
		"nestedFieldAddrEscape",
		"nestedArraySliceEscape",
		"ptrArrayDerefSliceEscape",
		"chanSendAliasEscape",
		"chanSendSubsliceEscape",
	}

	runMode := func(name, goexp, gcflags string) {
		t.Run(name, func(t *testing.T) {
			bin := filepath.Join(dir, "app_"+name)
			args := []string{"build"}
			if gcflags != "" {
				args = append(args, "-gcflags="+gcflags)
			}
			args = append(args, "-o", bin, src)
			cmd := exec.Command(goBin, args...)
			cmd.Env = append(os.Environ(), "GOEXPERIMENT="+goexp)
			out, err := cmd.CombinedOutput()
			if err != nil {
				t.Fatalf("build failed: %v\n%s", err, out)
			}
			log := strings.ReplaceAll(string(out), "\r\n", "\n")
			if goexp == "coro" {
				for _, fn := range loweredFuncs {
					if !strings.Contains(log, "coro: func=main."+fn+" effect=may-suspend status=lower") {
						t.Fatalf("main.%s was not converted to a coroutine state machine:\n%s", fn, log)
					}
				}
			}
			runCmd := exec.Command(bin)
			runCmd.Env = append(os.Environ(), "GOGC=1")
			runOut, err := runCmd.CombinedOutput()
			if err != nil {
				t.Fatalf("run failed: %v\n%s", err, runOut)
			}
			if got := strings.ReplaceAll(string(runOut), "\r\n", "\n"); got != want {
				t.Fatalf("output mismatch:\n--- got ---\n%s--- want ---\n%s", got, want)
			}
		})
	}

	runMode("nocoro_inline", "nocoro", "")
	runMode("nocoro_noinline", "nocoro", "-l")
	runMode("coro_inline", "coro", "-d=coro=4")
	runMode("coro_noinline", "coro", "-l -d=coro=4")
}
