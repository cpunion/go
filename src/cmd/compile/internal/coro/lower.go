// Copyright 2026 The Go Authors. All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package coro

import (
	"cmd/compile/internal/ir"
	"cmd/compile/internal/reflectdata"
	"cmd/compile/internal/typecheck"
	"cmd/compile/internal/types"
	"cmd/internal/src"
	"fmt"
	"slices"
	"strings"
)

const (
	coroActComplete = 0
	coroActYield    = 1
	coroActWait     = 2
	coroActPanic    = 3
	coroActGoexit   = 4
)

func (p *Plan) lowerAll() (int, int, []string) {
	// Deterministic ordering for reproducible symbols and diagnostics.
	var lowered []*FuncInfo
	var skippedDiags []string
	skippedCount := 0
	sorted := slices.Clone(p.Funcs)
	slices.SortFunc(sorted, func(a, b *ir.Func) int {
		return strings.Compare(ir.PkgFuncName(a), ir.PkgFuncName(b))
	})
	for _, fn := range sorted {
		if info := p.Lowered[fn]; info != nil {
			lowered = append(lowered, info)
		} else if reason := p.SkipReason[fn]; reason != "" && reason != "empty body" && reason != "wrapper" && reason != "package init" && reason != "cgo/init helper" {
			skippedCount++
			skippedDiags = append(skippedDiags, fmt.Sprintf("%s: %s", ir.PkgFuncName(fn), reason))
		}
	}
	if len(lowered) == 0 {
		return 0, skippedCount, skippedDiags
	}

	// Stage 2 & 3: build CFG + frame struct for every lowered function.
	cfgs := make(map[*FuncInfo]*funcCFG, len(lowered))
	for _, info := range lowered {
		g := buildCFG(p, info)
		buildFrame(p, info, g)
		cfgs[info] = g
	}

	// Stage 4a: create F.coro and F.coro.func1 shells so mutual/self recursion resolves cleanly.
	for _, info := range lowered {
		p.createFuncShells(info)
	}

	// Stage 4b: emit F.coro.func1, F.coro, public wrapper F, and dynamic dispatch adapters.
	deadClo := make(map[*ir.Func]bool)
	escapedLoweredClo := make(map[*ir.Func]*bodyRewriter)
	for _, info := range lowered {
		g := cfgs[info]
		p.emitResumeBody(info, g, deadClo, escapedLoweredClo)
		p.rewritePublicWrapper(info)
		p.emitCallableAdapter(info)
	}
	// Rebind any lowered closure that escaped as a value inside a lowered parent
	// (or inside an unlowered intermediate closure) now that all public wrapper
	// bodies have been emitted.
	for clo, parentRW := range escapedLoweredClo {
		parentRW.rebindNestedClosure(clo)
	}
	for i := 0; i < len(p.postRebinds); i++ {
		p.postRebinds[i]()
	}

	// Closure rebinding determines which frames can outlive their task.
	for _, info := range lowered {
		p.emitFactoryBody(info)
	}

	// Stage 4c: emit synthetic package init registering dynamic callables.
	p.emitCallableInit(lowered)

	// Prune dead .gowrap/.deferwrap wrappers, cloned plain defer closures, and
	// non-escaping lowered closures whose parent function was lowered, so escape
	// analysis never walks stale ClosureVars pointing at moved parent locals.
	kept := p.Pkg.Funcs[:0]
	for _, fn := range p.Pkg.Funcs {
		if fn != nil {
			if deadClo[fn] || (isGoDeferWrapper(fn) && p.Lowered[fn.ClosureParent] != nil) {
				continue
			}
			if fn.OClosure != nil && p.Lowered[fn] != nil && p.Lowered[fn.ClosureParent] != nil && escapedLoweredClo[fn] == nil {
				continue
			}
		}
		kept = append(kept, fn)
	}
	p.Pkg.Funcs = kept

	return len(lowered), skippedCount, skippedDiags
}

func (p *Plan) createFuncShells(info *FuncInfo) {
	fn := info.Orig
	pos := fn.Pos()
	baseName := fn.Sym().Name

	// 1. State machine: func F.coro.func1(ctx unsafe.Pointer) uint8
	resumeSym := types.LocalPkg.Lookup(baseName + ".coro.func1")
	ctxField := types.NewField(pos, types.LocalPkg.Lookup("ctx"), types.Types[types.TUNSAFEPTR])
	retField := types.NewField(pos, nil, types.Types[types.TUINT8])
	resumeSig := types.NewSignature(nil, []*types.Field{ctxField}, []*types.Field{retField})
	resumeFn := ir.NewFunc(pos, pos, resumeSym, resumeSig)
	if fn.Dupok() {
		resumeFn.SetDupok(true)
	}
	typecheck.DeclFunc(resumeFn)
	typecheck.FinishFuncBody()
	info.ResumeFn = resumeFn

	// 2. Frame factory: func F.coro(caps..., recv?, params...) (unsafe.Pointer, func(unsafe.Pointer) uint8)
	facSym := types.LocalPkg.Lookup(baseName + ".coro")
	var facParams []*types.Field
	for i, cf := range info.CapFields {
		facParams = append(facParams, types.NewField(pos, types.LocalPkg.Lookup(fmt.Sprintf("c%d", i)), cf.Type))
	}
	for i, pf := range info.ParamFields {
		facParams = append(facParams, types.NewField(pos, types.LocalPkg.Lookup(fmt.Sprintf("p%d", i)), pf.Type))
	}
	resumeFuncType := types.NewSignature(nil,
		[]*types.Field{types.NewField(pos, nil, types.Types[types.TUNSAFEPTR])},
		[]*types.Field{types.NewField(pos, nil, types.Types[types.TUINT8])},
	)
	facResults := []*types.Field{
		types.NewField(pos, nil, types.Types[types.TUNSAFEPTR]),
		types.NewField(pos, nil, resumeFuncType),
	}
	facSig := types.NewSignature(nil, facParams, facResults)
	facFn := ir.NewFunc(pos, pos, facSym, facSig)
	if fn.Dupok() {
		facFn.SetDupok(true)
	}
	typecheck.DeclFunc(facFn)
	typecheck.FinishFuncBody()
	info.FactoryFn = facFn
}

func (p *Plan) emitFactoryBody(info *FuncInfo) {
	fac := info.FactoryFn
	pos := info.Orig.Pos()
	ir.WithFunc(fac, func() {
		var allocCall ir.Node
		if info.closureKeepsFrame {
			// A closure may still read this frame after coroReleaseFrame.
			// A zeroed, typed Go allocation has no coroFlagPooled.
			obj := typecheck.Expr(ir.NewUnaryExpr(pos, ir.ONEW, ir.TypeNode(info.FrameType)))
			allocCall = typecheck.ConvNop(obj, types.Types[types.TUNSAFEPTR])
		} else {
			allocCall = typecheck.Call(pos, typecheck.LookupRuntime("coroAlloc"), []ir.Node{
				reflectdata.TypePtrAt(pos, info.FrameType),
			}, false)
		}
		frameVar := newLocal(fac, pos, ".frame", types.Types[types.TUNSAFEPTR])
		fac.Body.Append(assignNode(pos, frameVar, allocCall))

		// f := (*FrameType)(frame)
		fptrType := types.NewPtr(info.FrameType)
		fVar := newLocal(fac, pos, ".f", fptrType)
		fac.Body.Append(assignNode(pos, fVar, typecheck.ConvNop(frameVar, fptrType)))

		// Populate captured vars and parameters.
		params := fac.Type().Params()
		pi := 0
		for _, cf := range info.CapFields {
			arg := params[pi].Nname.(*ir.Name)
			fac.Body.Append(assignNode(pos, fieldSel(pos, fVar, cf), arg))
			pi++
		}
		for _, pf := range info.ParamFields {
			arg := params[pi].Nname.(*ir.Name)
			fac.Body.Append(assignNode(pos, fieldSel(pos, fVar, pf), arg))
			pi++
		}

		// return frame, F.coro.func1
		ret := ir.NewReturnStmt(pos, []ir.Node{frameVar, info.ResumeFn.Nname})
		fac.Body.Append(typecheck.Stmt(ret))
		typecheck.Stmts(fac.Body)
	})
}

func (p *Plan) rewritePublicWrapper(info *FuncInfo) {
	fn := info.Orig
	pos := fn.Pos()
	fn.DiscardInlineBody()

	var body ir.Nodes
	ir.WithFunc(fn, func() {
		// Gather captures (if closure), receiver (if method), and regular params.
		var args []ir.Node
		for i, cv := range fn.ClosureVars {
			var a ir.Node = cv
			if i < len(info.CapByRef) && info.CapByRef[i] {
				a = typecheck.NodAddrAt(pos, cv)
			}
			args = append(args, a)
		}
		sig := fn.Type()
		if recv := sig.Recv(); recv != nil {
			args = append(args, ensureParamName(fn, pos, recv, ".recv"))
		}
		for i, param := range sig.Params() {
			args = append(args, ensureParamName(fn, pos, param, fmt.Sprintf(".p%d", i)))
		}

		// frame, resume := F.coro(args...)
		frameVar := newLocal(fn, pos, ".frame", types.Types[types.TUNSAFEPTR])
		resumeVar := newLocal(fn, pos, ".resume", info.FactoryFn.Type().Results()[1].Type)
		facCall := typecheck.Call(pos, info.FactoryFn.Nname, args, false)
		al := ir.NewAssignListStmt(pos, ir.OAS2, []ir.Node{frameVar, resumeVar}, []ir.Node{facCall})
		body.Append(typecheck.Stmt(al))

		// runtime.coroRunFrame(frame, resume)
		runCall := typecheck.Call(pos, typecheck.LookupRuntime("coroRunFrame"), []ir.Node{frameVar, resumeVar}, false)
		body.Append(typecheck.Stmt(runCall))

		// Copy return values out before coroReleaseFrame(frame).
		var retVals []ir.Node
		if len(info.ResFields) > 0 {
			fptrType := types.NewPtr(info.FrameType)
			fVar := newLocal(fn, pos, ".f", fptrType)
			body.Append(assignNode(pos, fVar, typecheck.ConvNop(frameVar, fptrType)))
			for i, rf := range info.ResFields {
				rv := newLocal(fn, pos, fmt.Sprintf(".r%d", i), rf.Type)
				body.Append(assignNode(pos, rv, fieldSel(pos, fVar, rf)))
				retVals = append(retVals, rv)
			}
		}

		// runtime.coroReleaseFrame(frame)
		relCall := typecheck.Call(pos, typecheck.LookupRuntime("coroReleaseFrame"), []ir.Node{frameVar}, false)
		body.Append(typecheck.Stmt(relCall))

		// return r0, r1, ...
		ret := ir.NewReturnStmt(pos, retVals)
		body.Append(typecheck.Stmt(ret))

		// Reset fn.Dcl to params/results + wrapper locals only (original locals now live in ResumeFn/Frame).
		var newDcl []*ir.Name
		for _, d := range fn.Dcl {
			if d.Class == ir.PPARAM || d.Class == ir.PPARAMOUT {
				newDcl = append(newDcl, d)
			}
		}
		for _, d := range fn.Dcl {
			if d.Class == ir.PAUTO && (strings.HasPrefix(d.Sym().Name, ".frame") ||
				strings.HasPrefix(d.Sym().Name, ".resume") ||
				strings.HasPrefix(d.Sym().Name, ".f") ||
				strings.HasPrefix(d.Sym().Name, ".r")) {
				newDcl = append(newDcl, d)
			}
		}
		fn.Dcl = newDcl
		fn.Body = body
		fn.SetHasDefer(false)
		typecheck.Stmts(fn.Body)
	})
}

func (p *Plan) emitResumeBody(info *FuncInfo, g *funcCFG, deadClo map[*ir.Func]bool, escapedLoweredClo map[*ir.Func]*bodyRewriter) {
	rf := info.ResumeFn
	pos := info.Orig.Pos()
	ir.WithFunc(rf, func() {
		ctxVar := rf.Type().Params()[0].Nname.(*ir.Name)
		fptrType := types.NewPtr(info.FrameType)
		fVar := newLocal(rf, pos, ".f", fptrType)
		rf.Body.Append(typecheck.Stmt(ir.NewDecl(pos, ir.ODCL, fVar)))
		rf.Body.Append(assignNode(pos, fVar, typecheck.ConvNop(ctxVar, fptrType)))

		rw := &bodyRewriter{
			plan:              p,
			info:              info,
			g:                 g,
			rf:                rf,
			ctxVar:            ctxVar,
			fVar:              fVar,
			stackLocs:         make(map[*ir.Name]*ir.Name),
			byRefCaps:         make(map[*ir.Name]*types.Field),
			deadClo:           deadClo,
			escapedLoweredClo: escapedLoweredClo,
		}
		for i, cv := range info.Orig.ClosureVars {
			if i < len(info.CapByRef) && info.CapByRef[i] {
				rw.byRefCaps[cv.Canonical()] = info.CapFields[i]
			}
		}
		for nm, fld := range info.BoxedVars {
			rw.byRefCaps[nm] = fld
		}

		// Create block labels.
		bbLabels := make([]*types.Sym, len(g.blocks))
		for i := range g.blocks {
			bbLabels[i] = types.LocalPkg.Lookup(fmt.Sprintf(".coro_bb%d", i))
		}

		// Dispatch switch on f._state.
		var cases []*ir.CaseClause
		for i, bb := range g.blocks {
			if i == 0 || bb.resumeState > 0 {
				stVal := uint64(bb.resumeState)
				br := ir.NewBranchStmt(pos, ir.OGOTO, bbLabels[i])
				cc := ir.NewCaseStmt(pos, []ir.Node{typecheck.Conv(ir.NewInt(pos, int64(stVal)), types.Types[types.TUINT32])}, []ir.Node{br})
				cases = append(cases, cc)
			}
		}
		cases = append(cases, ir.NewCaseStmt(pos, nil, []ir.Node{
			ir.NewReturnStmt(pos, []ir.Node{typecheck.Conv(ir.NewInt(pos, coroActComplete), types.Types[types.TUINT8])}),
		}))
		sw := ir.NewSwitchStmt(pos, fieldSel(pos, fVar, info.StateField), cases)
		rf.Body.Append(typecheck.Stmt(sw))

		// Emit each basic block.
		for i, bb := range g.blocks {
			rf.Body.Append(typecheck.Stmt(ir.NewLabelStmt(pos, bbLabels[i])))

			// Emit resume epilogue for suspension points that land on this block.
			if bb.resumeState > 0 {
				rw.emitResumeEpilogue(bb, g, bbLabels)
			}

			// Emit straight-line statements.
			for _, stmt := range bb.stmts {
				rw.emitStmt(stmt)
			}

			// Emit block terminator.
			rw.emitTerm(&bb.term, bbLabels)
		}

		// Trailing return complete (unreachable safety).
		rf.Body.Append(typecheck.Stmt(ir.NewReturnStmt(pos, []ir.Node{typecheck.Conv(ir.NewInt(pos, coroActComplete), types.Types[types.TUINT8])})))

		typecheck.Stmts(rf.Body)
	})
}

type bodyRewriter struct {
	plan              *Plan
	info              *FuncInfo
	g                 *funcCFG
	rf                *ir.Func
	ctxVar            *ir.Name
	fVar              *ir.Name
	stackLocs         map[*ir.Name]*ir.Name
	byRefCaps         map[*ir.Name]*types.Field
	deadClo           map[*ir.Func]bool
	escapedLoweredClo map[*ir.Func]*bodyRewriter
	tmpSeq            int
}

func (rw *bodyRewriter) emitResumeEpilogue(bb *basicBlock, g *funcCFG, bbLabels []*types.Sym) {
	// Find the predecessor block whose suspension terminator targets bb.
	for _, pred := range g.blocks {
		t := &pred.term
		if t.target != bb {
			continue
		}
		pos := t.pos
		switch t.kind {
		case termChanRecv:
			if t.dst != nil && t.elemTmp != nil {
				rw.rf.Body.Append(assignNode(pos, rw.rewriteNode(t.dst), rw.rewriteNode(t.elemTmp)))
			}
			if t.okDst != nil && g.chanOKField != nil {
				rw.rf.Body.Append(assignNode(pos, rw.rewriteNode(t.okDst), fieldSel(pos, rw.fVar, g.chanOKField)))
			}
		case termIO:
			// Call coroReadFinish / coroWriteFinish, then assign n and err.
			recv := rw.rewriteNode(t.ioRecv)
			finMethod := "coroReadFinish"
			if t.ioKind == ioFileWrite || t.ioKind == ioConnWrite {
				finMethod = "coroWriteFinish"
			}
			finCall := callStdlibIOMethod(pos, recv, t.ioKind, finMethod, []ir.Node{
				typecheck.NodAddrAt(pos, fieldSel(pos, rw.fVar, g.ioNField)),
				typecheck.NodAddrAt(pos, fieldSel(pos, rw.fVar, g.ioErrField)),
				fieldSel(pos, rw.fVar, g.ioDirectField),
				fieldSel(pos, rw.fVar, g.ioStatusField),
			})
			rw.rf.Body.Append(typecheck.Stmt(finCall))
			if t.ioNDst != nil {
				rw.rf.Body.Append(assignNode(pos, rw.rewriteNode(t.ioNDst), fieldSel(pos, rw.fVar, g.ioNField)))
			}
			if t.ioErrDst != nil {
				rw.rf.Body.Append(assignNode(pos, rw.rewriteNode(t.ioErrDst), fieldSel(pos, rw.fVar, g.ioErrField)))
			}
		case termIfaceIO:
			// Complete direct netpoll finish OR awaited user io.Reader/Writer child.
			var finBody ir.Nodes
			finFnVar := rw.emitCastFuncPtr(pos, &finBody, buildIfaceIOFinishType(pos), fieldSel(pos, rw.fVar, g.ioFinField))
			finCall := typecheck.Call(pos, finFnVar, []ir.Node{
				fieldSel(pos, rw.fVar, g.ioRawField),
				typecheck.NodAddrAt(pos, fieldSel(pos, rw.fVar, g.ioNField)),
				typecheck.NodAddrAt(pos, fieldSel(pos, rw.fVar, g.ioErrField)),
				fieldSel(pos, rw.fVar, g.ioDirectField),
				fieldSel(pos, rw.fVar, g.ioStatusField),
			}, false)
			finBody.Append(typecheck.Stmt(finCall))
			finBody.Append(assignNode(pos, fieldSel(pos, rw.fVar, g.ioFinField), ir.NewNilExpr(pos, types.Types[types.TUNSAFEPTR])))
			finBody.Append(assignNode(pos, fieldSel(pos, rw.fVar, g.ioRawField), ir.NewNilExpr(pos, types.Types[types.TUNSAFEPTR])))

			var childBody ir.Nodes
			resTypes := []*types.Type{types.Types[types.TINT], types.ErrorType}
			var copyBody ir.Nodes
			rcVar := rw.emitCastFuncPtr(pos, &copyBody, buildResCopierType(pos, resTypes), fieldSel(pos, rw.fVar, g.resCopyField))
			copyBody.Append(typecheck.Stmt(typecheck.Call(pos, rcVar, []ir.Node{
				fieldSel(pos, rw.fVar, g.awaitChildField),
				typecheck.NodAddrAt(pos, fieldSel(pos, rw.fVar, g.ioNField)),
				typecheck.NodAddrAt(pos, fieldSel(pos, rw.fVar, g.ioErrField)),
			}, false)))
			relOnly := []ir.Node{typecheck.Stmt(typecheck.Call(pos, typecheck.LookupRuntime("coroReleaseFrame"), []ir.Node{fieldSel(pos, rw.fVar, g.awaitChildField)}, false))}
			hasRC := typecheck.Expr(ir.NewBinaryExpr(pos, ir.ONE, fieldSel(pos, rw.fVar, g.resCopyField), ir.NewNilExpr(pos, types.Types[types.TUNSAFEPTR])))
			childBody.Append(typecheck.Stmt(ir.NewIfStmt(pos, hasRC, copyBody, relOnly)))
			childBody.Append(assignNode(pos, fieldSel(pos, rw.fVar, g.awaitChildField), ir.NewNilExpr(pos, types.Types[types.TUNSAFEPTR])))
			childBody.Append(assignNode(pos, fieldSel(pos, rw.fVar, g.resCopyField), ir.NewNilExpr(pos, types.Types[types.TUNSAFEPTR])))

			hasChild := typecheck.Expr(ir.NewBinaryExpr(pos, ir.ONE, fieldSel(pos, rw.fVar, g.awaitChildField), ir.NewNilExpr(pos, types.Types[types.TUNSAFEPTR])))
			elseIf := []ir.Node{typecheck.Stmt(ir.NewIfStmt(pos, hasChild, childBody, nil))}
			hasFin := typecheck.Expr(ir.NewBinaryExpr(pos, ir.ONE, fieldSel(pos, rw.fVar, g.ioFinField), ir.NewNilExpr(pos, types.Types[types.TUNSAFEPTR])))
			rw.rf.Body.Append(typecheck.Stmt(ir.NewIfStmt(pos, hasFin, finBody, elseIf)))

			if t.ioNDst != nil {
				rw.rf.Body.Append(assignNode(pos, rw.rewriteNode(t.ioNDst), fieldSel(pos, rw.fVar, g.ioNField)))
			}
			if t.ioErrDst != nil {
				rw.rf.Body.Append(assignNode(pos, rw.rewriteNode(t.ioErrDst), fieldSel(pos, rw.fVar, g.ioErrField)))
			}
		case termSync:
			recv := rw.rewriteNode(t.syncRecv)
			syncCall := callStdlibSyncMethod(pos, recv, t.syncKind, []ir.Node{
				rw.ctxVar,
				typecheck.NodAddrAt(pos, fieldSel(pos, rw.fVar, g.syncStField)),
			})
			rw.rf.Body.Append(typecheck.Stmt(ir.NewIfStmt(pos, syncCall, []ir.Node{rw.returnAction(pos, coroActWait)}, nil)))
		case termAccept:
			outAddr := typecheck.NodAddrAt(pos, rw.rewriteNode(t.acceptOutTmp))
			errAddr := typecheck.NodAddrAt(pos, rw.rewriteNode(t.acceptErrTmp))
			heldAddr := typecheck.NodAddrAt(pos, fieldSel(pos, rw.fVar, g.acceptHeldField))
			if t.acceptKind != acceptIface {
				recv := rw.rewriteNode(t.acceptRecv)
				accCall := callStdlibAcceptMethod(pos, recv, t.acceptKind, []ir.Node{
					rw.ctxVar, outAddr, errAddr, heldAddr,
				})
				rw.rf.Body.Append(typecheck.Stmt(ir.NewIfStmt(pos, accCall, []ir.Node{rw.returnAction(pos, coroActWait)}, nil)))
			} else {
				var stepBody ir.Nodes
				stepFnVar := rw.emitCastFuncPtr(pos, &stepBody, buildIfaceAcceptStepType(pos, t.acceptOutTmp.Type()), fieldSel(pos, rw.fVar, g.acceptStepField))
				stepCall := typecheck.Call(pos, stepFnVar, []ir.Node{
					fieldSel(pos, rw.fVar, g.acceptRawField), rw.ctxVar, outAddr, errAddr, heldAddr,
				}, false)
				stepBody.Append(typecheck.Stmt(ir.NewIfStmt(pos, stepCall, []ir.Node{rw.returnAction(pos, coroActWait)}, nil)))
				stepBody.Append(assignNode(pos, fieldSel(pos, rw.fVar, g.acceptStepField), ir.NewNilExpr(pos, types.Types[types.TUNSAFEPTR])))
				stepBody.Append(assignNode(pos, fieldSel(pos, rw.fVar, g.acceptRawField), ir.NewNilExpr(pos, types.Types[types.TUNSAFEPTR])))

				var childBody ir.Nodes
				resTypes := []*types.Type{t.acceptOutTmp.Type(), t.acceptErrTmp.Type()}
				var copyBody ir.Nodes
				rcVar := rw.emitCastFuncPtr(pos, &copyBody, buildResCopierType(pos, resTypes), fieldSel(pos, rw.fVar, g.resCopyField))
				copyBody.Append(typecheck.Stmt(typecheck.Call(pos, rcVar, []ir.Node{
					fieldSel(pos, rw.fVar, g.awaitChildField), outAddr, errAddr,
				}, false)))
				relOnly := []ir.Node{typecheck.Stmt(typecheck.Call(pos, typecheck.LookupRuntime("coroReleaseFrame"), []ir.Node{fieldSel(pos, rw.fVar, g.awaitChildField)}, false))}
				hasRC := typecheck.Expr(ir.NewBinaryExpr(pos, ir.ONE, fieldSel(pos, rw.fVar, g.resCopyField), ir.NewNilExpr(pos, types.Types[types.TUNSAFEPTR])))
				childBody.Append(typecheck.Stmt(ir.NewIfStmt(pos, hasRC, copyBody, relOnly)))
				childBody.Append(assignNode(pos, fieldSel(pos, rw.fVar, g.awaitChildField), ir.NewNilExpr(pos, types.Types[types.TUNSAFEPTR])))
				childBody.Append(assignNode(pos, fieldSel(pos, rw.fVar, g.resCopyField), ir.NewNilExpr(pos, types.Types[types.TUNSAFEPTR])))

				hasChild := typecheck.Expr(ir.NewBinaryExpr(pos, ir.ONE, fieldSel(pos, rw.fVar, g.awaitChildField), ir.NewNilExpr(pos, types.Types[types.TUNSAFEPTR])))
				elseIf := []ir.Node{typecheck.Stmt(ir.NewIfStmt(pos, hasChild, childBody, nil))}
				hasStep := typecheck.Expr(ir.NewBinaryExpr(pos, ir.ONE, fieldSel(pos, rw.fVar, g.acceptStepField), ir.NewNilExpr(pos, types.Types[types.TUNSAFEPTR])))
				rw.rf.Body.Append(typecheck.Stmt(ir.NewIfStmt(pos, hasStep, stepBody, elseIf)))
			}
			if t.acceptOutDst != nil {
				rw.rf.Body.Append(assignNode(pos, rw.rewriteNode(t.acceptOutDst), rw.rewriteNode(t.acceptOutTmp)))
			}
			if t.acceptErrDst != nil {
				rw.rf.Body.Append(assignNode(pos, rw.rewriteNode(t.acceptErrDst), rw.rewriteNode(t.acceptErrTmp)))
			}
		case termAwait:
			// Copy callee return values from childFrame, then release childFrame.
			calleeInfo := rw.plan.Lowered[t.awaitCallee]
			childPtr := fieldSel(pos, rw.fVar, g.awaitChildField)
			if len(calleeInfo.ResFields) > 0 && len(t.awaitDsts) > 0 {
				cfType := types.NewPtr(calleeInfo.FrameType)
				cfVar := newLocal(rw.rf, pos, fmt.Sprintf(".cf%d", rw.tmpSeq), cfType)
				rw.tmpSeq++
				rw.rf.Body.Append(assignNode(pos, cfVar, typecheck.ConvNop(childPtr, cfType)))
				for idx, dst := range t.awaitDsts {
					if dst != nil && !ir.IsBlank(dst) && idx < len(calleeInfo.ResFields) {
						rw.rf.Body.Append(assignNode(pos, rw.rewriteNode(dst), fieldSel(pos, cfVar, calleeInfo.ResFields[idx])))
					}
				}
			}
			relCall := typecheck.Call(pos, typecheck.LookupRuntime("coroReleaseFrame"), []ir.Node{childPtr}, false)
			rw.rf.Body.Append(typecheck.Stmt(relCall))
			rw.rf.Body.Append(assignNode(pos, fieldSel(pos, rw.fVar, g.awaitChildField), ir.NewNilExpr(pos, types.Types[types.TUNSAFEPTR])))
		case termDynAwait:
			sig := t.dynCall.Fun.Type()
			resFields := sig.Results()
			var childBody ir.Nodes
			if len(resFields) > 0 {
				resTypes := make([]*types.Type, len(resFields))
				for i, rf := range resFields {
					resTypes[i] = rf.Type
				}
				var copyBody ir.Nodes
				rcVar := rw.emitCastFuncPtr(pos, &copyBody, buildResCopierType(pos, resTypes), fieldSel(pos, rw.fVar, g.resCopyField))
				rcArgs := make([]ir.Node, 0, 1+len(resFields))
				rcArgs = append(rcArgs, fieldSel(pos, rw.fVar, g.awaitChildField))
				for i, rt := range resTypes {
					if i < len(t.dynResTmps) && t.dynResTmps[i] != nil {
						rcArgs = append(rcArgs, typecheck.NodAddrAt(pos, rw.rewriteNode(t.dynResTmps[i])))
					} else {
						rcArgs = append(rcArgs, ir.NewNilExpr(pos, types.NewPtr(rt)))
					}
				}
				copyBody.Append(typecheck.Stmt(typecheck.Call(pos, rcVar, rcArgs, false)))
				relOnly := []ir.Node{typecheck.Stmt(typecheck.Call(pos, typecheck.LookupRuntime("coroReleaseFrame"), []ir.Node{fieldSel(pos, rw.fVar, g.awaitChildField)}, false))}
				hasRC := typecheck.Expr(ir.NewBinaryExpr(pos, ir.ONE, fieldSel(pos, rw.fVar, g.resCopyField), ir.NewNilExpr(pos, types.Types[types.TUNSAFEPTR])))
				childBody.Append(typecheck.Stmt(ir.NewIfStmt(pos, hasRC, copyBody, relOnly)))
			} else {
				childBody.Append(typecheck.Stmt(typecheck.Call(pos, typecheck.LookupRuntime("coroReleaseFrame"), []ir.Node{fieldSel(pos, rw.fVar, g.awaitChildField)}, false)))
			}
			childBody.Append(assignNode(pos, fieldSel(pos, rw.fVar, g.awaitChildField), ir.NewNilExpr(pos, types.Types[types.TUNSAFEPTR])))
			childBody.Append(assignNode(pos, fieldSel(pos, rw.fVar, g.resCopyField), ir.NewNilExpr(pos, types.Types[types.TUNSAFEPTR])))

			hasChild := typecheck.Expr(ir.NewBinaryExpr(pos, ir.ONE, fieldSel(pos, rw.fVar, g.awaitChildField), ir.NewNilExpr(pos, types.Types[types.TUNSAFEPTR])))
			rw.rf.Body.Append(typecheck.Stmt(ir.NewIfStmt(pos, hasChild, childBody, nil)))
			for i, dst := range t.dynDsts {
				if dst != nil && !ir.IsBlank(dst) && i < len(t.dynResTmps) && t.dynResTmps[i] != nil {
					rw.rf.Body.Append(assignNode(pos, rw.rewriteNode(dst), rw.rewriteNode(t.dynResTmps[i])))
				}
			}
		case termSelect:
			// Switch on f._selI to save ok flag (if needed) and jump to chosen
			// case body, where LHS operands and writes run per Go spec.
			var cases []*ir.CaseClause
			for idx, c := range t.selCases {
				var cBody ir.Nodes
				if !c.isSend && c.okTmp != nil {
					cBody.Append(assignNode(pos, rw.rewriteNode(c.okTmp), fieldSel(pos, rw.fVar, g.selOKField)))
				}
				cBody.Append(ir.NewBranchStmt(pos, ir.OGOTO, bbLabels[c.bodyBB.id]))
				cases = append(cases, ir.NewCaseStmt(pos, []ir.Node{ir.NewInt(pos, int64(idx))}, cBody))
			}
			if t.hasDefault && t.defaultBB != nil {
				cases = append(cases, ir.NewCaseStmt(pos, nil, []ir.Node{
					ir.NewBranchStmt(pos, ir.OGOTO, bbLabels[t.defaultBB.id]),
				}))
			} else {
				cases = append(cases, ir.NewCaseStmt(pos, nil, []ir.Node{
					rw.returnAction(pos, coroActComplete),
				}))
			}
			sw := ir.NewSwitchStmt(pos, fieldSel(pos, rw.fVar, g.selChosenField), cases)
			rw.rf.Body.Append(typecheck.Stmt(sw))
		}
		return
	}
}

func (rw *bodyRewriter) emitBoxInit(pos src.XPos, fld *types.Field) ir.Node {
	obj := typecheck.Expr(ir.NewUnaryExpr(pos, ir.ONEW, ir.TypeNode(fld.Type.Elem())))
	return assignNode(pos, fieldSel(pos, rw.fVar, fld), obj)
}

func (rw *bodyRewriter) emitStmt(stmt ir.Node) {
	if stmt == nil {
		return
	}
	switch stmt.Op() {
	case ir.ODCL:
		dcl := stmt.(*ir.Decl)
		c := dcl.X.Canonical()
		if fld := rw.info.BoxedVars[c]; fld != nil {
			rw.rf.Body.Append(rw.emitBoxInit(dcl.Pos(), fld))
			return
		}
		if rw.info.VarFields[c] != nil {
			return // frame-resident; no stack ODCL needed
		}
		dcl.X = rw.mapStackLocal(c)
		rw.rf.Body.Append(dcl)
		return
	case ir.OGO:
		rw.emitGoStmt(stmt.(*ir.GoDeferStmt))
		return
	case ir.ODEFER:
		rw.emitDeferStmt(stmt.(*ir.GoDeferStmt))
		return
	}
	rw.rf.Body.Append(typecheck.Stmt(rw.rewriteNode(stmt)))
}

func isStaticFuncName(n ir.Node) bool {
	nm, ok := n.(*ir.Name)
	return ok && nm.Class == ir.PFUNC
}

func isGoDeferWrapper(fn *ir.Func) bool {
	if fn == nil || !fn.Wrapper() || fn.Sym() == nil {
		return false
	}
	name := fn.Sym().Name
	return strings.Contains(name, ".gowrap") || strings.Contains(name, ".deferwrap")
}

func isUnwrappableGoDeferWrapper(fn *ir.Func) bool {
	if !isGoDeferWrapper(fn) || len(fn.Body) != 1 {
		return false
	}
	_, ok := fn.Body[0].(*ir.CallExpr)
	return ok
}

// unwrapGoDeferCall peels off the synthetic zero-arg .gowrap/.deferwrap closure
// produced by typecheck.tcGoDefer, restoring the original call with outer vars
// already evaluated in the statement's Init list.
func unwrapGoDeferCall(call *ir.CallExpr) *ir.CallExpr {
	if call == nil || call.Op() != ir.OCALLFUNC {
		return call
	}
	cloExpr, ok := call.Fun.(*ir.ClosureExpr)
	if !ok || !isGoDeferWrapper(cloExpr.Func) {
		return call
	}
	wfn := cloExpr.Func
	if len(wfn.Body) != 1 {
		return call
	}
	inner, ok := wfn.Body[0].(*ir.CallExpr)
	if !ok || inner.Fun == nil || (inner.Op() != ir.OCALLFUNC && inner.Op() != ir.OCALLMETH && inner.Op() != ir.OCALLINTER) {
		return call
	}
	capMap := make(map[*ir.Name]ir.Node, len(wfn.ClosureVars))
	for _, cv := range wfn.ClosureVars {
		if cv.Outer != nil {
			capMap[cv.Canonical()] = cv.Outer
		}
	}
	clone := ir.Copy(inner).(*ir.CallExpr)
	var subst func(ir.Node) ir.Node
	subst = func(n ir.Node) ir.Node {
		if n == nil {
			return nil
		}
		if nm, ok := n.(*ir.Name); ok {
			if outer, found := capMap[nm.Canonical()]; found {
				return outer
			}
			return nm
		}
		cp := ir.Copy(n)
		ir.EditChildrenWithHidden(cp, subst)
		return cp
	}
	ir.EditChildrenWithHidden(clone, subst)
	return clone
}

func (rw *bodyRewriter) emitGoStmt(goSt *ir.GoDeferStmt) {
	pos := goSt.Pos()
	call, ok := goSt.Call.(*ir.CallExpr)
	if !ok {
		// Unlikely non-CallExpr; fall back to ordinary go.
		rw.rf.Body.Append(typecheck.Stmt(rw.rewriteNode(goSt)))
		return
	}
	call = unwrapGoDeferCall(call)

	// 1. Direct static lowered callee (function, method, or direct closure literal).
	if callee := rw.g.isLoweredCallee(call); callee != nil {
		calleeInfo := rw.plan.Lowered[callee]
		args := rw.rewriteCalleeArgs(call, callee, false)
		frameVar := newLocal(rw.rf, pos, fmt.Sprintf(".sf%d", rw.tmpSeq), types.Types[types.TUNSAFEPTR])
		resVar := newLocal(rw.rf, pos, fmt.Sprintf(".sr%d", rw.tmpSeq), calleeInfo.FactoryFn.Type().Results()[1].Type)
		rw.tmpSeq++
		facCall := typecheck.Call(pos, calleeInfo.FactoryFn.Nname, args, false)
		al := ir.NewAssignListStmt(pos, ir.OAS2, []ir.Node{frameVar, resVar}, []ir.Node{facCall})
		rw.rf.Body.Append(typecheck.Stmt(al))
		spawnCall := typecheck.Call(pos, typecheck.LookupRuntime("coroSpawnFrame"), []ir.Node{rw.ctxVar, frameVar, resVar}, false)
		rw.rf.Body.Append(typecheck.Stmt(spawnCall))
		return
	}

	// 2. Dynamic interface method call: `go iface.M(args...)`.
	if call.Op() == ir.OCALLINTER && !call.IsDDD && !call.Fun.Type().IsVariadic() {
		rw.emitDynamicInterfaceGo(pos, call)
		return
	}

	// 3. Dynamic function value or cross-package static function call: `go fn(args...)`.
	if call.Op() == ir.OCALLFUNC && !call.IsDDD && !call.Fun.Type().IsVariadic() && !call.Fun.Type().HasShape() {
		switch fn := call.Fun.(type) {
		case *ir.Name:
			if fn.Class != ir.PFUNC {
				rw.emitDynamicFuncGo(pos, call)
				return
			}
			if fn.Sym() != nil && fn.Sym().Pkg != nil && fn.Sym().Pkg != types.LocalPkg && isEligibleExternalPkg(fn.Sym().Pkg.Path) {
				rw.emitDynamicFuncGo(pos, call)
				return
			}
		case *ir.ClosureExpr:
			// local non-lowered closure -> fall through to ordinary go
		default:
			if sel, ok := call.Fun.(*ir.SelectorExpr); ok && sel.Op() == ir.OMETHEXPR {
				// Fixed cross-package method call: `go T.M(recv, args...)`.
				if !call.IsDDD && len(call.Args) >= 1 && len(call.Args) == len(call.Fun.Type().Params()) {
					recvT := call.Fun.Type().Params()[0].Type
					baseT := recvT
					if baseT != nil && baseT.IsPtr() {
						baseT = baseT.Elem()
					}
					if baseT != nil && !baseT.IsInterface() && !baseT.HasShape() &&
						baseT.Sym() != nil && baseT.Sym().Pkg != nil && baseT.Sym().Pkg != types.LocalPkg &&
						isEligibleExternalPkg(baseT.Sym().Pkg.Path) {
						rw.emitCrossPkgMethodGo(pos, call)
						return
					}
				}
			} else {
				rw.emitDynamicFuncGo(pos, call)
				return
			}
		}
	}

	// 4. Cross-package method call: `go x.Method(args...)`.
	if call.Op() == ir.OCALLMETH && !call.IsDDD && !call.Fun.Type().IsVariadic() && !call.Fun.Type().HasShape() {
		if sel, ok := call.Fun.(*ir.SelectorExpr); ok && sel.Op() == ir.ODOTMETH && sel.X != nil && sel.X.Type() != nil {
			baseT := sel.X.Type()
			if baseT.IsPtr() {
				baseT = baseT.Elem()
			}
			if baseT != nil && baseT.Sym() != nil && baseT.Sym().Pkg != nil && baseT.Sym().Pkg != types.LocalPkg &&
				!baseT.HasShape() && isEligibleExternalPkg(baseT.Sym().Pkg.Path) {
				rw.emitCrossPkgMethodGo(pos, call)
				return
			}
		}
	}

	// 5. Unlowered static callee (e.g. skipped cgo worker or plain helper): spawn via ordinary go.
	rw.emitOpaqueGo(pos, call)
}

func (rw *bodyRewriter) emitOpaqueGo(pos src.XPos, call *ir.CallExpr) {
	// Evaluate receiver / function / arguments now (Go spec), capture in a zero-arg closure, call coroSpawnOpaque.
	var callExpr *ir.CallExpr
	rwCall := rw.rewriteNode(call).(*ir.CallExpr)
	var evalArgs []ir.Node
	for i, a := range rwCall.Args {
		tmp := newLocal(rw.rf, pos, fmt.Sprintf(".ga%d_%d", rw.tmpSeq, i), a.Type())
		rw.rf.Body.Append(typecheck.Stmt(ir.NewDecl(pos, ir.ODCL, tmp)))
		rw.rf.Body.Append(assignNode(pos, tmp, a))
		evalArgs = append(evalArgs, tmp)
	}
	var fnNode ir.Node = rwCall.Fun
	if sel, ok := rwCall.Fun.(*ir.SelectorExpr); ok && (sel.Op() == ir.ODOTMETH || sel.Op() == ir.ODOTINTER) {
		rtmp := newLocal(rw.rf, pos, fmt.Sprintf(".gr%d", rw.tmpSeq), sel.X.Type())
		rw.rf.Body.Append(typecheck.Stmt(ir.NewDecl(pos, ir.ODCL, rtmp)))
		rw.rf.Body.Append(assignNode(pos, rtmp, sel.X))
		selCopy := ir.NewSelectorExpr(pos, sel.Op(), rtmp, sel.Sel)
		selCopy.Selection = sel.Selection
		selCopy.SetType(sel.Type())
		selCopy.SetTypecheck(1)
		fnNode = selCopy
	} else if !isStaticFuncName(rwCall.Fun) {
		ftmp := newLocal(rw.rf, pos, fmt.Sprintf(".gf%d", rw.tmpSeq), rwCall.Fun.Type())
		rw.rf.Body.Append(typecheck.Stmt(ir.NewDecl(pos, ir.ODCL, ftmp)))
		rw.rf.Body.Append(assignNode(pos, ftmp, rwCall.Fun))
		fnNode = ftmp
	}
	rw.tmpSeq++

	thunk := rw.makeZeroArgThunk(pos, func(clo *ir.Func) {
		var cArgs []ir.Node
		for _, a := range evalArgs {
			cArgs = append(cArgs, ir.NewClosureVar(pos, clo, a.(*ir.Name)))
		}
		var cFun ir.Node = fnNode
		if nm, ok := fnNode.(*ir.Name); ok && nm.Class == ir.PAUTO {
			cFun = ir.NewClosureVar(pos, clo, nm)
		} else if sel, ok := fnNode.(*ir.SelectorExpr); ok {
			if rnm, ok := sel.X.(*ir.Name); ok && rnm.Class == ir.PAUTO {
				sel2 := ir.NewSelectorExpr(pos, sel.Op(), ir.NewClosureVar(pos, clo, rnm), sel.Sel)
				sel2.Selection = sel.Selection
				sel2.SetType(sel.Type())
				sel2.SetTypecheck(1)
				cFun = sel2
			}
		}
		callExpr = typecheck.Call(pos, cFun, cArgs, rwCall.IsDDD).(*ir.CallExpr)
		clo.Body.Append(typecheck.Stmt(callExpr))
	})
	thunkCall := typecheck.Call(pos, thunk, nil, false)
	rw.rf.Body.Append(typecheck.Stmt(ir.NewGoDeferStmt(pos, ir.OGO, thunkCall)))
}

func (rw *bodyRewriter) emitDeferStmt(defSt *ir.GoDeferStmt) {
	pos := defSt.Pos()
	call, ok := defSt.Call.(*ir.CallExpr)
	if !ok {
		return
	}
	call = unwrapGoDeferCall(call)

	// 1. Lowered coroutine callee (including suspending deferred closure literal!).
	if callee := rw.g.isLoweredCallee(call); callee != nil {
		calleeInfo := rw.plan.Lowered[callee]
		args := rw.rewriteCalleeArgs(call, callee, rw.plan.deferCoroDoesNotLeakByRef(callee))
		frameVar := newLocal(rw.rf, pos, fmt.Sprintf(".df%d", rw.tmpSeq), types.Types[types.TUNSAFEPTR])
		resVar := newLocal(rw.rf, pos, fmt.Sprintf(".dr%d", rw.tmpSeq), calleeInfo.FactoryFn.Type().Results()[1].Type)
		rw.tmpSeq++
		facCall := typecheck.Call(pos, calleeInfo.FactoryFn.Nname, args, false)
		al := ir.NewAssignListStmt(pos, ir.OAS2, []ir.Node{frameVar, resVar}, []ir.Node{facCall})
		rw.rf.Body.Append(typecheck.Stmt(al))
		dc := typecheck.Call(pos, typecheck.LookupRuntime("coroDeferCoro"), []ir.Node{rw.ctxVar, frameVar, resVar}, false)
		rw.rf.Body.Append(typecheck.Stmt(dc))
		return
	}

	// 2. Direct plain deferred closure literal `defer func(params...) { ... }(args...)`
	//    Rewrite direct recover() inside it to runtime.coroRecover(ctx)!
	if cloExpr, ok := call.Fun.(*ir.ClosureExpr); ok && cloExpr.Func != nil {
		origClo := cloExpr.Func
		rw.deadClo[origClo] = true
		// Evaluate arguments at defer site per Go spec.
		var evalArgs []*ir.Name
		for i, a := range call.Args {
			ra := rw.rewriteNode(a)
			tmp := newLocal(rw.rf, pos, fmt.Sprintf(".da%d_%d", rw.tmpSeq, i), a.Type())
			rw.rf.Body.Append(typecheck.Stmt(ir.NewDecl(pos, ir.ODCL, tmp)))
			rw.rf.Body.Append(assignNode(pos, tmp, ra))
			evalArgs = append(evalArgs, tmp)
		}
		// Snapshot any loop-boxed outer vars captured by origClo at defer site
		// so subsequent iterations' f._box = new(T) do not overwrite earlier defers.
		boxedTemps := make(map[*ir.Name]*ir.Name)
		for _, cv := range origClo.ClosureVars {
			if cv.Outer != nil && cv.Outer.Curfn == rw.info.Orig {
				oc := cv.Outer.Canonical()
				if fld := rw.info.BoxedVars[oc]; fld != nil {
					if _, exists := boxedTemps[oc]; !exists {
						ptmp := newLocal(rw.rf, pos, fmt.Sprintf(".db%d", rw.tmpSeq), fld.Type)
						rw.tmpSeq++
						rw.rf.Body.Append(typecheck.Stmt(ir.NewDecl(pos, ir.ODCL, ptmp)))
						rw.rf.Body.Append(assignNode(pos, ptmp, fieldSel(pos, rw.fVar, fld)))
						boxedTemps[oc] = ptmp
					}
				}
			}
		}
		// Fast path: zero-closure static defer function when origClo takes no
		// args, has no loop-boxed snapshots, has no deeper nested closures, and
		// captures only frame-resident variables. Passes ctx via coroDefer1.
		canStatic := len(call.Args) == 0 && len(boxedTemps) == 0 && !isGoDeferWrapper(origClo)
		if canStatic {
			for _, cv := range origClo.ClosureVars {
				if cv.Outer == nil || cv.Outer.Curfn != rw.info.Orig || rw.info.VarFields[cv.Outer.Canonical()] == nil {
					canStatic = false
					break
				}
			}
		}
		if canStatic {
			ir.VisitList(origClo.Body, func(n ir.Node) {
				if _, ok := n.(*ir.ClosureExpr); ok {
					canStatic = false
				}
			})
		}
		if canStatic {
			rw.plan.deferFnSeq++
			dsym := types.LocalPkg.Lookup(fmt.Sprintf("%s.coro.defer%d", rw.info.Orig.Sym().Name, rw.plan.deferFnSeq))
			dSig := types.NewSignature(nil, []*types.Field{
				types.NewField(pos, types.LocalPkg.Lookup("ctx"), types.Types[types.TUNSAFEPTR]),
			}, nil)
			dfn := ir.NewFunc(pos, pos, dsym, dSig)
			if rw.info.Orig.Dupok() {
				dfn.SetDupok(true)
			}
			typecheck.DeclFunc(dfn)
			ir.WithFunc(dfn, func() {
				dCtx := dSig.Params()[0].Nname.(*ir.Name)
				fptrType := types.NewPtr(rw.info.FrameType)
				dF := newLocal(dfn, pos, ".f", fptrType)
				dfn.Body.Append(typecheck.Stmt(ir.NewDecl(pos, ir.ODCL, dF)))
				dfn.Body.Append(assignNode(pos, dF, typecheck.ConvNop(dCtx, fptrType)))
				cloRW := &nestedClosureRewriter{
					parentRW:    rw,
					clo:         dfn,
					ctxCap:      dCtx,
					fCap:        dF,
					paramMap:    make(map[*ir.Name]ir.Node),
					localMap:    make(map[*ir.Name]*ir.Name),
					rewriteRecv: true,
				}
				for _, s := range origClo.Body {
					dfn.Body.Append(typecheck.Stmt(cloRW.rewrite(s)))
				}
				typecheck.Stmts(dfn.Body)
			})
			typecheck.FinishFuncBody()
			dc := typecheck.Call(pos, typecheck.LookupRuntime("coroDefer1"), []ir.Node{rw.ctxVar, dfn.Nname, rw.ctxVar}, false)
			rw.rf.Body.Append(typecheck.Stmt(dc))
			return
		}
		rw.tmpSeq++
		thunk := rw.makeZeroArgThunk(pos, func(clo *ir.Func) {
			ctxCap := ir.NewClosureVar(pos, clo, rw.ctxVar)
			fCap := ir.NewClosureVar(pos, clo, rw.fVar)
			// Bind original closure parameters from captured evalArgs.
			paramMap := make(map[*ir.Name]ir.Node)
			for i, p := range origClo.Type().Params() {
				if p.Nname != nil && i < len(evalArgs) {
					paramMap[p.Nname.(*ir.Name).Canonical()] = ir.NewClosureVar(pos, clo, evalArgs[i])
				}
			}
			boxedCaps := make(map[*ir.Name]*ir.Name, len(boxedTemps))
			for oc, ptmp := range boxedTemps {
				boxedCaps[oc] = ir.NewClosureVar(pos, clo, ptmp)
			}
			// Rebind captures from outer lowered func to fCap.<field>.
			cloRW := &nestedClosureRewriter{
				parentRW:    rw,
				clo:         clo,
				ctxCap:      ctxCap,
				fCap:        fCap,
				paramMap:    paramMap,
				boxedCaps:   boxedCaps,
				localMap:    make(map[*ir.Name]*ir.Name),
				rewriteRecv: !isGoDeferWrapper(origClo),
			}
			for _, s := range origClo.Body {
				clo.Body.Append(typecheck.Stmt(cloRW.rewrite(s)))
			}
		})
		dc := typecheck.Call(pos, typecheck.LookupRuntime("coroDefer"), []ir.Node{rw.ctxVar, thunk}, false)
		rw.rf.Body.Append(typecheck.Stmt(dc))
		return
	}

	// 3. Plain function/method/interface call: evaluate receiver & args now, wrap in thunk, push coroDefer.
	rwCall := rw.rewriteNode(call).(*ir.CallExpr)

	// 3a. Fast path: zero-arg, zero-result `defer f()` (e.g. `defer cancel()`) —
	// pass f directly to runtime.coroDefer with zero closure allocation!
	if len(rwCall.Args) == 0 && !rwCall.IsDDD && rwCall.Op() == ir.OCALLFUNC &&
		rwCall.Fun != nil && rwCall.Fun.Type() != nil &&
		rwCall.Fun.Type().NumParams() == 0 && rwCall.Fun.Type().NumResults() == 0 {
		ftmp := newLocal(rw.rf, pos, fmt.Sprintf(".df%d", rw.tmpSeq), rwCall.Fun.Type())
		rw.tmpSeq++
		rw.rf.Body.Append(typecheck.Stmt(ir.NewDecl(pos, ir.ODCL, ftmp)))
		rw.rf.Body.Append(assignNode(pos, ftmp, rwCall.Fun))
		dc := typecheck.Call(pos, typecheck.LookupRuntime("coroDefer"), []ir.Node{rw.ctxVar, ftmp}, false)
		rw.rf.Body.Append(typecheck.Stmt(dc))
		return
	}

	// 3b. Fast path: zero-arg pointer-receiver method `defer x.M()` (e.g.
	// `defer mu.Unlock()`, `defer wg.Done()`, `defer conn.Close()`) — use a
	// cached static adapter `func(p unsafe.Pointer) { (*T)(p).M() }` with
	// runtime.coroDefer1 for zero closure allocation!
	if len(rwCall.Args) == 0 && !rwCall.IsDDD && rwCall.Op() == ir.OCALLMETH {
		if sel, ok := rwCall.Fun.(*ir.SelectorExpr); ok && sel.Op() == ir.ODOTMETH &&
			sel.X != nil && sel.X.Type() != nil && sel.X.Type().IsPtr() && !sel.X.Type().HasShape() &&
			sel.Selection != nil && sel.Selection.Type != nil && sel.Selection.Type.Recv() != nil &&
			sel.Selection.Type.Recv().Type.IsPtr() {
			rtmp := newLocal(rw.rf, pos, fmt.Sprintf(".dr%d", rw.tmpSeq), sel.X.Type())
			rw.tmpSeq++
			rw.rf.Body.Append(typecheck.Stmt(ir.NewDecl(pos, ir.ODCL, rtmp)))
			rw.rf.Body.Append(assignNode(pos, rtmp, sel.X))
			adp := rw.plan.getOrMakeDeferMethAdapter(pos, sel)
			dc := typecheck.Call(pos, typecheck.LookupRuntime("coroDefer1"), []ir.Node{
				rw.ctxVar,
				adp.Nname,
				typecheck.ConvNop(rtmp, types.Types[types.TUNSAFEPTR]),
			}, false)
			rw.rf.Body.Append(typecheck.Stmt(dc))
			return
		}
	}

	var evalArgs []*ir.Name
	for i, a := range rwCall.Args {
		tmp := newLocal(rw.rf, pos, fmt.Sprintf(".da%d_%d", rw.tmpSeq, i), a.Type())
		rw.rf.Body.Append(typecheck.Stmt(ir.NewDecl(pos, ir.ODCL, tmp)))
		rw.rf.Body.Append(assignNode(pos, tmp, a))
		evalArgs = append(evalArgs, tmp)
	}
	var fnNode ir.Node = rwCall.Fun
	if sel, ok := rwCall.Fun.(*ir.SelectorExpr); ok && (sel.Op() == ir.ODOTMETH || sel.Op() == ir.ODOTINTER) {
		rtmp := newLocal(rw.rf, pos, fmt.Sprintf(".dr%d", rw.tmpSeq), sel.X.Type())
		rw.rf.Body.Append(typecheck.Stmt(ir.NewDecl(pos, ir.ODCL, rtmp)))
		rw.rf.Body.Append(assignNode(pos, rtmp, sel.X))
		selCopy := ir.NewSelectorExpr(pos, sel.Op(), rtmp, sel.Sel)
		selCopy.Selection = sel.Selection
		selCopy.SetType(sel.Type())
		selCopy.SetTypecheck(1)
		fnNode = selCopy
	} else if !isStaticFuncName(rwCall.Fun) {
		ftmp := newLocal(rw.rf, pos, fmt.Sprintf(".df%d", rw.tmpSeq), rwCall.Fun.Type())
		rw.rf.Body.Append(typecheck.Stmt(ir.NewDecl(pos, ir.ODCL, ftmp)))
		rw.rf.Body.Append(assignNode(pos, ftmp, rwCall.Fun))
		fnNode = ftmp
	}
	rw.tmpSeq++

	thunk := rw.makeZeroArgThunk(pos, func(clo *ir.Func) {
		var cArgs []ir.Node
		for _, a := range evalArgs {
			cArgs = append(cArgs, ir.NewClosureVar(pos, clo, a))
		}
		var cFun ir.Node = fnNode
		if nm, ok := fnNode.(*ir.Name); ok && nm.Class == ir.PAUTO {
			cFun = ir.NewClosureVar(pos, clo, nm)
		} else if sel, ok := fnNode.(*ir.SelectorExpr); ok {
			if rnm, ok := sel.X.(*ir.Name); ok && rnm.Class == ir.PAUTO {
				sel2 := ir.NewSelectorExpr(pos, sel.Op(), ir.NewClosureVar(pos, clo, rnm), sel.Sel)
				sel2.Selection = sel.Selection
				sel2.SetType(sel.Type())
				sel2.SetTypecheck(1)
				cFun = sel2
			}
		}
		ce := typecheck.Call(pos, cFun, cArgs, rwCall.IsDDD)
		clo.Body.Append(typecheck.Stmt(ce))
	})
	dc := typecheck.Call(pos, typecheck.LookupRuntime("coroDefer"), []ir.Node{rw.ctxVar, thunk}, false)
	rw.rf.Body.Append(typecheck.Stmt(dc))
}

func (p *Plan) getOrMakeDeferMethAdapter(pos src.XPos, sel *ir.SelectorExpr) *ir.Func {
	if p.deferMethAdps == nil {
		p.deferMethAdps = make(map[deferMethKey]*ir.Func)
	}
	key := deferMethKey{recv: sel.X.Type(), sel: sel.Sel}
	if fn, ok := p.deferMethAdps[key]; ok {
		return fn
	}
	p.deferFnSeq++
	sym := types.LocalPkg.Lookup(fmt.Sprintf(".coro.defermeth%d", p.deferFnSeq))
	sig := types.NewSignature(nil, []*types.Field{
		types.NewField(pos, types.LocalPkg.Lookup("p"), types.Types[types.TUNSAFEPTR]),
	}, nil)
	fn := ir.NewFunc(pos, pos, sym, sig)
	typecheck.DeclFunc(fn)
	ir.WithFunc(fn, func() {
		pParam := sig.Params()[0].Nname.(*ir.Name)
		recv := typecheck.ConvNop(pParam, sel.X.Type())
		selCopy := ir.NewSelectorExpr(pos, ir.ODOTMETH, recv, sel.Sel)
		selCopy.Selection = sel.Selection
		selCopy.SetType(sel.Type())
		selCopy.SetTypecheck(1)
		ce := typecheck.Call(pos, selCopy, nil, false)
		fn.Body.Append(typecheck.Stmt(ce))
		typecheck.Stmts(fn.Body)
	})
	typecheck.FinishFuncBody()
	p.deferMethAdps[key] = fn
	return fn
}

func (rw *bodyRewriter) makeZeroArgThunk(pos src.XPos, build func(clo *ir.Func)) *ir.ClosureExpr {
	sig := types.NewSignature(nil, nil, nil)
	clo := ir.NewClosureFunc(pos, pos, ir.OCLOSURE, sig, rw.info.Orig, rw.plan.Pkg, 1000+rw.tmpSeq)
	clo.ClosureParent = rw.rf
	clo.DeclareParams(true)
	rw.tmpSeq++
	ir.WithFunc(clo, func() {
		build(clo)
		typecheck.Stmts(clo.Body)
	})
	return clo.OClosure
}

func (rw *bodyRewriter) rewriteCalleeArgs(call *ir.CallExpr, callee *ir.Func, safeFrameScoped bool) []ir.Node {
	var args []ir.Node
	calleeInfo := rw.plan.Lowered[callee]
	if clo, ok := call.Fun.(*ir.ClosureExpr); ok && clo.Func == callee {
		for i, cv := range callee.ClosureVars {
			outer := cv.Outer
			var arg ir.Node = rw.rewriteNode(outer)
			if calleeInfo != nil && i < len(calleeInfo.CapByRef) && calleeInfo.CapByRef[i] {
				if outer != nil && !safeFrameScoped {
					c := outer.Canonical()
					if rw.info.VarFields[c] != nil {
						if _, isByRef := rw.byRefCaps[c]; !isByRef {
							rw.info.closureKeepsFrame = true
						}
					}
				}
				arg = typecheck.NodAddrAt(call.Pos(), arg)
			}
			args = append(args, arg)
		}
	}
	if sel, ok := call.Fun.(*ir.SelectorExpr); ok && sel.Op() == ir.ODOTMETH {
		args = append(args, rw.rewriteNode(sel.X))
	}
	for _, a := range call.Args {
		args = append(args, rw.rewriteNode(a))
	}
	return args
}

func (rw *bodyRewriter) setState(pos src.XPos, st uint32) {
	rw.rf.Body.Append(assignNode(pos, fieldSel(pos, rw.fVar, rw.info.StateField),
		typecheck.Conv(ir.NewInt(pos, int64(st)), types.Types[types.TUINT32])))
}

func (rw *bodyRewriter) returnAction(pos src.XPos, act uint8) ir.Node {
	return typecheck.Stmt(ir.NewReturnStmt(pos, []ir.Node{
		typecheck.Conv(ir.NewInt(pos, int64(act)), types.Types[types.TUINT8]),
	}))
}

func (rw *bodyRewriter) emitTerm(t *blockTerm, bbLabels []*types.Sym) {
	pos := t.pos
	switch t.kind {
	case termGoto:
		rw.rf.Body.Append(typecheck.Stmt(ir.NewBranchStmt(pos, ir.OGOTO, bbLabels[t.target.id])))

	case termBranch:
		ifn := ir.NewIfStmt(pos, rw.rewriteNode(t.cond),
			[]ir.Node{ir.NewBranchStmt(pos, ir.OGOTO, bbLabels[t.thenBB.id])},
			[]ir.Node{ir.NewBranchStmt(pos, ir.OGOTO, bbLabels[t.elseBB.id])},
		)
		rw.rf.Body.Append(typecheck.Stmt(ifn))

	case termReturn:
		rw.rf.Body.Append(rw.returnAction(pos, coroActComplete))

	case termYield:
		rw.setState(pos, t.target.resumeState)
		rw.rf.Body.Append(rw.returnAction(pos, coroActYield))

	case termGC:
		rw.setState(pos, t.target.resumeState)
		gcCall := typecheck.Call(pos, typecheck.LookupRuntime("coroGC"), []ir.Node{rw.ctxVar}, false)
		rw.rf.Body.Append(typecheck.Stmt(gcCall))
		rw.rf.Body.Append(rw.returnAction(pos, coroActYield))

	case termSleep:
		rw.setState(pos, t.target.resumeState)
		dur := typecheck.Conv(rw.rewriteNode(t.arg), types.Types[types.TINT64])
		slCall := typecheck.Call(pos, typecheck.LookupRuntime("coroSleep"), []ir.Node{rw.ctxVar, dur}, false)
		ifn := ir.NewIfStmt(pos, slCall,
			[]ir.Node{rw.returnAction(pos, coroActWait)},
			[]ir.Node{ir.NewBranchStmt(pos, ir.OGOTO, bbLabels[t.target.id])},
		)
		rw.rf.Body.Append(typecheck.Stmt(ifn))

	case termChanSend:
		rw.setState(pos, t.target.resumeState)
		ch := rw.rewriteNode(t.ch)
		elemT := ch.Type().Elem()
		elemPtr := typecheck.NodAddrAt(pos, rw.rewriteNode(t.elemTmp))
		fn := typecheck.LookupRuntime("coroChanSend", elemT, elemT)
		sc := typecheck.Call(pos, fn, []ir.Node{rw.ctxVar, ch, elemPtr}, false)
		ifn := ir.NewIfStmt(pos, sc,
			[]ir.Node{rw.returnAction(pos, coroActWait)},
			[]ir.Node{ir.NewBranchStmt(pos, ir.OGOTO, bbLabels[t.target.id])},
		)
		rw.rf.Body.Append(typecheck.Stmt(ifn))

	case termChanRecv:
		rw.setState(pos, t.target.resumeState)
		ch := rw.rewriteNode(t.ch)
		elemT := ch.Type().Elem()
		var elemPtr ir.Node
		if t.elemTmp != nil {
			elemPtr = typecheck.NodAddrAt(pos, rw.rewriteNode(t.elemTmp))
		} else {
			elemPtr = ir.NewNilExpr(pos, types.NewPtr(elemT))
		}
		var okPtr ir.Node
		if t.okDst != nil && rw.g.chanOKField != nil {
			okPtr = typecheck.NodAddrAt(pos, fieldSel(pos, rw.fVar, rw.g.chanOKField))
		} else {
			okPtr = ir.NewNilExpr(pos, types.NewPtr(types.Types[types.TBOOL]))
		}
		fn := typecheck.LookupRuntime("coroChanRecv", elemT, elemT)
		rc := typecheck.Call(pos, fn, []ir.Node{rw.ctxVar, ch, elemPtr, okPtr}, false)
		ifn := ir.NewIfStmt(pos, rc,
			[]ir.Node{rw.returnAction(pos, coroActWait)},
			[]ir.Node{ir.NewBranchStmt(pos, ir.OGOTO, bbLabels[t.target.id])},
		)
		rw.rf.Body.Append(typecheck.Stmt(ifn))

	case termSelect:
		rw.setState(pos, t.target.resumeState)
		nsends, nrecvs := 0, 0
		arr := fieldSel(pos, rw.fVar, rw.g.selCasesField)
		scaseType := arr.Type().Elem()
		for i, c := range t.selCases {
			if c.isSend {
				nsends++
			} else {
				nrecvs++
			}
			slot := typecheck.Expr(ir.NewIndexExpr(pos, arr, ir.NewInt(pos, int64(i))))
			cField := fieldSelExpr(pos, slot, scaseType.Field(0))
			eField := fieldSelExpr(pos, slot, scaseType.Field(1))
			chNode := rw.rewriteNode(c.ch)
			rw.rf.Body.Append(assignNode(pos, cField, typecheck.ConvNop(chNode, types.Types[types.TUNSAFEPTR])))
			if c.elemTmp != nil {
				ep := typecheck.ConvNop(typecheck.NodAddrAt(pos, rw.rewriteNode(c.elemTmp)), types.Types[types.TUNSAFEPTR])
				rw.rf.Body.Append(assignNode(pos, eField, ep))
			} else {
				rw.rf.Body.Append(assignNode(pos, eField, ir.NewNilExpr(pos, types.Types[types.TUNSAFEPTR])))
			}
		}
		var cas0 ir.Node
		if len(t.selCases) > 0 {
			idx0 := typecheck.Expr(ir.NewIndexExpr(pos, arr, ir.NewInt(pos, 0)))
			cas0 = typecheck.ConvNop(typecheck.NodAddrAt(pos, idx0), types.NewPtr(types.Types[types.TUINT8]))
		} else {
			cas0 = ir.NewNilExpr(pos, types.NewPtr(types.Types[types.TUINT8]))
		}
		selCall := typecheck.Call(pos, typecheck.LookupRuntime("coroSelect"), []ir.Node{
			rw.ctxVar,
			cas0,
			ir.NewInt(pos, int64(nsends)),
			ir.NewInt(pos, int64(nrecvs)),
			ir.NewBool(pos, !t.hasDefault),
			typecheck.NodAddrAt(pos, fieldSel(pos, rw.fVar, rw.g.selChosenField)),
			typecheck.NodAddrAt(pos, fieldSel(pos, rw.fVar, rw.g.selOKField)),
		}, false)
		ifn := ir.NewIfStmt(pos, selCall,
			[]ir.Node{rw.returnAction(pos, coroActWait)},
			[]ir.Node{ir.NewBranchStmt(pos, ir.OGOTO, bbLabels[t.target.id])},
		)
		rw.rf.Body.Append(typecheck.Stmt(ifn))

	case termIO:
		rw.setState(pos, t.target.resumeState)
		recv := rw.rewriteNode(t.ioRecv)
		buf := rw.rewriteNode(t.ioBuf)
		startMethod := "coroReadStart"
		if t.ioKind == ioFileWrite || t.ioKind == ioConnWrite {
			startMethod = "coroWriteStart"
		}
		startCall := callStdlibIOMethod(pos, recv, t.ioKind, startMethod, []ir.Node{
			rw.ctxVar,
			buf,
			typecheck.NodAddrAt(pos, fieldSel(pos, rw.fVar, rw.g.ioNField)),
			typecheck.NodAddrAt(pos, fieldSel(pos, rw.fVar, rw.g.ioErrField)),
			typecheck.NodAddrAt(pos, fieldSel(pos, rw.fVar, rw.g.ioDirectField)),
			typecheck.NodAddrAt(pos, fieldSel(pos, rw.fVar, rw.g.ioStatusField)),
		})
		ifn := ir.NewIfStmt(pos, startCall,
			[]ir.Node{rw.returnAction(pos, coroActWait)},
			[]ir.Node{ir.NewBranchStmt(pos, ir.OGOTO, bbLabels[t.target.id])},
		)
		rw.rf.Body.Append(typecheck.Stmt(ifn))

	case termIfaceIO:
		seq := rw.tmpSeq
		rw.tmpSeq++
		ifaceExpr := rw.rewriteNode(t.ioRecv)
		ifaceVar := newLocal(rw.rf, pos, fmt.Sprintf(".iio%d", seq), ifaceExpr.Type())
		rw.rf.Body.Append(typecheck.Stmt(ir.NewDecl(pos, ir.ODCL, ifaceVar)))
		rw.rf.Body.Append(assignNode(pos, ifaceVar, ifaceExpr))
		bufExpr := rw.rewriteNode(t.ioBuf)
		bufVar := newLocal(rw.rf, pos, fmt.Sprintf(".iob%d", seq), bufExpr.Type())
		rw.rf.Body.Append(typecheck.Stmt(ir.NewDecl(pos, ir.ODCL, bufVar)))
		rw.rf.Body.Append(assignNode(pos, bufVar, bufExpr))

		itabRaw := ir.NewUnaryExpr(pos, ir.OITAB, ifaceVar)
		itabRaw.SetType(types.Types[types.TUINTPTR])
		itabRaw.SetTypecheck(1)
		itabNode := typecheck.ConvNop(itabRaw, types.Types[types.TUNSAFEPTR])
		idataNode := ir.NewUnaryExpr(pos, ir.OIDATA, ifaceVar)
		idataNode.SetType(types.Types[types.TUNSAFEPTR])
		idataNode.SetTypecheck(1)
		methodIdx := t.ioSel.Offset() / int64(types.PtrSize)
		idxNode := typecheck.Conv(ir.NewInt(pos, methodIdx), types.Types[types.TUINTPTR])

		startPtr := newLocal(rw.rf, pos, fmt.Sprintf(".ios%d", seq), types.Types[types.TUNSAFEPTR])
		finPtr := newLocal(rw.rf, pos, fmt.Sprintf(".iof%d", seq), types.Types[types.TUNSAFEPTR])
		rawPtr := newLocal(rw.rf, pos, fmt.Sprintf(".ior%d", seq), types.Types[types.TUNSAFEPTR])
		lkIO := typecheck.Call(pos, typecheck.LookupRuntime("coroLookupIO"), []ir.Node{itabNode, idataNode, idxNode}, false)
		rw.rf.Body.Append(typecheck.Stmt(ir.NewAssignListStmt(pos, ir.OAS2, []ir.Node{startPtr, finPtr, rawPtr}, []ir.Node{lkIO})))

		// Fast path 1: direct netpoll adapter (*os.File, *net.TCPConn, etc.).
		var netpollBody ir.Nodes
		netpollBody.Append(assignNode(pos, fieldSel(pos, rw.fVar, rw.g.awaitChildField), ir.NewNilExpr(pos, types.Types[types.TUNSAFEPTR])))
		netpollBody.Append(assignNode(pos, fieldSel(pos, rw.fVar, rw.g.resCopyField), ir.NewNilExpr(pos, types.Types[types.TUNSAFEPTR])))
		startFnVar := rw.emitCastFuncPtr(pos, &netpollBody, buildIfaceIOStartType(pos), startPtr)
		sCall := typecheck.Call(pos, startFnVar, []ir.Node{
			rawPtr, rw.ctxVar, bufVar,
			typecheck.NodAddrAt(pos, fieldSel(pos, rw.fVar, rw.g.ioNField)),
			typecheck.NodAddrAt(pos, fieldSel(pos, rw.fVar, rw.g.ioErrField)),
			typecheck.NodAddrAt(pos, fieldSel(pos, rw.fVar, rw.g.ioDirectField)),
			typecheck.NodAddrAt(pos, fieldSel(pos, rw.fVar, rw.g.ioStatusField)),
		}, false)
		parkedBody := []ir.Node{
			assignNode(pos, fieldSel(pos, rw.fVar, rw.g.ioFinField), finPtr),
			assignNode(pos, fieldSel(pos, rw.fVar, rw.g.ioRawField), rawPtr),
			assignNode(pos, fieldSel(pos, rw.fVar, rw.info.StateField), typecheck.Conv(ir.NewInt(pos, int64(t.target.resumeState)), types.Types[types.TUINT32])),
			rw.returnAction(pos, coroActWait),
		}
		doneBody := []ir.Node{
			assignNode(pos, fieldSel(pos, rw.fVar, rw.g.ioFinField), ir.NewNilExpr(pos, types.Types[types.TUNSAFEPTR])),
			assignNode(pos, fieldSel(pos, rw.fVar, rw.g.ioRawField), ir.NewNilExpr(pos, types.Types[types.TUNSAFEPTR])),
			ir.NewBranchStmt(pos, ir.OGOTO, bbLabels[t.target.id]),
		}
		netpollBody.Append(typecheck.Stmt(ir.NewIfStmt(pos, sCall, parkedBody, doneBody)))

		// Path 2: lowered user io.Reader/Writer coroutine via coroLookupAwaitInterface, else inline.
		var fallbackBody ir.Nodes
		fallbackBody.Append(assignNode(pos, fieldSel(pos, rw.fVar, rw.g.ioFinField), ir.NewNilExpr(pos, types.Types[types.TUNSAFEPTR])))
		fallbackBody.Append(assignNode(pos, fieldSel(pos, rw.fVar, rw.g.ioRawField), ir.NewNilExpr(pos, types.Types[types.TUNSAFEPTR])))
		facPtr := newLocal(rw.rf, pos, fmt.Sprintf(".iaf%d", seq), types.Types[types.TUNSAFEPTR])
		recvPtr := newLocal(rw.rf, pos, fmt.Sprintf(".iar%d", seq), types.Types[types.TUNSAFEPTR])
		resPtr := newLocal(rw.rf, pos, fmt.Sprintf(".iac%d", seq), types.Types[types.TUNSAFEPTR])
		lkAwait := typecheck.Call(pos, typecheck.LookupRuntime("coroLookupAwaitInterface"), []ir.Node{itabNode, idataNode, idxNode}, false)
		fallbackBody.Append(typecheck.Stmt(ir.NewAssignListStmt(pos, ir.OAS2, []ir.Node{facPtr, recvPtr, resPtr}, []ir.Node{lkAwait})))

		adpType := buildDynamicAdapterType(pos, t.ioSel.Type())
		var awaitBody ir.Nodes
		facFnVar := rw.emitCastFuncPtr(pos, &awaitBody, adpType, facPtr)
		frameVar := newLocal(rw.rf, pos, fmt.Sprintf(".icf%d", seq), types.Types[types.TUNSAFEPTR])
		resVar := newLocal(rw.rf, pos, fmt.Sprintf(".icr%d", seq), adpType.Results()[1].Type)
		adpCall := typecheck.Call(pos, facFnVar, []ir.Node{recvPtr, bufVar}, false)
		awaitBody.Append(typecheck.Stmt(ir.NewAssignListStmt(pos, ir.OAS2, []ir.Node{frameVar, resVar}, []ir.Node{adpCall})))
		awaitBody.Append(assignNode(pos, fieldSel(pos, rw.fVar, rw.g.awaitChildField), frameVar))
		awaitBody.Append(assignNode(pos, fieldSel(pos, rw.fVar, rw.g.resCopyField), resPtr))
		awaitBody.Append(assignNode(pos, fieldSel(pos, rw.fVar, rw.info.StateField), typecheck.Conv(ir.NewInt(pos, int64(t.target.resumeState)), types.Types[types.TUINT32])))
		awaitBody.Append(typecheck.Stmt(ir.NewReturnStmt(pos, []ir.Node{typecheck.Call(pos, typecheck.LookupRuntime("coroAwaitFrame"), []ir.Node{rw.ctxVar, frameVar, resVar}, false)})))

		var inlineBody ir.Nodes
		inlineBody.Append(assignNode(pos, fieldSel(pos, rw.fVar, rw.g.awaitChildField), ir.NewNilExpr(pos, types.Types[types.TUNSAFEPTR])))
		inlineBody.Append(assignNode(pos, fieldSel(pos, rw.fVar, rw.g.resCopyField), ir.NewNilExpr(pos, types.Types[types.TUNSAFEPTR])))
		isel := ir.NewSelectorExpr(pos, ir.ODOTINTER, ifaceVar, t.ioSel.Sel)
		isel.Selection = t.ioSel.Selection
		isel.SetType(t.ioSel.Type())
		isel.SetTypecheck(1)
		icall := typecheck.Call(pos, isel, []ir.Node{bufVar}, false)
		inlineBody.Append(typecheck.Stmt(ir.NewAssignListStmt(pos, ir.OAS2, []ir.Node{
			fieldSel(pos, rw.fVar, rw.g.ioNField),
			fieldSel(pos, rw.fVar, rw.g.ioErrField),
		}, []ir.Node{icall})))
		inlineBody.Append(ir.NewBranchStmt(pos, ir.OGOTO, bbLabels[t.target.id]))

		hasFac := typecheck.Expr(ir.NewBinaryExpr(pos, ir.ONE, facPtr, ir.NewNilExpr(pos, types.Types[types.TUNSAFEPTR])))
		fallbackBody.Append(typecheck.Stmt(ir.NewIfStmt(pos, hasFac, awaitBody, inlineBody)))

		hasStart := typecheck.Expr(ir.NewBinaryExpr(pos, ir.ONE, startPtr, ir.NewNilExpr(pos, types.Types[types.TUNSAFEPTR])))
		rw.rf.Body.Append(typecheck.Stmt(ir.NewIfStmt(pos, hasStart, netpollBody, fallbackBody)))

	case termSync:
		arr := fieldSel(pos, rw.fVar, rw.g.syncStField)
		rw.rf.Body.Append(assignNode(pos, typecheck.Expr(ir.NewIndexExpr(pos, arr, ir.NewInt(pos, 0))), typecheck.Conv(ir.NewInt(pos, 0), types.Types[types.TUINT64])))
		rw.rf.Body.Append(assignNode(pos, typecheck.Expr(ir.NewIndexExpr(pos, arr, ir.NewInt(pos, 1))), typecheck.Conv(ir.NewInt(pos, 0), types.Types[types.TUINT64])))
		rw.setState(pos, t.target.resumeState)
		rw.rf.Body.Append(typecheck.Stmt(ir.NewBranchStmt(pos, ir.OGOTO, bbLabels[t.target.id])))

	case termAccept:
		if t.acceptKind != acceptIface {
			rw.rf.Body.Append(assignNode(pos, fieldSel(pos, rw.fVar, rw.g.acceptHeldField), ir.NewBool(pos, false)))
			rw.setState(pos, t.target.resumeState)
			rw.rf.Body.Append(typecheck.Stmt(ir.NewBranchStmt(pos, ir.OGOTO, bbLabels[t.target.id])))
		} else {
			seq := rw.tmpSeq
			rw.tmpSeq++
			lnExpr := rw.rewriteNode(t.acceptRecv)
			lnVar := newLocal(rw.rf, pos, fmt.Sprintf(".aln%d", seq), lnExpr.Type())
			rw.rf.Body.Append(typecheck.Stmt(ir.NewDecl(pos, ir.ODCL, lnVar)))
			rw.rf.Body.Append(assignNode(pos, lnVar, lnExpr))

			itabRaw := ir.NewUnaryExpr(pos, ir.OITAB, lnVar)
			itabRaw.SetType(types.Types[types.TUINTPTR])
			itabRaw.SetTypecheck(1)
			itabNode := typecheck.ConvNop(itabRaw, types.Types[types.TUNSAFEPTR])
			idataNode := ir.NewUnaryExpr(pos, ir.OIDATA, lnVar)
			idataNode.SetType(types.Types[types.TUNSAFEPTR])
			idataNode.SetTypecheck(1)
			methodIdx := t.acceptSel.Offset() / int64(types.PtrSize)
			idxNode := typecheck.Conv(ir.NewInt(pos, methodIdx), types.Types[types.TUINTPTR])

			stepPtr := newLocal(rw.rf, pos, fmt.Sprintf(".asp%d", seq), types.Types[types.TUNSAFEPTR])
			rawPtr := newLocal(rw.rf, pos, fmt.Sprintf(".arp%d", seq), types.Types[types.TUNSAFEPTR])
			lkAcc := typecheck.Call(pos, typecheck.LookupRuntime("coroLookupAccept"), []ir.Node{itabNode, idataNode, idxNode}, false)
			rw.rf.Body.Append(typecheck.Stmt(ir.NewAssignListStmt(pos, ir.OAS2, []ir.Node{stepPtr, rawPtr}, []ir.Node{lkAcc})))

			directBody := []ir.Node{
				assignNode(pos, fieldSel(pos, rw.fVar, rw.g.acceptStepField), stepPtr),
				assignNode(pos, fieldSel(pos, rw.fVar, rw.g.acceptRawField), rawPtr),
				assignNode(pos, fieldSel(pos, rw.fVar, rw.g.acceptHeldField), ir.NewBool(pos, false)),
				assignNode(pos, fieldSel(pos, rw.fVar, rw.g.awaitChildField), ir.NewNilExpr(pos, types.Types[types.TUNSAFEPTR])),
				assignNode(pos, fieldSel(pos, rw.fVar, rw.g.resCopyField), ir.NewNilExpr(pos, types.Types[types.TUNSAFEPTR])),
				assignNode(pos, fieldSel(pos, rw.fVar, rw.info.StateField), typecheck.Conv(ir.NewInt(pos, int64(t.target.resumeState)), types.Types[types.TUINT32])),
				ir.NewBranchStmt(pos, ir.OGOTO, bbLabels[t.target.id]),
			}

			var fbBody ir.Nodes
			fbBody.Append(assignNode(pos, fieldSel(pos, rw.fVar, rw.g.acceptStepField), ir.NewNilExpr(pos, types.Types[types.TUNSAFEPTR])))
			fbBody.Append(assignNode(pos, fieldSel(pos, rw.fVar, rw.g.acceptRawField), ir.NewNilExpr(pos, types.Types[types.TUNSAFEPTR])))
			facPtr := newLocal(rw.rf, pos, fmt.Sprintf(".aaf%d", seq), types.Types[types.TUNSAFEPTR])
			recvPtr := newLocal(rw.rf, pos, fmt.Sprintf(".aar%d", seq), types.Types[types.TUNSAFEPTR])
			resPtr := newLocal(rw.rf, pos, fmt.Sprintf(".aac%d", seq), types.Types[types.TUNSAFEPTR])
			lkAwait := typecheck.Call(pos, typecheck.LookupRuntime("coroLookupAwaitInterface"), []ir.Node{itabNode, idataNode, idxNode}, false)
			fbBody.Append(typecheck.Stmt(ir.NewAssignListStmt(pos, ir.OAS2, []ir.Node{facPtr, recvPtr, resPtr}, []ir.Node{lkAwait})))

			adpType := buildDynamicAdapterType(pos, t.acceptSel.Type())
			var awaitBody ir.Nodes
			facFnVar := rw.emitCastFuncPtr(pos, &awaitBody, adpType, facPtr)
			frameVar := newLocal(rw.rf, pos, fmt.Sprintf(".acf%d", seq), types.Types[types.TUNSAFEPTR])
			resVar := newLocal(rw.rf, pos, fmt.Sprintf(".acr%d", seq), adpType.Results()[1].Type)
			adpCall := typecheck.Call(pos, facFnVar, []ir.Node{recvPtr}, false)
			awaitBody.Append(typecheck.Stmt(ir.NewAssignListStmt(pos, ir.OAS2, []ir.Node{frameVar, resVar}, []ir.Node{adpCall})))
			awaitBody.Append(assignNode(pos, fieldSel(pos, rw.fVar, rw.g.awaitChildField), frameVar))
			awaitBody.Append(assignNode(pos, fieldSel(pos, rw.fVar, rw.g.resCopyField), resPtr))
			awaitBody.Append(assignNode(pos, fieldSel(pos, rw.fVar, rw.info.StateField), typecheck.Conv(ir.NewInt(pos, int64(t.target.resumeState)), types.Types[types.TUINT32])))
			awaitBody.Append(typecheck.Stmt(ir.NewReturnStmt(pos, []ir.Node{typecheck.Call(pos, typecheck.LookupRuntime("coroAwaitFrame"), []ir.Node{rw.ctxVar, frameVar, resVar}, false)})))

			var inlineBody ir.Nodes
			inlineBody.Append(assignNode(pos, fieldSel(pos, rw.fVar, rw.g.awaitChildField), ir.NewNilExpr(pos, types.Types[types.TUNSAFEPTR])))
			inlineBody.Append(assignNode(pos, fieldSel(pos, rw.fVar, rw.g.resCopyField), ir.NewNilExpr(pos, types.Types[types.TUNSAFEPTR])))
			asel := ir.NewSelectorExpr(pos, ir.ODOTINTER, lnVar, t.acceptSel.Sel)
			asel.Selection = t.acceptSel.Selection
			asel.SetType(t.acceptSel.Type())
			asel.SetTypecheck(1)
			acall := typecheck.Call(pos, asel, nil, false)
			inlineBody.Append(typecheck.Stmt(ir.NewAssignListStmt(pos, ir.OAS2, []ir.Node{
				rw.rewriteNode(t.acceptOutTmp),
				rw.rewriteNode(t.acceptErrTmp),
			}, []ir.Node{acall})))
			inlineBody.Append(ir.NewBranchStmt(pos, ir.OGOTO, bbLabels[t.target.id]))

			hasFac := typecheck.Expr(ir.NewBinaryExpr(pos, ir.ONE, facPtr, ir.NewNilExpr(pos, types.Types[types.TUNSAFEPTR])))
			fbBody.Append(typecheck.Stmt(ir.NewIfStmt(pos, hasFac, awaitBody, inlineBody)))

			hasStep := typecheck.Expr(ir.NewBinaryExpr(pos, ir.ONE, stepPtr, ir.NewNilExpr(pos, types.Types[types.TUNSAFEPTR])))
			rw.rf.Body.Append(typecheck.Stmt(ir.NewIfStmt(pos, hasStep, directBody, fbBody)))
		}

	case termAwait:
		rw.setState(pos, t.target.resumeState)
		calleeInfo := rw.plan.Lowered[t.awaitCallee]
		var args []ir.Node
		for _, a := range t.awaitArgs {
			args = append(args, rw.rewriteNode(a))
		}
		frameVar := newLocal(rw.rf, pos, fmt.Sprintf(".af%d", rw.tmpSeq), types.Types[types.TUNSAFEPTR])
		resVar := newLocal(rw.rf, pos, fmt.Sprintf(".ar%d", rw.tmpSeq), calleeInfo.FactoryFn.Type().Results()[1].Type)
		rw.tmpSeq++
		facCall := typecheck.Call(pos, calleeInfo.FactoryFn.Nname, args, false)
		al := ir.NewAssignListStmt(pos, ir.OAS2, []ir.Node{frameVar, resVar}, []ir.Node{facCall})
		rw.rf.Body.Append(typecheck.Stmt(al))
		rw.rf.Body.Append(assignNode(pos, fieldSel(pos, rw.fVar, rw.g.awaitChildField), frameVar))
		awaitCall := typecheck.Call(pos, typecheck.LookupRuntime("coroAwaitFrame"), []ir.Node{rw.ctxVar, frameVar, resVar}, false)
		rw.rf.Body.Append(typecheck.Stmt(ir.NewReturnStmt(pos, []ir.Node{awaitCall})))

	case termDynAwait:
		rw.emitDynAwaitTerm(t, bbLabels)

	case termPanic:
		val := rw.rewriteNode(t.arg)
		if !val.Type().IsEmptyInterface() {
			val = typecheck.AssignConv(val, types.Types[types.TINTER], "panic")
		}
		pc := typecheck.Call(pos, typecheck.LookupRuntime("coroPanic"), []ir.Node{rw.ctxVar, val}, false)
		rw.rf.Body.Append(typecheck.Stmt(pc))
		rw.rf.Body.Append(rw.returnAction(pos, coroActPanic))

	case termGoexit:
		gc := typecheck.Call(pos, typecheck.LookupRuntime("coroGoexit"), []ir.Node{rw.ctxVar}, false)
		rw.rf.Body.Append(typecheck.Stmt(gc))
		rw.rf.Body.Append(rw.returnAction(pos, coroActGoexit))
	}
}

func (rw *bodyRewriter) mapStackLocal(orig *ir.Name) *ir.Name {
	if mapped, ok := rw.stackLocs[orig]; ok {
		return mapped
	}
	nm := newLocal(rw.rf, orig.Pos(), orig.Sym().Name, orig.Type())
	// Moved OADDR nodes keep pointing at this name. SSA must still
	// materialize its storage, including for inlined named results.
	nm.SetAddrtaken(orig.Addrtaken())
	rw.stackLocs[orig] = nm
	return nm
}

// frameBaseVar returns the root *ir.Name if taking the address of n (or slicing
// n when n is an array) produces an interior pointer into that variable's own
// storage (as opposed to dereferencing a pointer or slice header).
func frameBaseVar(n ir.Node) *ir.Name {
	for n != nil {
		switch x := n.(type) {
		case *ir.Name:
			return x.Canonical()
		case *ir.SelectorExpr:
			if x.Op() == ir.ODOT {
				n = x.X
				continue
			}
			return nil
		case *ir.IndexExpr:
			if x.X != nil && x.X.Type() != nil && x.X.Type().IsArray() {
				n = x.X
				continue
			}
			return nil
		case *ir.ParenExpr:
			n = x.X
			continue
		default:
			return nil
		}
	}
	return nil
}

func (rw *bodyRewriter) markFrameInteriorAddr(x ir.Node) {
	if base := frameBaseVar(x); base != nil && rw.info.VarFields[base] != nil {
		if _, isByRef := rw.byRefCaps[base]; !isByRef && !rw.g.internalTemps[base] && !rw.info.NonEscapingAddrVars[base] {
			rw.info.closureKeepsFrame = true
		}
	}
}

func (rw *bodyRewriter) rewriteNode(n ir.Node) ir.Node {
	if n == nil {
		return nil
	}
	var edit func(ir.Node) ir.Node
	edit = func(x ir.Node) ir.Node {
		if x == nil {
			return nil
		}
		// Clean up ODCL inside Init of statements for frame-resident locals.
		if inits := x.Init(); len(inits) > 0 {
			unwrapStmtInlCalls(&inits)
			var kept ir.Nodes
			for _, st := range inits {
				if d, ok := st.(*ir.Decl); ok {
					c := d.X.Canonical()
					if fld := rw.info.BoxedVars[c]; fld != nil {
						kept.Append(rw.emitBoxInit(d.Pos(), fld))
						continue
					}
					if rw.info.VarFields[c] != nil {
						continue
					}
				}
				kept.Append(edit(st))
			}
			if in, ok := x.(ir.InitNode); ok {
				*in.PtrInit() = kept
			}
		}

		switch v := x.(type) {
		case *ir.Name:
			c := v.Canonical()
			if fld, ok := rw.byRefCaps[c]; ok {
				return typecheck.Expr(ir.NewStarExpr(v.Pos(), fieldSel(v.Pos(), rw.fVar, fld)))
			}
			if fld := rw.info.VarFields[c]; fld != nil {
				return fieldSel(v.Pos(), rw.fVar, fld)
			}
			if c.Class == ir.PAUTO && c.Curfn == rw.info.Orig {
				return rw.mapStackLocal(c)
			}
			return v

		case *ir.AddrExpr:
			rw.markFrameInteriorAddr(v.X)
			ir.EditChildrenWithHidden(v, edit)
			return v

		case *ir.SliceExpr:
			if v.X != nil && v.X.Type() != nil && v.X.Type().IsArray() {
				rw.markFrameInteriorAddr(v.X)
			}
			ir.EditChildrenWithHidden(v, edit)
			return v

		case *ir.CallExpr:
			if v.Op() == ir.ORECOVER {
				return typecheck.Call(v.Pos(), typecheck.LookupRuntime("coroRecover"), []ir.Node{rw.ctxVar}, false)
			}
			ir.EditChildrenWithHidden(v, edit)
			return v

		case *ir.ClosureExpr:
			// Nested closure literal appearing as a value (not directly invoked in go/defer):
			// rebind any captures of Orig's locals to capture fVar instead!
			if v.Func != nil {
				if rw.plan.Lowered[v.Func] == nil {
					rw.rebindNestedClosure(v.Func)
				} else if v.Func.ClosureParent == rw.info.Orig {
					rw.escapedLoweredClo[v.Func] = rw
				}
			}
			return v

		case *ir.AssignStmt:
			v.Def = false
			ir.EditChildrenWithHidden(v, edit)
			return v

		case *ir.AssignListStmt:
			v.Def = false
			ir.EditChildrenWithHidden(v, edit)
			return v

		case *ir.Decl:
			c := v.X.Canonical()
			if fld := rw.info.BoxedVars[c]; fld != nil {
				return rw.emitBoxInit(v.Pos(), fld)
			}
			if rw.info.VarFields[c] != nil {
				return ir.NewBlockStmt(v.Pos(), nil)
			}
			if c.Class == ir.PAUTO && c.Curfn == rw.info.Orig {
				v.X = rw.mapStackLocal(c)
			}
			return v

		case *ir.BlockStmt:
			unwrapStmtInlCalls(&v.List)
			ir.EditChildrenWithHidden(v, edit)
			return v

		case *ir.IfStmt:
			unwrapStmtInlCalls(&v.Body)
			unwrapStmtInlCalls(&v.Else)
			ir.EditChildrenWithHidden(v, edit)
			return v

		case *ir.ForStmt:
			unwrapStmtInlCalls(&v.Body)
			ir.EditChildrenWithHidden(v, edit)
			return v

		case *ir.RangeStmt:
			unwrapStmtInlCalls(&v.Body)
			ir.EditChildrenWithHidden(v, edit)
			return v

		case *ir.CaseClause:
			unwrapStmtInlCalls(&v.Body)
			if v.Var != nil {
				origVar := v.Var.Canonical()
				if fld := rw.info.VarFields[origVar]; fld != nil {
					tmp := newLocal(rw.rf, v.Var.Pos(), origVar.Sym().Name, origVar.Type())
					v.Var = tmp
					for i, n := range v.List {
						v.List[i] = edit(n)
					}
					for i, n := range v.Body {
						v.Body[i] = edit(n)
					}
					if bFld := rw.info.BoxedVars[origVar]; bFld != nil {
						v.Body.Prepend(
							rw.emitBoxInit(v.Pos(), bFld),
							assignNode(v.Pos(), typecheck.Expr(ir.NewStarExpr(v.Pos(), fieldSel(v.Pos(), rw.fVar, bFld))), tmp),
						)
					} else {
						v.Body.Prepend(assignNode(v.Pos(), fieldSel(v.Pos(), rw.fVar, fld), tmp))
					}
					return v
				}
			}
			ir.EditChildrenWithHidden(v, edit)
			return v

		case *ir.CommClause:
			unwrapStmtInlCalls(&v.Body)
			ir.EditChildrenWithHidden(v, edit)
			return v

		case *ir.InlinedCallExpr:
			unwrapStmtInlCalls(&v.Body)
			ir.EditChildrenWithHidden(v, edit)
			return v

		default:
			ir.EditChildrenWithHidden(x, edit)
			return x
		}
	}
	return edit(n)
}

// unwrapStmtInlCalls replaces statement-level OINLCALL nodes (whose return
// values are discarded) with plain OBLOCK nodes holding their Init+Body.
// Without this, rewriting frame-resident ReturnVars into ODOTPTR triggers
// walk/order's "inlined call result has side effects" check.
func unwrapStmtInlCalls(list *ir.Nodes) {
	if list == nil {
		return
	}
	s := *list
	for i, st := range s {
		if inl, ok := st.(*ir.InlinedCallExpr); ok {
			var body ir.Nodes
			if init := ir.TakeInit(inl); len(init) > 0 {
				body.Append(init...)
			}
			body.Append(inl.Body...)
			unwrapStmtInlCalls(&body)
			blk := ir.NewBlockStmt(inl.Pos(), body)
			blk.SetTypecheck(1)
			s[i] = blk
		}
	}
}

func (rw *bodyRewriter) rebindNestedClosure(clo *ir.Func) {
	if clo.ClosureParent != rw.info.Orig {
		return
	}
	var newCaps []*ir.Name
	var fCap *ir.Name
	remap := make(map[*ir.Name]*types.Field)
	byRefRemap := make(map[*ir.Name]*types.Field)
	ptrRemap := make(map[*ir.Name]*ir.Name)
	valRemap := make(map[*ir.Name]*ir.Name)

	for _, cv := range clo.ClosureVars {
		if cv.Outer != nil && cv.Outer.Curfn == rw.info.Orig {
			c := cv.Outer.Canonical()
			if bFld := rw.info.BoxedVars[c]; bFld != nil && clo.OClosure != nil {
				ptmp := newLocal(rw.rf, clo.Pos(), fmt.Sprintf(".bp%d", rw.tmpSeq), bFld.Type)
				rw.tmpSeq++
				clo.OClosure.PtrInit().Append(
					typecheck.Stmt(ir.NewDecl(clo.Pos(), ir.ODCL, ptmp)),
					assignNode(clo.Pos(), ptmp, fieldSel(clo.Pos(), rw.fVar, bFld)),
				)
				pCap := ir.NewClosureVar(clo.Pos(), clo, ptmp)
				newCaps = append(newCaps, pCap)
				ptrRemap[cv.Canonical()] = pCap
				continue
			}
			if fld := rw.info.VarFields[c]; fld != nil {
				if rw.info.ValCaptureVars[c] && clo.OClosure != nil {
					if _, isByRef := rw.byRefCaps[c]; !isByRef {
						vtmp := newLocal(rw.rf, clo.Pos(), fmt.Sprintf(".cv%d", rw.tmpSeq), fld.Type)
						rw.tmpSeq++
						clo.OClosure.PtrInit().Append(
							typecheck.Stmt(ir.NewDecl(clo.Pos(), ir.ODCL, vtmp)),
							assignNode(clo.Pos(), vtmp, fieldSel(clo.Pos(), rw.fVar, fld)),
						)
						vCap := ir.NewClosureVar(clo.Pos(), clo, vtmp)
						newCaps = append(newCaps, vCap)
						valRemap[cv.Canonical()] = vCap
						continue
					}
				}
				if fCap == nil {
					fCap = ir.NewClosureVar(clo.Pos(), clo, rw.fVar)
					newCaps = append(newCaps, fCap)
				}
				if bFld, ok := rw.byRefCaps[c]; ok {
					byRefRemap[cv.Canonical()] = bFld
				} else {
					remap[cv.Canonical()] = fld
				}
				continue
			}
			if c.Class == ir.PAUTO {
				cv.Outer = rw.mapStackLocal(c)
			}
		}
		newCaps = append(newCaps, cv)
	}
	clo.ClosureParent = rw.rf
	clo.ClosureVars = newCaps
	if fCap == nil && len(ptrRemap) == 0 && len(valRemap) == 0 {
		return
	}
	if fCap != nil && !rw.info.NonEscapingClosures[clo] {
		rw.info.closureKeepsFrame = true
	}
	rw.plan.rebindClosureBody(clo, fCap, remap, byRefRemap, ptrRemap, valRemap)
}

// rebindClosureBody rewrites references to rebound captures inside clo and
// recursively propagates the rebinding into any nested child closures whose
// ClosureVars captured clo's removed variables (e.g. multi-level closures
// produced by inlining sync.OnceFunc).
func (p *Plan) rebindClosureBody(clo *ir.Func, fCap *ir.Name, remap, byRefRemap map[*ir.Name]*types.Field, ptrRemap, valRemap map[*ir.Name]*ir.Name) {
	rebindChild := func(child *ir.Func) {
		if child == nil || child.ClosureParent != clo {
			return
		}
		var childCaps []*ir.Name
		var childFCap *ir.Name
		childRemap := make(map[*ir.Name]*types.Field)
		childByRef := make(map[*ir.Name]*types.Field)
		childPtrRemap := make(map[*ir.Name]*ir.Name)
		childPtrCaps := make(map[*ir.Name]*ir.Name)
		childValRemap := make(map[*ir.Name]*ir.Name)
		childValCaps := make(map[*ir.Name]*ir.Name)
		for _, cv := range child.ClosureVars {
			if cv.Outer != nil && cv.Outer.Curfn == clo {
				oc := cv.Outer.Canonical()
				if pCap, ok := ptrRemap[oc]; ok {
					cp, exists := childPtrCaps[pCap]
					if !exists {
						cp = ir.NewClosureVar(child.Pos(), child, pCap)
						childPtrCaps[pCap] = cp
						childCaps = append(childCaps, cp)
					}
					childPtrRemap[cv.Canonical()] = cp
					continue
				}
				if vCap, ok := valRemap[oc]; ok {
					vc, exists := childValCaps[vCap]
					if !exists {
						vc = ir.NewClosureVar(child.Pos(), child, vCap)
						childValCaps[vCap] = vc
						childCaps = append(childCaps, vc)
					}
					childValRemap[cv.Canonical()] = vc
					continue
				}
				if fld, ok := byRefRemap[oc]; ok {
					if childFCap == nil {
						childFCap = ir.NewClosureVar(child.Pos(), child, fCap)
						childCaps = append(childCaps, childFCap)
					}
					childByRef[cv.Canonical()] = fld
					continue
				}
				if fld, ok := remap[oc]; ok {
					if childFCap == nil {
						childFCap = ir.NewClosureVar(child.Pos(), child, fCap)
						childCaps = append(childCaps, childFCap)
					}
					childRemap[cv.Canonical()] = fld
					continue
				}
			}
			childCaps = append(childCaps, cv)
		}
		if childFCap == nil && len(childPtrRemap) == 0 && len(childValRemap) == 0 {
			return
		}
		child.ClosureVars = childCaps
		p.rebindClosureBody(child, childFCap, childRemap, childByRef, childPtrRemap, childValRemap)
	}

	ir.WithFunc(clo, func() {
		var edit func(ir.Node) ir.Node
		edit = func(n ir.Node) ir.Node {
			if n == nil {
				return nil
			}
			switch v := n.(type) {
			case *ir.Name:
				c := v.Canonical()
				if pCap, ok := ptrRemap[c]; ok {
					return typecheck.Expr(ir.NewStarExpr(v.Pos(), pCap))
				}
				if vCap, ok := valRemap[c]; ok {
					return vCap
				}
				if fld, ok := byRefRemap[c]; ok {
					return typecheck.Expr(ir.NewStarExpr(v.Pos(), fieldSel(v.Pos(), fCap, fld)))
				}
				if fld, ok := remap[c]; ok {
					return fieldSel(v.Pos(), fCap, fld)
				}
				return v
			case *ir.ClosureExpr:
				if v.Func != nil && p.Lowered[v.Func] != nil {
					child := v.Func
					p.postRebinds = append(p.postRebinds, func() { rebindChild(child) })
				} else {
					rebindChild(v.Func)
				}
				return v
			}
			ir.EditChildrenWithHidden(n, edit)
			return n
		}
		for i, s := range clo.Body {
			clo.Body[i] = edit(s)
		}
	})
}

type nestedClosureRewriter struct {
	parentRW    *bodyRewriter
	clo         *ir.Func
	ctxCap      *ir.Name
	fCap        *ir.Name
	paramMap    map[*ir.Name]ir.Node
	boxedCaps   map[*ir.Name]*ir.Name
	localMap    map[*ir.Name]*ir.Name
	rewriteRecv bool
}

func (cr *nestedClosureRewriter) rewrite(n ir.Node) ir.Node {
	var edit func(ir.Node) ir.Node
	edit = func(x ir.Node) ir.Node {
		if x == nil {
			return nil
		}
		switch v := x.(type) {
		case *ir.Name:
			if v.Curfn == cr.clo {
				return v
			}
			c := v.Canonical()
			if repl, ok := cr.paramMap[c]; ok {
				return repl
			}
			// Check if this is a closure var from the original deferred closure.
			// Note: check v.IsClosureVar() on v itself, because v.Canonical() unwraps to Outer!
			if v.IsClosureVar() && v.Outer != nil {
				oc := v.Outer.Canonical()
				if pCap, ok := cr.boxedCaps[oc]; ok {
					return typecheck.Expr(ir.NewStarExpr(v.Pos(), pCap))
				}
				if fld, ok := cr.parentRW.byRefCaps[oc]; ok {
					return typecheck.Expr(ir.NewStarExpr(v.Pos(), fieldSel(v.Pos(), cr.fCap, fld)))
				}
				if fld := cr.parentRW.info.VarFields[oc]; fld != nil {
					return fieldSel(v.Pos(), cr.fCap, fld)
				}
				if oc.Class == ir.PAUTO && oc.Curfn == cr.parentRW.info.Orig {
					return ir.NewClosureVar(v.Pos(), cr.clo, cr.parentRW.mapStackLocal(oc))
				}
			}
			if c.Class == ir.PAUTO && c.Curfn != cr.clo {
				if mapped, ok := cr.localMap[c]; ok {
					return mapped
				}
				nm := newLocal(cr.clo, v.Pos(), v.Sym().Name, v.Type())
				cr.localMap[c] = nm
				return nm
			}
			return v
		case *ir.Decl:
			c := v.X.Canonical()
			if c.Class == ir.PAUTO && c.Curfn != cr.clo {
				mapped, ok := cr.localMap[c]
				if !ok {
					mapped = newLocal(cr.clo, v.Pos(), v.X.Sym().Name, v.X.Type())
					cr.localMap[c] = mapped
				}
				v.X = mapped
			}
			return v
		case *ir.CallExpr:
			if cr.rewriteRecv && v.Op() == ir.ORECOVER {
				return typecheck.Call(v.Pos(), typecheck.LookupRuntime("coroRecover"), []ir.Node{cr.ctxCap}, false)
			}
			ir.EditChildrenWithHidden(v, edit)
			return v
		case *ir.ClosureExpr:
			// Do NOT rewrite recover() inside deeper nested closures (per Go spec).
			return v
		default:
			ir.EditChildrenWithHidden(x, edit)
			return x
		}
	}
	return edit(n)
}

func callStdlibIOMethod(pos src.XPos, recv ir.Node, kind ioKind, methodName string, args []ir.Node) ir.Node {
	pkg := recv.Type().Elem().Sym().Pkg
	if (kind == ioConnRead || kind == ioConnWrite) && recv.Type().Elem().Sym().Name != "conn" {
		// Unwrap embedded net.conn so the call directly targets net.(*conn).coroReadStart/Finish.
		connSym := pkg.Lookup("conn")
		connField := typecheck.Expr(ir.NewSelectorExpr(pos, ir.OXDOT, recv, connSym))
		recv = typecheck.NodAddrAt(pos, connField)
	}
	sym := pkg.Lookup(methodName)
	mexpr := typecheck.NewMethodExpr(pos, recv.Type(), sym)
	fullArgs := make([]ir.Node, 0, 1+len(args))
	fullArgs = append(fullArgs, recv)
	fullArgs = append(fullArgs, args...)
	return typecheck.Call(pos, mexpr, fullArgs, false)
}

func callStdlibSyncMethod(pos src.XPos, recv ir.Node, kind syncKind, args []ir.Node) ir.Node {
	methodName := "coroLock"
	switch kind {
	case syncMutexLock, syncRWMutexLock:
		methodName = "coroLock"
	case syncRWMutexRLock:
		methodName = "coroRLock"
	case syncWaitGroupWait, syncCondWait:
		methodName = "coroWait"
	}
	pkg := recv.Type().Elem().Sym().Pkg
	sym := pkg.Lookup(methodName)
	mexpr := typecheck.NewMethodExpr(pos, recv.Type(), sym)
	fullArgs := make([]ir.Node, 0, 1+len(args))
	fullArgs = append(fullArgs, recv)
	fullArgs = append(fullArgs, args...)
	return typecheck.Call(pos, mexpr, fullArgs, false)
}

func callStdlibAcceptMethod(pos src.XPos, recv ir.Node, kind acceptKind, args []ir.Node) ir.Node {
	methodName := "coroAcceptStep"
	switch kind {
	case acceptTCP:
		methodName = "coroAcceptTCPStep"
	case acceptTCPConn, acceptUnixConn:
		methodName = "coroAcceptStep"
	case acceptUnix:
		methodName = "coroAcceptUnixStep"
	}
	pkg := recv.Type().Elem().Sym().Pkg
	sym := pkg.Lookup(methodName)
	mexpr := typecheck.NewMethodExpr(pos, recv.Type(), sym)
	fullArgs := make([]ir.Node, 0, 1+len(args))
	fullArgs = append(fullArgs, recv)
	fullArgs = append(fullArgs, args...)
	return typecheck.Call(pos, mexpr, fullArgs, false)
}

func (rw *bodyRewriter) emitDynAwaitTerm(t *blockTerm, bbLabels []*types.Sym) {
	pos := t.pos
	call := t.dynCall
	seq := rw.tmpSeq
	rw.tmpSeq++

	argVars := make([]*ir.Name, len(t.dynArgs))
	for i, a := range t.dynArgs {
		ra := rw.rewriteNode(a)
		av := newLocal(rw.rf, pos, fmt.Sprintf(".dwa%d_%d", seq, i), ra.Type())
		rw.rf.Body.Append(typecheck.Stmt(ir.NewDecl(pos, ir.ODCL, av)))
		rw.rf.Body.Append(assignNode(pos, av, ra))
		argVars[i] = av
	}

	facPtr := newLocal(rw.rf, pos, fmt.Sprintf(".dwf%d", seq), types.Types[types.TUNSAFEPTR])
	rawPtr := newLocal(rw.rf, pos, fmt.Sprintf(".dwr%d", seq), types.Types[types.TUNSAFEPTR])
	resPtr := newLocal(rw.rf, pos, fmt.Sprintf(".dwc%d", seq), types.Types[types.TUNSAFEPTR])

	var inlineFun ir.Node
	var inlineRecv ir.Node
	var rawArg ir.Node
	adpType := buildDynamicAdapterType(pos, call.Fun.Type())
	switch call.Op() {
	case ir.OCALLINTER:
		sel := call.Fun.(*ir.SelectorExpr)
		ifaceExpr := rw.rewriteNode(t.dynRecv)
		ifaceVar := newLocal(rw.rf, pos, fmt.Sprintf(".dwi%d", seq), ifaceExpr.Type())
		rw.rf.Body.Append(typecheck.Stmt(ir.NewDecl(pos, ir.ODCL, ifaceVar)))
		rw.rf.Body.Append(assignNode(pos, ifaceVar, ifaceExpr))
		itabRaw := ir.NewUnaryExpr(pos, ir.OITAB, ifaceVar)
		itabRaw.SetType(types.Types[types.TUINTPTR])
		itabRaw.SetTypecheck(1)
		itabNode := typecheck.ConvNop(itabRaw, types.Types[types.TUNSAFEPTR])
		idataNode := ir.NewUnaryExpr(pos, ir.OIDATA, ifaceVar)
		idataNode.SetType(types.Types[types.TUNSAFEPTR])
		idataNode.SetTypecheck(1)
		methodIdx := sel.Offset() / int64(types.PtrSize)
		idxNode := typecheck.Conv(ir.NewInt(pos, methodIdx), types.Types[types.TUINTPTR])
		lk := typecheck.Call(pos, typecheck.LookupRuntime("coroLookupAwaitInterface"), []ir.Node{itabNode, idataNode, idxNode}, false)
		rw.rf.Body.Append(typecheck.Stmt(ir.NewAssignListStmt(pos, ir.OAS2, []ir.Node{facPtr, rawPtr, resPtr}, []ir.Node{lk})))
		rawArg = rawPtr

		isel := ir.NewSelectorExpr(pos, ir.ODOTINTER, ifaceVar, sel.Sel)
		isel.Selection = sel.Selection
		isel.SetType(sel.Type())
		isel.SetTypecheck(1)
		inlineFun = isel

	case ir.OCALLMETH:
		sel := call.Fun.(*ir.SelectorExpr)
		recvExpr := rw.rewriteNode(t.dynRecv)
		recvVar := newLocal(rw.rf, pos, fmt.Sprintf(".dwm%d", seq), recvExpr.Type())
		rw.rf.Body.Append(typecheck.Stmt(ir.NewDecl(pos, ir.ODCL, recvVar)))
		rw.rf.Body.Append(assignNode(pos, recvVar, recvExpr))
		mexpr := typecheck.NewMethodExpr(pos, recvVar.Type(), sel.Sel)
		fnAny := typecheck.AssignConv(mexpr, types.Types[types.TINTER], "coroLookupAwaitFunction")
		lk := typecheck.Call(pos, typecheck.LookupRuntime("coroLookupAwaitFunction"), []ir.Node{fnAny, ir.NewBool(pos, true)}, false)
		rw.rf.Body.Append(typecheck.Stmt(ir.NewAssignListStmt(pos, ir.OAS2, []ir.Node{facPtr, rawPtr, resPtr}, []ir.Node{lk})))
		if recvVar.Type().IsPtr() {
			rawArg = typecheck.ConvNop(recvVar, types.Types[types.TUNSAFEPTR])
		} else {
			rawArg = typecheck.ConvNop(typecheck.NodAddrAt(pos, recvVar), types.Types[types.TUNSAFEPTR])
		}

		msel := ir.NewSelectorExpr(pos, ir.ODOTMETH, recvVar, sel.Sel)
		msel.Selection = sel.Selection
		msel.SetType(sel.Type())
		msel.SetTypecheck(1)
		inlineFun = msel

	case ir.OCALLFUNC:
		if isCrossPkgMethExprCall(call) {
			sig := call.Fun.Type()
			recvExpr := rw.rewriteNode(t.dynRecv)
			recvVar := newLocal(rw.rf, pos, fmt.Sprintf(".dwm%d", seq), sig.Params()[0].Type)
			rw.rf.Body.Append(typecheck.Stmt(ir.NewDecl(pos, ir.ODCL, recvVar)))
			rw.rf.Body.Append(assignNode(pos, recvVar, recvExpr))
			fnAny := typecheck.AssignConv(call.Fun, types.Types[types.TINTER], "coroLookupAwaitFunction")
			lk := typecheck.Call(pos, typecheck.LookupRuntime("coroLookupAwaitFunction"), []ir.Node{fnAny, ir.NewBool(pos, true)}, false)
			rw.rf.Body.Append(typecheck.Stmt(ir.NewAssignListStmt(pos, ir.OAS2, []ir.Node{facPtr, rawPtr, resPtr}, []ir.Node{lk})))
			if recvVar.Type().IsPtr() {
				rawArg = typecheck.ConvNop(recvVar, types.Types[types.TUNSAFEPTR])
			} else {
				rawArg = typecheck.ConvNop(typecheck.NodAddrAt(pos, recvVar), types.Types[types.TUNSAFEPTR])
			}
			inlineFun = call.Fun
			inlineRecv = recvVar
			adpType = buildDynamicMethExprAdapterType(pos, sig)
		} else {
			var fnNode ir.Node
			if t.dynFun != nil {
				fnExpr := rw.rewriteNode(t.dynFun)
				fnVar := newLocal(rw.rf, pos, fmt.Sprintf(".dwv%d", seq), fnExpr.Type())
				rw.rf.Body.Append(typecheck.Stmt(ir.NewDecl(pos, ir.ODCL, fnVar)))
				rw.rf.Body.Append(assignNode(pos, fnVar, fnExpr))
				fnNode = fnVar
			} else {
				fnNode = call.Fun
			}
			fnAny := typecheck.AssignConv(fnNode, types.Types[types.TINTER], "coroLookupAwaitFunction")
			lk := typecheck.Call(pos, typecheck.LookupRuntime("coroLookupAwaitFunction"), []ir.Node{fnAny, ir.NewBool(pos, false)}, false)
			rw.rf.Body.Append(typecheck.Stmt(ir.NewAssignListStmt(pos, ir.OAS2, []ir.Node{facPtr, rawPtr, resPtr}, []ir.Node{lk})))
			rawArg = rawPtr
			inlineFun = fnNode
		}
	}

	var thenBody ir.Nodes
	facFnVar := rw.emitCastFuncPtr(pos, &thenBody, adpType, facPtr)
	adpArgs := make([]ir.Node, 0, 1+len(argVars))
	adpArgs = append(adpArgs, rawArg)
	for _, av := range argVars {
		adpArgs = append(adpArgs, av)
	}
	frameVar := newLocal(rw.rf, pos, fmt.Sprintf(".dwaf%d", seq), types.Types[types.TUNSAFEPTR])
	resVar := newLocal(rw.rf, pos, fmt.Sprintf(".dwar%d", seq), adpType.Results()[1].Type)
	adpCall := typecheck.Call(pos, facFnVar, adpArgs, false)
	thenBody.Append(typecheck.Stmt(ir.NewAssignListStmt(pos, ir.OAS2, []ir.Node{frameVar, resVar}, []ir.Node{adpCall})))
	thenBody.Append(assignNode(pos, fieldSel(pos, rw.fVar, rw.g.awaitChildField), frameVar))
	thenBody.Append(assignNode(pos, fieldSel(pos, rw.fVar, rw.g.resCopyField), resPtr))
	thenBody.Append(assignNode(pos, fieldSel(pos, rw.fVar, rw.info.StateField), typecheck.Conv(ir.NewInt(pos, int64(t.target.resumeState)), types.Types[types.TUINT32])))
	thenBody.Append(typecheck.Stmt(ir.NewReturnStmt(pos, []ir.Node{typecheck.Call(pos, typecheck.LookupRuntime("coroAwaitFrame"), []ir.Node{rw.ctxVar, frameVar, resVar}, false)})))

	var elseBody ir.Nodes
	elseBody.Append(assignNode(pos, fieldSel(pos, rw.fVar, rw.g.awaitChildField), ir.NewNilExpr(pos, types.Types[types.TUNSAFEPTR])))
	elseBody.Append(assignNode(pos, fieldSel(pos, rw.fVar, rw.g.resCopyField), ir.NewNilExpr(pos, types.Types[types.TUNSAFEPTR])))
	var inlineArgs []ir.Node
	if inlineRecv != nil {
		inlineArgs = make([]ir.Node, 0, 1+len(argVars))
		inlineArgs = append(inlineArgs, inlineRecv)
	} else {
		inlineArgs = make([]ir.Node, 0, len(argVars))
	}
	for _, av := range argVars {
		inlineArgs = append(inlineArgs, av)
	}
	icall := typecheck.Call(pos, inlineFun, inlineArgs, false)
	hasAnyRes := false
	for _, rt := range t.dynResTmps {
		if rt != nil {
			hasAnyRes = true
			break
		}
	}
	if !hasAnyRes {
		elseBody.Append(typecheck.Stmt(icall))
	} else if len(t.dynResTmps) == 1 {
		elseBody.Append(assignNode(pos, rw.rewriteNode(t.dynResTmps[0]), icall))
	} else {
		lhs := make([]ir.Node, len(t.dynResTmps))
		for i, rt := range t.dynResTmps {
			if rt != nil {
				lhs[i] = rw.rewriteNode(rt)
			} else {
				lhs[i] = ir.BlankNode
			}
		}
		elseBody.Append(typecheck.Stmt(ir.NewAssignListStmt(pos, ir.OAS2, lhs, []ir.Node{icall})))
	}
	elseBody.Append(ir.NewBranchStmt(pos, ir.OGOTO, bbLabels[t.target.id]))

	hasFac := typecheck.Expr(ir.NewBinaryExpr(pos, ir.ONE, facPtr, ir.NewNilExpr(pos, types.Types[types.TUNSAFEPTR])))
	rw.rf.Body.Append(typecheck.Stmt(ir.NewIfStmt(pos, hasFac, thenBody, elseBody)))
}

func newLocal(fn *ir.Func, pos src.XPos, name string, t *types.Type) *ir.Name {
	nm := ir.NewNameAt(pos, types.LocalPkg.Lookup(name), t)
	nm.Class = ir.PAUTO
	nm.Curfn = fn
	nm.SetTypecheck(1)
	fn.Dcl = append(fn.Dcl, nm)
	return nm
}

func ensureParamName(fn *ir.Func, pos src.XPos, f *types.Field, fallback string) *ir.Name {
	if f.Nname != nil {
		return f.Nname.(*ir.Name)
	}
	nm := ir.NewNameAt(pos, types.LocalPkg.Lookup(fallback), f.Type)
	nm.Class = ir.PPARAM
	nm.Curfn = fn
	nm.SetTypecheck(1)
	f.Nname = nm
	fn.Dcl = append(fn.Dcl, nm)
	return nm
}

func assignNode(pos src.XPos, lhs, rhs ir.Node) ir.Node {
	if rhs.Type() != nil && lhs.Type() != nil && !types.Identical(rhs.Type(), lhs.Type()) {
		rhs = typecheck.AssignConv(rhs, lhs.Type(), "coro")
	}
	return typecheck.Stmt(ir.NewAssignStmt(pos, lhs, rhs))
}

func fieldSel(pos src.XPos, fptr *ir.Name, fld *types.Field) *ir.SelectorExpr {
	sel := ir.NewSelectorExpr(pos, ir.ODOTPTR, fptr, fld.Sym)
	sel.Selection = fld
	sel.SetType(fld.Type)
	sel.SetTypecheck(1)
	return sel
}

func fieldSelExpr(pos src.XPos, baseExpr ir.Node, fld *types.Field) *ir.SelectorExpr {
	sel := ir.NewSelectorExpr(pos, ir.ODOT, baseExpr, fld.Sym)
	sel.Selection = fld
	sel.SetType(fld.Type)
	sel.SetTypecheck(1)
	return sel
}
