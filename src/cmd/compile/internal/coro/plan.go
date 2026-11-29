// Copyright 2026 The Go Authors. All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

// Package coro implements stackless coroutine lowering for GOEXPERIMENT=coro.
//
// The pass is structured in four stages:
//  1. Plan (plan.go): package eligibility, call-graph analysis, and suspension
//     classification.
//  2. CFG (cfg.go): statement/expression normalization into a flat basic-block
//     control-flow graph with explicit suspension terminators.
//  3. Frame (frame.go): backward liveness analysis and combined
//     struct{ coroTask; frame } layout generation.
//  4. Lower (lower.go, callable.go): emitting F.coro.func1 state machines,
//     F.coro frame constructors, public F wrappers, and dynamic dispatch init.
package coro

import (
	"cmd/compile/internal/base"
	"cmd/compile/internal/ir"
	"cmd/compile/internal/types"
	"fmt"
	"internal/buildcfg"
	"os"
	"slices"
	"strings"
)

// ioKind identifies a compiler-lowered direct stdlib or interface I/O operation.
type ioKind uint8

const (
	ioNone ioKind = iota
	ioFileRead
	ioFileWrite
	ioConnRead
	ioConnWrite
	ioIfaceRead
	ioIfaceWrite
)

// syncKind identifies a compiler-lowered coroutine-aware sync primitive call.
type syncKind uint8

const (
	syncNone syncKind = iota
	syncMutexLock
	syncRWMutexLock
	syncRWMutexRLock
	syncWaitGroupWait
	syncCondWait
)

// acceptKind identifies a compiler-lowered direct netpoll listener Accept call.
type acceptKind uint8

const (
	acceptNone     acceptKind = iota
	acceptTCP                 // (*net.TCPListener).AcceptTCP() (*net.TCPConn, error)
	acceptTCPConn             // (*net.TCPListener).Accept() (net.Conn, error)
	acceptUnix                // (*net.UnixListener).AcceptUnix() (*net.UnixConn, error)
	acceptUnixConn            // (*net.UnixListener).Accept() (net.Conn, error)
	acceptIface               // net.Listener.Accept() (net.Conn, error)
)

// Plan summarizes coroutine analysis results for a package.
type Plan struct {
	Pkg           *ir.Package
	Funcs         []*ir.Func
	Lowered       map[*ir.Func]*FuncInfo
	SkipReason    map[*ir.Func]string
	HasSuspend    map[*ir.Func]bool
	postRebinds   []func()
	inPkg         map[*ir.Func]bool
	paramNoEsc    map[paramEscKey]bool
	paramEscVis   map[paramEscKey]bool
	deferMethAdps map[deferMethKey]*ir.Func
	deferFnSeq    int
}

type deferMethKey struct {
	recv *types.Type
	sel  *types.Sym
}

// FuncInfo holds lowering metadata for one lowered function.
type FuncInfo struct {
	Orig       *ir.Func
	FrameType  *types.Type
	FactoryFn  *ir.Func // F.coro
	ResumeFn   *ir.Func // F.coro.func1
	IfaceAdpFn *ir.Func // method adapter for coroLookupInterface / coroLookupAwaitInterface
	FuncAdpFn  *ir.Func // func adapter for coroLookupFunction / coroLookupAwaitFunction
	ResCopyFn  *ir.Func // result copier + frame release for cross-pkg/dynamic await

	// Capture metadata for closures (indexed matching Orig.ClosureVars).
	CapByRef          []bool
	closureKeepsFrame bool // a closure value retains a pointer to this frame

	// Frame field indices (populated by frame.go).
	StateField          *types.Field
	ParamFields         []*types.Field // matches receiver (if any) + regular params
	CapFields           []*types.Field // matches Orig.ClosureVars
	ResFields           []*types.Field // matches results
	VarFields           map[*ir.Name]*types.Field
	BoxedVars           map[*ir.Name]*types.Field // PAUTO locals stored as *T cells (allocated at ODCL)
	NonEscapingAddrVars map[*ir.Name]bool         // frame vars whose OADDR/OSLICE uses never escape
	ValCaptureVars      map[*ir.Name]bool         // read-only frame vars safe to value-capture in closures
	NonEscapingClosures map[*ir.Func]bool         // nested closures that never escape Orig
}

// shouldCompilePackage reports whether the current package is eligible for
// coroutine analysis/lowering. Low-level runtime/stdlib packages are skipped
// so even -gcflags=all=-d=coro=4 remains safe and non-recursive.
func shouldCompilePackage() bool {
	if !buildcfg.Experiment.Coro {
		return false
	}
	if base.Flag.CompilingRuntime {
		return false
	}
	p := types.LocalPkg.Path
	switch p {
	case "", "runtime", "syscall", "sync", "sync/atomic", "reflect", "os", "net", "time", "testing", "unsafe":
		return false
	}
	if strings.HasPrefix(p, "runtime/") || strings.HasPrefix(p, "internal/") {
		return false
	}
	return true
}

// AnalyzePreserve runs provisional analysis before inlining and returns a
// PreserveCall predicate that prevents inlining away coroutine call boundaries.
func AnalyzePreserve(pkg *ir.Package) func(*ir.Func) bool {
	if !shouldCompilePackage() {
		return nil
	}
	plan := analyze(pkg)
	if len(plan.Lowered) == 0 {
		return nil
	}
	return func(fn *ir.Func) bool {
		if fn == nil {
			return false
		}
		if _, ok := plan.Lowered[fn]; ok {
			return true
		}
		return isSuspendingStdlibFunc(fn)
	}
}

func isSuspendingStdlibFunc(fn *ir.Func) bool {
	if fn == nil || fn.Sym() == nil || fn.Sym().Pkg == nil {
		return false
	}
	pkg := fn.Sym().Pkg.Path
	name := fn.Sym().Name
	switch pkg {
	case "runtime":
		return name == "Gosched" || name == "GC" || name == "Goexit"
	case "time":
		return name == "Sleep"
	case "sync":
		return name == "(*Mutex).Lock" || name == "(*RWMutex).Lock" ||
			name == "(*RWMutex).RLock" || name == "(*WaitGroup).Wait" ||
			name == "(*Cond).Wait"
	case "os":
		return name == "(*File).Read" || name == "(*File).Write"
	case "net":
		return strings.HasSuffix(name, ").Read") || strings.HasSuffix(name, ").Write") ||
			strings.HasSuffix(name, ").Accept") || strings.HasSuffix(name, ").AcceptTCP") ||
			strings.HasSuffix(name, ").AcceptUnix")
	}
	return false
}

// Compile runs final analysis and (when -d=coro>=4) lowers all eligible
// coroutine functions in pkg.
func Compile(pkg *ir.Package) {
	if !shouldCompilePackage() {
		return
	}
	plan := analyze(pkg)
	if base.Debug.Coro >= 1 {
		fmt.Fprintln(os.Stderr, "coro: phase=final")
		if base.Debug.Coro >= 2 {
			plan.dump(os.Stderr)
		}
	}
	if base.Debug.Coro < 4 {
		return
	}
	loweredCount, skippedCount, diags := plan.lowerAll()
	fmt.Fprintf(os.Stderr, "coro: phase=lower lowered=%d skipped=%d\n", loweredCount, skippedCount)
	for _, d := range diags {
		fmt.Fprintf(os.Stderr, "coro: skip %s\n", d)
	}
}

func analyze(pkg *ir.Package) *Plan {
	p := &Plan{
		Pkg:        pkg,
		Lowered:    make(map[*ir.Func]*FuncInfo),
		SkipReason: make(map[*ir.Func]string),
		HasSuspend: make(map[*ir.Func]bool),
	}

	inPkg := make(map[*ir.Func]bool, len(pkg.Funcs))
	for _, fn := range pkg.Funcs {
		if fn == nil {
			continue
		}
		p.Funcs = append(p.Funcs, fn)
		inPkg[fn] = true
	}

	hasDirectRecover := make(map[*ir.Func]bool)
	for _, fn := range p.Funcs {
		if fn.Body != nil {
			ir.VisitList(fn.Body, func(n ir.Node) {
				if n.Op() == ir.ORECOVER {
					hasDirectRecover[fn] = true
				}
			})
		}
	}

	syncCalls := make(map[*ir.Func][]*ir.Func)
	for _, fn := range p.Funcs {
		if reason := basicIneligibleReason(fn); reason != "" {
			p.SkipReason[fn] = reason
			continue
		}
		var calls []*ir.Func
		ir.VisitList(fn.Body, func(n ir.Node) {
			if p.SkipReason[fn] != "" {
				return
			}
			switch n.Op() {
			case ir.OTAILCALL:
				// The ordinary tail ABI cannot directly return a resume action.
				// Only translate calls with an explicit suspension protocol here.
				call := n.(*ir.TailCallStmt).Call
				if matchStdlibAccept(call) == acceptNone && matchIfaceIO(call) == ioNone && matchStdlibIO(call) == ioNone {
					p.SkipReason[fn] = "tail call"
				}
			case ir.OSEND, ir.ORECV, ir.OAS2RECV, ir.OSELECT, ir.OGO:
				p.HasSuspend[fn] = true
			case ir.ODEFER:
				gs := n.(*ir.GoDeferStmt)
				call, ok := gs.Call.(*ir.CallExpr)
				if !ok {
					return
				}
				call = unwrapGoDeferCall(call)
				if call.Op() == ir.OCALLINTER {
					if reason := disqualifyingInterfaceCall(call); reason != "" {
						p.SkipReason[fn] = reason
						return
					}
					if matchIfaceIO(call) != ioNone || matchStdlibAccept(call) != acceptNone {
						p.HasSuspend[fn] = true
					}
					return
				}
				if call.Op() == ir.OCALLFUNC || call.Op() == ir.OCALLMETH {
					if isSuspendingBuiltinCall(call) || matchStdlibIO(call) != ioNone ||
						matchStdlibSync(call) != syncNone || matchStdlibAccept(call) != acceptNone {
						p.HasSuspend[fn] = true
						return
					}
					if reason := disqualifyingCallReason(call); reason != "" {
						p.SkipReason[fn] = reason
						return
					}
					if callee := staticLocalCallee(call, inPkg); callee != nil {
						if hasDirectRecover[callee] && callee.OClosure == nil {
							p.SkipReason[fn] = "defers recover helper"
							return
						}
						calls = append(calls, callee)
					}
				}
			case ir.ORANGE:
				rn := n.(*ir.RangeStmt)
				if rn.X != nil && rn.X.Type() != nil && rn.X.Type().IsChan() {
					p.HasSuspend[fn] = true
				}
			case ir.OCALLFUNC, ir.OCALLMETH:
				call := n.(*ir.CallExpr)
				if call.GoDefer {
					return
				}
				if isSuspendingBuiltinCall(call) || matchStdlibIO(call) != ioNone ||
					matchStdlibSync(call) != syncNone || matchStdlibAccept(call) != acceptNone {
					p.HasSuspend[fn] = true
					return
				}
				if reason := disqualifyingCallReason(call); reason != "" {
					p.SkipReason[fn] = reason
					return
				}
				if callee := staticLocalCallee(call, inPkg); callee != nil {
					calls = append(calls, callee)
				}
			case ir.OCALLINTER:
				call := n.(*ir.CallExpr)
				if call.GoDefer {
					return
				}
				if reason := disqualifyingInterfaceCall(call); reason != "" {
					p.SkipReason[fn] = reason
					return
				}
				if matchIfaceIO(call) != ioNone || matchStdlibAccept(call) != acceptNone {
					p.HasSuspend[fn] = true
				}
			}
		})
		if len(calls) > 0 {
			syncCalls[fn] = calls
		}
	}

	// Fixed-point 1: propagate real disqualifiers (cgo, testing harness, blocking
	// setup/sync, runtime host ops) through synchronous intra-package calls.
	for changed := true; changed; {
		changed = false
		for fn, callees := range syncCalls {
			if p.SkipReason[fn] != "" {
				continue
			}
			for _, callee := range callees {
				if r := p.SkipReason[callee]; isPropagatingDisqualifier(r) {
					p.SkipReason[fn] = "calls " + shortFuncName(callee) + " (" + r + ")"
					changed = true
					break
				}
			}
		}
	}

	// Fixed-point 2: propagate suspension effect through eligible synchronous calls.
	for changed := true; changed; {
		changed = false
		for fn, callees := range syncCalls {
			if p.SkipReason[fn] != "" || p.HasSuspend[fn] {
				continue
			}
			for _, callee := range callees {
				if p.SkipReason[callee] == "" && p.HasSuspend[callee] {
					p.HasSuspend[fn] = true
					changed = true
					break
				}
			}
		}
	}

	// Guard functions that directly call recover(): a lowered function rewrites
	// recover() to runtime.coroRecover(ctx), which only recovers panics unwound
	// through a lowered parent's coroDeferCoro chain. If a non-closure function
	// or a closure whose parent is not lowered directly calls recover(), keep it
	// as a plain Go function so Go's native direct-defer recover semantics hold.
	for _, fn := range p.Funcs {
		if p.SkipReason[fn] != "" || !p.HasSuspend[fn] || !hasDirectRecover[fn] {
			continue
		}
		if fn.OClosure == nil {
			p.SkipReason[fn] = "direct recover in non-closure"
			continue
		}
		parent := fn.ClosureParent
		if parent == nil || p.SkipReason[parent] != "" || !p.HasSuspend[parent] {
			p.SkipReason[fn] = "recover in unlowered parent"
		}
	}

	// Select eligible suspending functions for lowering.
	// Also detect functions whose only `go` spawns target statically disqualified
	// ordinary goroutines (e.g. cgo workers) and have no lowered await/I/O/sleep:
	// lowering such pure ordinary-host coordinators would only add frame/driver
	// overhead without converting any worker to a stackless coroutine.
	for _, fn := range p.Funcs {
		if p.SkipReason[fn] != "" || !p.HasSuspend[fn] {
			continue
		}
		if reason := pureOrdinaryHostReason(fn, p, inPkg); reason != "" {
			p.SkipReason[fn] = reason
			continue
		}
		p.Lowered[fn] = &FuncInfo{Orig: fn}
	}

	// Determine by-ref vs by-val capture mode for lowered closures.
	for _, fn := range p.Funcs {
		info := p.Lowered[fn]
		if info == nil || len(fn.ClosureVars) == 0 {
			continue
		}
		info.CapByRef = computeCaptureByRef(fn)
	}

	return p
}

func basicIneligibleReason(fn *ir.Func) string {
	if len(fn.Body) == 0 {
		return "empty body"
	}
	if fn.Wrapper() || fn.ABIWrapper() {
		return "wrapper"
	}
	if fn.IsPackageInit() {
		return "package init"
	}
	if fn.Pragma&(ir.Nosplit|ir.Nowritebarrier|ir.Nowritebarrierrec|ir.Systemstack|ir.CgoUnsafeArgs) != 0 {
		return "runtime pragma"
	}
	if fn.Sym() != nil {
		name := fn.Sym().Name
		if strings.HasPrefix(name, "_Cfunc_") || strings.HasPrefix(name, "_cgo_") || strings.HasPrefix(name, "init.") {
			return "cgo/init helper"
		}
	}
	if fn.Type() != nil && fn.Type().HasShape() {
		// Generic shape functions lower cleanly with DUPOK frame/factory/resume
		// symbols unless they rely on a dictionary parameter (`.dict`) or
		// shape-map iteration, which require dictionary-aware escape/SSA state.
		hasUnsupportedShape := false
		var checkBody func(ir.Nodes)
		checkBody = func(stmts ir.Nodes) {
			ir.VisitList(stmts, func(n ir.Node) {
				if hasUnsupportedShape {
					return
				}
				switch x := n.(type) {
				case *ir.RangeStmt:
					if x.X != nil && x.X.Type() != nil && x.X.Type().IsMap() && x.X.Type().HasShape() {
						hasUnsupportedShape = true
					}
				case *ir.Name:
					if x.Sym() != nil && x.Sym().Name == ".dict" {
						hasUnsupportedShape = true
					}
				case *ir.ClosureExpr:
					if x.Func != nil {
						for _, cv := range x.Func.ClosureVars {
							if cv.Sym() != nil && cv.Sym().Name == ".dict" {
								hasUnsupportedShape = true
								return
							}
						}
						checkBody(x.Func.Body)
					}
				}
			})
		}
		checkBody(fn.Body)
		if hasUnsupportedShape {
			return "generic shape"
		}
	}
	return ""
}

func isPropagatingDisqualifier(reason string) bool {
	switch reason {
	case "", "empty body", "wrapper", "package init", "generic shape", "generic shape map range", "cgo/init helper",
		"spawns only disqualified ordinary goroutines":
		return false
	}
	return true
}

// pureOrdinaryHostReason reports whether fn only spawns statically disqualified
// ordinary goroutines (e.g. cgo workers) and has no lowered/dynamic spawns,
// lowered awaits, or direct coroutine I/O/sleep/sync/accept. Skipping such pure
// ordinary-host coordinators avoids coroutine frame/driver overhead when zero
// workers can lower.
func pureOrdinaryHostReason(fn *ir.Func, p *Plan, inPkg map[*ir.Func]bool) string {
	hasDisqualifiedGo := false
	hasEligibleCoroOp := false
	ir.VisitList(fn.Body, func(n ir.Node) {
		if hasEligibleCoroOp {
			return
		}
		switch n.Op() {
		case ir.OGO:
			gs := n.(*ir.GoDeferStmt)
			call, ok := gs.Call.(*ir.CallExpr)
			if !ok {
				hasEligibleCoroOp = true
				return
			}
			call = unwrapGoDeferCall(call)
			if callee := staticLocalCallee(call, inPkg); callee != nil && isPropagatingDisqualifier(p.SkipReason[callee]) {
				hasDisqualifiedGo = true
				return
			}
			hasEligibleCoroOp = true
		case ir.OCALLFUNC, ir.OCALLMETH:
			call := n.(*ir.CallExpr)
			if call.GoDefer {
				return
			}
			if isSuspendingBuiltinCall(call) || matchStdlibIO(call) != ioNone ||
				matchStdlibSync(call) != syncNone || matchStdlibAccept(call) != acceptNone {
				hasEligibleCoroOp = true
				return
			}
			if callee := staticLocalCallee(call, inPkg); callee != nil && p.SkipReason[callee] == "" && p.HasSuspend[callee] {
				hasEligibleCoroOp = true
			}
		case ir.OCALLINTER:
			call := n.(*ir.CallExpr)
			if !call.GoDefer && (matchIfaceIO(call) != ioNone || matchStdlibAccept(call) != acceptNone) {
				hasEligibleCoroOp = true
			}
		}
	})
	if hasDisqualifiedGo && !hasEligibleCoroOp {
		return "spawns only disqualified ordinary goroutines"
	}
	return ""
}

func isSuspendingBuiltinCall(call *ir.CallExpr) bool {
	pkgPath, name := callTargetPkgName(call)
	switch pkgPath {
	case "runtime":
		return name == "Gosched" || name == "GC"
	case "time":
		return name == "Sleep"
	}
	return false
}

func matchStdlibIO(call *ir.CallExpr) ioKind {
	if buildcfg.GOOS != "darwin" && buildcfg.GOOS != "linux" {
		return ioNone
	}
	sel, ok := call.Fun.(*ir.SelectorExpr)
	if !ok || sel.Sel == nil {
		return ioNone
	}
	mname := sel.Sel.Name
	if mname != "Read" && mname != "Write" {
		return ioNone
	}
	// Resolve the concrete receiver type of the method call.
	var recvTyp *types.Type
	if sel.Selection != nil && sel.Selection.Type != nil && sel.Selection.Type.Recv() != nil {
		recvTyp = sel.Selection.Type.Recv().Type
	} else if sel.X != nil {
		recvTyp = sel.X.Type()
	}
	if recvTyp == nil || !recvTyp.IsPtr() {
		return ioNone
	}
	elem := recvTyp.Elem()
	if elem == nil || elem.Sym() == nil || elem.Sym().Pkg == nil {
		return ioNone
	}
	pkgPath := elem.Sym().Pkg.Path
	typeName := elem.Sym().Name
	if pkgPath == "os" && typeName == "File" {
		if mname == "Read" {
			return ioFileRead
		}
		return ioFileWrite
	}
	if pkgPath == "net" && (typeName == "conn" || typeName == "TCPConn" || typeName == "UnixConn" || typeName == "UDPConn" || typeName == "IPConn") {
		if mname == "Read" {
			return ioConnRead
		}
		return ioConnWrite
	}
	return ioNone
}

func matchStdlibSync(call *ir.CallExpr) syncKind {
	if call == nil || call.IsDDD || (call.Op() != ir.OCALLMETH && call.Op() != ir.OCALLFUNC) {
		return syncNone
	}
	sel, ok := call.Fun.(*ir.SelectorExpr)
	if !ok || sel.Sel == nil {
		return syncNone
	}
	mname := sel.Sel.Name
	if mname != "Lock" && mname != "RLock" && mname != "Wait" {
		return syncNone
	}
	var recvTyp *types.Type
	if sel.Op() == ir.OMETHEXPR {
		if len(call.Args) != 1 || call.Args[0].Type() == nil {
			return syncNone
		}
		recvTyp = call.Args[0].Type()
	} else {
		if len(call.Args) != 0 || sel.X == nil || sel.X.Type() == nil {
			return syncNone
		}
		recvTyp = sel.X.Type()
	}
	baseT := recvTyp
	if baseT.IsPtr() {
		baseT = baseT.Elem()
	}
	if baseT == nil || baseT.Sym() == nil || baseT.Sym().Pkg == nil || baseT.Sym().Pkg.Path != "sync" {
		return syncNone
	}
	switch baseT.Sym().Name {
	case "Mutex":
		if mname == "Lock" {
			return syncMutexLock
		}
	case "RWMutex":
		if mname == "Lock" {
			return syncRWMutexLock
		}
		if mname == "RLock" {
			return syncRWMutexRLock
		}
	case "WaitGroup":
		if mname == "Wait" {
			return syncWaitGroupWait
		}
	case "Cond":
		if mname == "Wait" {
			return syncCondWait
		}
	}
	return syncNone
}

func matchIfaceIO(call *ir.CallExpr) ioKind {
	if buildcfg.GOOS != "darwin" && buildcfg.GOOS != "linux" {
		return ioNone
	}
	if call == nil || call.Op() != ir.OCALLINTER || call.IsDDD || len(call.Args) != 1 {
		return ioNone
	}
	sel, ok := call.Fun.(*ir.SelectorExpr)
	if !ok || sel.Sel == nil {
		return ioNone
	}
	mname := sel.Sel.Name
	if mname != "Read" && mname != "Write" {
		return ioNone
	}
	sig := call.Fun.Type()
	if sig == nil || len(sig.Params()) != 1 || len(sig.Results()) != 2 {
		return ioNone
	}
	p0 := sig.Params()[0].Type
	if !p0.IsSlice() || p0.Elem().Kind() != types.TUINT8 {
		return ioNone
	}
	if sig.Results()[0].Type.Kind() != types.TINT || !types.Identical(sig.Results()[1].Type, types.ErrorType) {
		return ioNone
	}
	if mname == "Read" {
		return ioIfaceRead
	}
	return ioIfaceWrite
}

func matchStdlibAccept(call *ir.CallExpr) acceptKind {
	if buildcfg.GOOS != "darwin" && buildcfg.GOOS != "linux" {
		return acceptNone
	}
	if call == nil || call.IsDDD {
		return acceptNone
	}
	sel, ok := call.Fun.(*ir.SelectorExpr)
	if !ok || sel.Sel == nil {
		return acceptNone
	}
	mname := sel.Sel.Name
	if call.Op() == ir.OCALLINTER {
		if mname != "Accept" || len(call.Args) != 0 {
			return acceptNone
		}
		sig := call.Fun.Type()
		if sig == nil || len(sig.Params()) != 0 || len(sig.Results()) != 2 {
			return acceptNone
		}
		r0 := sig.Results()[0].Type
		if r0 == nil || r0.Sym() == nil || r0.Sym().Pkg == nil ||
			r0.Sym().Pkg.Path != "net" || r0.Sym().Name != "Conn" {
			return acceptNone
		}
		if !types.Identical(sig.Results()[1].Type, types.ErrorType) {
			return acceptNone
		}
		return acceptIface
	}
	if call.Op() != ir.OCALLMETH && call.Op() != ir.OCALLFUNC {
		return acceptNone
	}
	var recvTyp *types.Type
	if sel.Op() == ir.OMETHEXPR {
		if len(call.Args) != 1 || call.Args[0].Type() == nil {
			return acceptNone
		}
		recvTyp = call.Args[0].Type()
	} else {
		if len(call.Args) != 0 || sel.X == nil || sel.X.Type() == nil {
			return acceptNone
		}
		recvTyp = sel.X.Type()
	}
	if !recvTyp.IsPtr() {
		return acceptNone
	}
	elem := recvTyp.Elem()
	if elem == nil || elem.Sym() == nil || elem.Sym().Pkg == nil || elem.Sym().Pkg.Path != "net" {
		return acceptNone
	}
	switch elem.Sym().Name {
	case "TCPListener":
		if mname == "AcceptTCP" {
			return acceptTCP
		}
		if mname == "Accept" {
			return acceptTCPConn
		}
	case "UnixListener":
		if mname == "AcceptUnix" {
			return acceptUnix
		}
		if mname == "Accept" {
			return acceptUnixConn
		}
	}
	return acceptNone
}

// isEligibleExternalPkg reports whether a package outside LocalPkg may contain
// lowered coroutine functions registered in runtime.coroCallables.
func isEligibleExternalPkg(pkgPath string) bool {
	switch pkgPath {
	case "", "runtime", "syscall", "sync", "sync/atomic", "reflect",
		"os", "net", "time", "testing", "unsafe",
		"errors", "fmt", "math", "sort", "slices", "maps",
		"strconv", "strings", "bytes", "unicode", "cmp",
		"path", "path/filepath", "encoding/binary", "log":
		return false
	}
	for _, pref := range []string{"runtime/", "internal/", "math/", "unicode/", "hash", "crypto/"} {
		if strings.HasPrefix(pkgPath, pref) {
			return false
		}
	}
	return true
}

// isCrossPkgMethExprCall reports whether call is a fixed method call
// `T.M(recv, args...)` (OCALLFUNC with OMETHEXPR, produced by FixMethodCall)
// targeting a concrete type in an eligible external package.
func isCrossPkgMethExprCall(call *ir.CallExpr) bool {
	if call == nil || call.Op() != ir.OCALLFUNC || call.GoDefer || call.IsDDD || len(call.Args) < 1 {
		return false
	}
	sel, ok := call.Fun.(*ir.SelectorExpr)
	if !ok || sel.Op() != ir.OMETHEXPR || sel.Sel == nil {
		return false
	}
	sig := call.Fun.Type()
	if sig == nil || sig.Kind() != types.TFUNC || sig.IsVariadic() || sig.HasShape() || len(call.Args) != len(sig.Params()) {
		return false
	}
	recvT := sig.Params()[0].Type
	if recvT == nil {
		return false
	}
	baseT := recvT
	if baseT.IsPtr() {
		baseT = baseT.Elem()
	}
	if baseT == nil || baseT.IsInterface() || baseT.HasShape() ||
		baseT.Sym() == nil || baseT.Sym().Pkg == nil || baseT.Sym().Pkg == types.LocalPkg {
		return false
	}
	return isEligibleExternalPkg(baseT.Sym().Pkg.Path)
}

// isEligibleDynAwaitCall reports whether a synchronous call inside a lowered
// function may dynamically resolve to a lowered coroutine in runtime.coroCallables.
func isEligibleDynAwaitCall(call *ir.CallExpr) bool {
	if call == nil || call.GoDefer || call.IsDDD || call.Fun == nil {
		return false
	}
	sig := call.Fun.Type()
	if sig == nil || sig.Kind() != types.TFUNC || sig.IsVariadic() || sig.HasShape() {
		return false
	}
	switch call.Op() {
	case ir.OCALLINTER:
		if len(call.Args) != len(sig.Params()) {
			return false
		}
		if disqualifyingInterfaceCall(call) != "" {
			return false
		}
		return true
	case ir.OCALLFUNC:
		if len(call.Args) != len(sig.Params()) {
			return false
		}
		switch fn := call.Fun.(type) {
		case *ir.Name:
			if fn.Class != ir.PFUNC {
				// Local, parameter, closure, or global function variable.
				return true
			}
			if fn.Sym() == nil || fn.Sym().Pkg == nil || fn.Sym().Pkg == types.LocalPkg {
				return false
			}
			return isEligibleExternalPkg(fn.Sym().Pkg.Path)
		case *ir.ClosureExpr:
			return false
		default:
			if sel, ok := call.Fun.(*ir.SelectorExpr); ok && sel.Op() == ir.OMETHEXPR {
				return isCrossPkgMethExprCall(call)
			}
			// Dynamic function variable/expression.
			return true
		}
	case ir.OCALLMETH:
		sel, ok := call.Fun.(*ir.SelectorExpr)
		if !ok || sel.Op() != ir.ODOTMETH || sel.Sel == nil || sel.X == nil || sel.X.Type() == nil {
			return false
		}
		if len(call.Args) != len(sig.Params()) {
			return false
		}
		baseT := sel.X.Type()
		if baseT.IsPtr() {
			baseT = baseT.Elem()
		}
		if baseT == nil || baseT.Sym() == nil || baseT.Sym().Pkg == nil || baseT.Sym().Pkg == types.LocalPkg {
			return false
		}
		if baseT.HasShape() {
			return false
		}
		return isEligibleExternalPkg(baseT.Sym().Pkg.Path)
	}
	return false
}

func disqualifyingCallReason(call *ir.CallExpr) string {
	pkgPath, name := callTargetPkgName(call)
	if strings.HasPrefix(name, "_Cfunc_") || strings.HasPrefix(name, "_cgo_") {
		return "calls cgo"
	}
	switch pkgPath {
	case "runtime":
		switch name {
		case "cgocall", "asmcgocall":
			return "calls cgo"
		case "LockOSThread", "UnlockOSThread", "ReadMemStats", "SetFinalizer", "Caller":
			return "calls runtime host op"
		}
	case "os/signal":
		// The runtime's signal receive loop waits indefinitely on an OS
		// note; it must run on its dedicated ordinary goroutine.
		if name == "signal_recv" {
			return "calls runtime host op"
		}
	case "runtime/debug":
		if name == "FreeOSMemory" {
			return "calls runtime host op"
		}
	case "testing":
		return "calls testing harness"
	case "sync":
		switch {
		case strings.HasSuffix(name, ".Lock"),
			strings.HasSuffix(name, ".RLock"),
			strings.HasSuffix(name, ".Wait"),
			strings.HasSuffix(name, ".Do"):
			return "calls blocking sync"
		}
	case "net":
		if strings.HasPrefix(name, "Listen") || strings.HasPrefix(name, "Dial") ||
			strings.Contains(name, ".Accept") {
			return "calls blocking setup"
		}
	case "os":
		switch name {
		case "Open", "OpenFile", "Create", "Pipe":
			return "calls blocking setup"
		}
	}
	return ""
}

func disqualifyingInterfaceCall(call *ir.CallExpr) string {
	sel, ok := call.Fun.(*ir.SelectorExpr)
	if !ok || sel.X == nil || sel.X.Type() == nil {
		return ""
	}
	t := sel.X.Type()
	if t.Sym() != nil && t.Sym().Pkg != nil && t.Sym().Pkg.Path == "testing" {
		return "calls testing harness"
	}
	return ""
}

func callTargetPkgName(call *ir.CallExpr) (string, string) {
	switch fn := call.Fun.(type) {
	case *ir.Name:
		if fn.Sym() != nil {
			path := ""
			if fn.Sym().Pkg != nil {
				path = fn.Sym().Pkg.Path
			}
			return path, fn.Sym().Name
		}
	case *ir.SelectorExpr:
		if fn.Sel != nil {
			if fn.Op() == ir.ODOTMETH || fn.Op() == ir.OMETHEXPR {
				var recvTyp *types.Type
				if fn.Selection != nil && fn.Selection.Type != nil && fn.Selection.Type.Recv() != nil {
					recvTyp = fn.Selection.Type.Recv().Type
				} else if fn.X != nil {
					recvTyp = fn.X.Type()
				}
				if recvTyp != nil {
					baseT := recvTyp
					if baseT.IsPtr() {
						baseT = baseT.Elem()
					}
					if baseT.Sym() != nil && baseT.Sym().Pkg != nil {
						return baseT.Sym().Pkg.Path, baseT.Sym().Name + "." + fn.Sel.Name
					}
				}
			}
			if fn.Sel.Pkg != nil {
				return fn.Sel.Pkg.Path, fn.Sel.Name
			}
		}
	}
	return "", ""
}

func staticLocalCallee(call *ir.CallExpr, inPkg map[*ir.Func]bool) *ir.Func {
	if call == nil {
		return nil
	}
	switch fn := call.Fun.(type) {
	case *ir.Name:
		if fn.Func != nil && inPkg[fn.Func] {
			return fn.Func
		}
	case *ir.ClosureExpr:
		if fn.Func != nil && inPkg[fn.Func] {
			return fn.Func
		}
	case *ir.SelectorExpr:
		if fn.Op() == ir.ODOTMETH || fn.Op() == ir.OMETHEXPR {
			if mn := ir.MethodExprName(fn); mn != nil && mn.Func != nil && inPkg[mn.Func] {
				return mn.Func
			}
		}
	}
	return nil
}

func computeCaptureByRef(clo *ir.Func) []bool {
	res := make([]bool, len(clo.ClosureVars))
	writtenOrAddr := make(map[*ir.Name]bool)
	markMut := func(m map[*ir.Name]bool, n ir.Node) {
		if base := frameBaseVar(n); base != nil {
			m[base] = true
		}
	}
	var scanMutations func(body ir.Nodes, m map[*ir.Name]bool, cvMap map[*ir.Name]*ir.Name)
	scanMutations = func(body ir.Nodes, m map[*ir.Name]bool, cvMap map[*ir.Name]*ir.Name) {
		resolve := func(n ir.Node) {
			base := frameBaseVar(n)
			if base == nil {
				return
			}
			if cvMap != nil {
				if mapped, ok := cvMap[base]; ok {
					m[mapped] = true
				}
				return
			}
			m[base] = true
		}
		ir.VisitList(body, func(n ir.Node) {
			switch n.Op() {
			case ir.OADDR:
				resolve(n.(*ir.AddrExpr).X)
			case ir.OSLICE, ir.OSLICE3, ir.OSLICEARR, ir.OSLICE3ARR:
				se := n.(*ir.SliceExpr)
				if se.X != nil && se.X.Type() != nil && se.X.Type().IsArray() {
					resolve(se.X)
				}
			case ir.OAS:
				resolve(n.(*ir.AssignStmt).X)
			case ir.OASOP:
				resolve(n.(*ir.AssignOpStmt).X)
			case ir.OAS2, ir.OAS2DOTTYPE, ir.OAS2FUNC, ir.OAS2MAPR, ir.OAS2RECV:
				for _, lhs := range n.(*ir.AssignListStmt).Lhs {
					resolve(lhs)
				}
			case ir.ORANGE:
				rn := n.(*ir.RangeStmt)
				resolve(rn.Key)
				resolve(rn.Value)
			case ir.OCLOSURE:
				ce := n.(*ir.ClosureExpr)
				if ce.Func != nil {
					subMap := make(map[*ir.Name]*ir.Name)
					for _, scv := range ce.Func.ClosureVars {
						if scv.Outer == nil {
							continue
						}
						oc := scv.Outer.Canonical()
						if cvMap != nil {
							if mapped, ok := cvMap[oc]; ok {
								subMap[scv.Canonical()] = mapped
							}
						} else {
							subMap[scv.Canonical()] = oc
						}
					}
					if len(subMap) > 0 {
						scanMutations(ce.Func.Body, m, subMap)
					}
				}
			}
		})
	}
	scanMutations(clo.Body, writtenOrAddr, nil)

	// Scan enclosing function (and any sibling closures) for mutations or
	// address-taking of captured outer variables.
	outerWritten := make(map[*ir.Name]bool)
	if clo.ClosureParent != nil {
		hasDeclInInit := func(inits ir.Nodes, target *ir.Name) bool {
			for _, st := range inits {
				if d, ok := st.(*ir.Decl); ok && d.X != nil && d.X.Canonical() == target {
					return true
				}
			}
			return false
		}
		assignCount := make(map[*ir.Name]int)
		ir.VisitList(clo.ClosureParent.Body, func(n ir.Node) {
			switch n.Op() {
			case ir.OADDR:
				markMut(outerWritten, n.(*ir.AddrExpr).X)
			case ir.OSLICE, ir.OSLICE3, ir.OSLICEARR, ir.OSLICE3ARR:
				se := n.(*ir.SliceExpr)
				if se.X != nil && se.X.Type() != nil && se.X.Type().IsArray() {
					markMut(outerWritten, se.X)
				}
			case ir.OAS:
				as := n.(*ir.AssignStmt)
				if nm, ok := as.X.(*ir.Name); ok {
					c := nm.Canonical()
					assignCount[c]++
					if !as.Def || !hasDeclInInit(as.Init(), c) || assignCount[c] > 1 {
						outerWritten[c] = true
					}
				} else {
					markMut(outerWritten, as.X)
				}
			case ir.OASOP:
				markMut(outerWritten, n.(*ir.AssignOpStmt).X)
			case ir.OAS2, ir.OAS2DOTTYPE, ir.OAS2FUNC, ir.OAS2MAPR, ir.OAS2RECV:
				al := n.(*ir.AssignListStmt)
				for _, lhs := range al.Lhs {
					if nm, ok := lhs.(*ir.Name); ok {
						c := nm.Canonical()
						assignCount[c]++
						if !al.Def || !hasDeclInInit(al.Init(), c) || assignCount[c] > 1 {
							outerWritten[c] = true
						}
					} else {
						markMut(outerWritten, lhs)
					}
				}
			case ir.ORANGE:
				rn := n.(*ir.RangeStmt)
				for _, lhs := range []ir.Node{rn.Key, rn.Value} {
					if lhs == nil {
						continue
					}
					if nm, ok := lhs.(*ir.Name); ok {
						c := nm.Canonical()
						assignCount[c]++
						if !rn.Def || !hasDeclInInit(rn.Init(), c) || assignCount[c] > 1 {
							outerWritten[c] = true
						}
					} else {
						markMut(outerWritten, lhs)
					}
				}
			case ir.OCLOSURE:
				ce := n.(*ir.ClosureExpr)
				if ce.Func != nil && ce.Func != clo {
					subMap := make(map[*ir.Name]*ir.Name)
					for _, scv := range ce.Func.ClosureVars {
						if scv.Outer != nil {
							subMap[scv.Canonical()] = scv.Outer.Canonical()
						}
					}
					if len(subMap) > 0 {
						scanMutations(ce.Func.Body, outerWritten, subMap)
					}
				}
			}
		})
	}
	for i, cv := range clo.ClosureVars {
		canon := cv.Canonical()
		outer := cv.Outer
		byRef := cv.Addrtaken() || canon.Addrtaken() ||
			writtenOrAddr[canon] ||
			(outer != nil && (outer.Canonical().Class == ir.PPARAMOUT || outer.Addrtaken() || outerWritten[outer.Canonical()])) ||
			cv.Type().Size() > 128
		res[i] = byRef
		if byRef && outer != nil {
			outer.Canonical().SetAddrtaken(true)
		}
	}
	return res
}

func shortFuncName(fn *ir.Func) string {
	if fn == nil || fn.Sym() == nil {
		return "<nil>"
	}
	return fn.Sym().Name
}

func (p *Plan) dump(w *os.File) {
	fns := slices.Clone(p.Funcs)
	slices.SortFunc(fns, func(a, b *ir.Func) int {
		return strings.Compare(ir.PkgFuncName(a), ir.PkgFuncName(b))
	})
	for _, fn := range fns {
		eff := "nosuspend"
		if p.HasSuspend[fn] {
			eff = "may-suspend"
		}
		status := "plain"
		if p.Lowered[fn] != nil {
			status = "lower"
		} else if r := p.SkipReason[fn]; r != "" {
			status = "skip(" + r + ")"
		}
		fmt.Fprintf(w, "coro: func=%s effect=%s status=%s\n", ir.PkgFuncName(fn), eff, status)
	}
}
