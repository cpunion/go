// Copyright 2026 The Go Authors. All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package coro

import (
	"cmd/compile/internal/ir"
	"cmd/compile/internal/types"
	"cmd/internal/src"
	"fmt"
	"slices"
	"strings"
)

// coroHeaderFields returns the leading header fields matching runtime.coroTask:
//
//	_ [7]unsafe.Pointer
//	_ [6]uint32
//
// Exact size: 80 B on 64-bit, 52 B on 32-bit, zero trailing padding, 0x7f GC bitmap.
func coroHeaderFields(pos src.XPos) []*types.Field {
	ptrArr := types.NewArray(types.Types[types.TUNSAFEPTR], 7)
	u32Arr := types.NewArray(types.Types[types.TUINT32], 6)
	return []*types.Field{
		types.NewField(pos, types.LocalPkg.Lookup("_hdrPtr"), ptrArr),
		types.NewField(pos, types.LocalPkg.Lookup("_hdrU32"), u32Arr),
	}
}

// buildFrame performs backward liveness analysis on cfg and constructs the
// combined struct{ coroTask; state uint32; params; captures; results; locals; scratch }
// Go struct type for info.
func buildFrame(plan *Plan, info *FuncInfo, g *funcCFG) {
	fn := info.Orig
	pos := fn.Pos()

	// 1. Collect all local variables (PAUTO) and compute per-block use/def sets.
	var locals []*ir.Name
	localIdx := make(map[*ir.Name]int)
	addLocal := func(nm *ir.Name) int {
		if nm == nil {
			return -1
		}
		c := nm.Canonical()
		if c.Class != ir.PAUTO || c.Curfn != fn {
			return -1
		}
		if idx, ok := localIdx[c]; ok {
			return idx
		}
		idx := len(locals)
		locals = append(locals, c)
		localIdx[c] = idx
		return idx
	}

	// Register all locals mentioned anywhere in the CFG (including CFG temps).
	for _, nm := range g.temps {
		addLocal(nm)
	}
	for _, nm := range fn.Dcl {
		addLocal(nm)
	}

	nBlocks := len(g.blocks)
	nVars := len(locals)
	words := (nVars + 63) / 64

	use := make([][]uint64, nBlocks)
	def := make([][]uint64, nBlocks)
	liveIn := make([][]uint64, nBlocks)
	liveOut := make([][]uint64, nBlocks)
	addrTouch := make([][]uint64, nBlocks)
	addrDecl := make([][]uint64, nBlocks)
	addrLiveIn := make([][]uint64, nBlocks)
	addrLiveOut := make([][]uint64, nBlocks)
	for i := range nBlocks {
		use[i] = make([]uint64, words)
		def[i] = make([]uint64, words)
		liveIn[i] = make([]uint64, words)
		liveOut[i] = make([]uint64, words)
		addrTouch[i] = make([]uint64, words)
		addrDecl[i] = make([]uint64, words)
		addrLiveIn[i] = make([]uint64, words)
		addrLiveOut[i] = make([]uint64, words)
	}
	setBit := func(bs []uint64, idx int) { bs[idx/64] |= 1 << (uint(idx) % 64) }
	hasBit := func(bs []uint64, idx int) bool { return bs[idx/64]&(1<<(uint(idx)%64)) != 0 }

	declBlocks := make([][]int, nVars)
	intraLoopDecl := make([]bool, nVars)

	markReadName := func(bi int, nm *ir.Name) {
		if idx := addLocal(nm); idx >= 0 && idx < nVars {
			if !hasBit(addrDecl[bi], idx) {
				setBit(addrTouch[bi], idx)
			}
			if !hasBit(def[bi], idx) {
				setBit(use[bi], idx)
			}
		}
	}
	markDecl := func(bi int, n ir.Node, inLoop bool) {
		if nm, ok := n.(*ir.Name); ok {
			if idx := addLocal(nm); idx >= 0 && idx < nVars {
				setBit(addrDecl[bi], idx)
				// Do NOT set def[bi] here: ODCL alone does not write a value
				// (e.g. loopvar.ForCapture assigns tmpFirst=true in ForStmt.Init
				// before placing ODCL tmpFirst inside the loop body).
				declBlocks[idx] = append(declBlocks[idx], bi)
				if inLoop {
					intraLoopDecl[idx] = true
				}
			}
		}
	}

	var visitNode func(bi int, n ir.Node, conditional, inLoop bool)
	markWriteNode := func(bi int, n ir.Node, conditional, inLoop bool) {
		if n == nil {
			return
		}
		if nm, ok := n.(*ir.Name); ok {
			if idx := addLocal(nm); idx >= 0 && idx < nVars {
				if !hasBit(addrDecl[bi], idx) {
					setBit(addrTouch[bi], idx)
				}
				if !conditional {
					setBit(def[bi], idx)
				}
			}
			return
		}
		// Assigning through pointer/index/field reads the base expression.
		visitNode(bi, n, conditional, inLoop)
	}
	visitNode = func(bi int, n ir.Node, conditional, inLoop bool) {
		if n == nil {
			return
		}
		switch x := n.(type) {
		case *ir.Name:
			for _, init := range n.Init() {
				visitNode(bi, init, conditional, inLoop)
			}
			markReadName(bi, x)
		case *ir.ClosureExpr:
			for _, init := range n.Init() {
				visitNode(bi, init, conditional, inLoop)
			}
			if x.Func != nil {
				for _, cv := range x.Func.ClosureVars {
					if cv.Outer != nil {
						markReadName(bi, cv.Outer)
					}
				}
			}
		case *ir.Decl:
			for _, init := range n.Init() {
				visitNode(bi, init, conditional, inLoop)
			}
			markDecl(bi, x.X, inLoop)
		case *ir.AssignStmt:
			for _, init := range n.Init() {
				visitNode(bi, init, conditional, inLoop)
			}
			visitNode(bi, x.Y, conditional, inLoop)
			markWriteNode(bi, x.X, conditional, inLoop)
		case *ir.AssignOpStmt:
			for _, init := range n.Init() {
				visitNode(bi, init, conditional, inLoop)
			}
			visitNode(bi, x.X, conditional, inLoop)
			visitNode(bi, x.Y, conditional, inLoop)
			markWriteNode(bi, x.X, conditional, inLoop)
		case *ir.AssignListStmt:
			for _, init := range n.Init() {
				visitNode(bi, init, conditional, inLoop)
			}
			// Phase 1: LHS index/indirection operands and RHS expressions are read
			// before any plain LHS variable is written.
			for _, l := range x.Lhs {
				if l != nil && l.Op() != ir.ONAME {
					visitNode(bi, l, conditional, inLoop)
				}
			}
			for _, r := range x.Rhs {
				visitNode(bi, r, conditional, inLoop)
			}
			// Phase 2: plain LHS variables are written.
			for _, l := range x.Lhs {
				if l != nil && l.Op() == ir.ONAME {
					markWriteNode(bi, l, conditional, inLoop)
				}
			}
		case *ir.BlockStmt:
			for _, init := range n.Init() {
				visitNode(bi, init, conditional, inLoop)
			}
			for _, s := range x.List {
				visitNode(bi, s, conditional, inLoop)
			}
		case *ir.InlinedCallExpr:
			for _, init := range n.Init() {
				visitNode(bi, init, conditional, inLoop)
			}
			for _, s := range x.Body {
				visitNode(bi, s, conditional, inLoop)
			}
			for _, rv := range x.ReturnVars {
				visitNode(bi, rv, conditional, inLoop)
			}
		case *ir.IfStmt:
			for _, init := range n.Init() {
				visitNode(bi, init, conditional, inLoop)
			}
			visitNode(bi, x.Cond, conditional, inLoop)
			for _, s := range x.Body {
				visitNode(bi, s, true, inLoop)
			}
			for _, s := range x.Else {
				visitNode(bi, s, true, inLoop)
			}
		case *ir.ForStmt:
			for _, init := range n.Init() {
				visitNode(bi, init, conditional, inLoop)
			}
			visitNode(bi, x.Cond, true, true)
			for _, s := range x.Body {
				visitNode(bi, s, true, true)
			}
			visitNode(bi, x.Post, true, true)
		case *ir.RangeStmt:
			for _, init := range n.Init() {
				visitNode(bi, init, conditional, inLoop)
			}
			visitNode(bi, x.X, conditional, inLoop)
			markWriteNode(bi, x.Key, true, true)
			markWriteNode(bi, x.Value, true, true)
			for _, s := range x.Body {
				visitNode(bi, s, true, true)
			}
		case *ir.SwitchStmt:
			for _, init := range n.Init() {
				visitNode(bi, init, conditional, inLoop)
			}
			visitNode(bi, x.Tag, conditional, inLoop)
			for _, cc := range x.Cases {
				for _, e := range cc.List {
					visitNode(bi, e, true, inLoop)
				}
				if cc.Var != nil {
					markDecl(bi, cc.Var, inLoop)
				}
				for _, s := range cc.Body {
					visitNode(bi, s, true, inLoop)
				}
			}
		default:
			ir.DoChildren(n, func(child ir.Node) bool {
				visitNode(bi, child, conditional, inLoop)
				return false
			})
		}
	}

	markRead := func(bi int, n ir.Node) { visitNode(bi, n, false, false) }
	markWrite := func(bi int, n ir.Node) { markWriteNode(bi, n, false, false) }

	// Record unconditional resume-epilogue writes at the start of their target
	// resume blocks (BEFORE scanning target's own statements).
	for _, bb := range g.blocks {
		t := &bb.term
		if t.target == nil {
			continue
		}
		ti := t.target.id
		switch t.kind {
		case termChanRecv:
			if t.dst != nil {
				markWrite(ti, t.dst)
			}
			if t.okDst != nil {
				markWrite(ti, t.okDst)
			}
		case termIO:
			markRead(ti, t.ioRecv)
			if t.ioNDst != nil {
				markWrite(ti, t.ioNDst)
			}
			if t.ioErrDst != nil {
				markWrite(ti, t.ioErrDst)
			}
		case termIfaceIO:
			if t.ioNDst != nil {
				markWrite(ti, t.ioNDst)
			}
			if t.ioErrDst != nil {
				markWrite(ti, t.ioErrDst)
			}
		case termSync:
			markRead(ti, t.syncRecv)
		case termAccept:
			if t.acceptKind != acceptIface {
				markRead(ti, t.acceptRecv)
			}
			markRead(ti, t.acceptOutTmp)
			markRead(ti, t.acceptErrTmp)
			if t.acceptOutDst != nil {
				markWrite(ti, t.acceptOutDst)
			}
			if t.acceptErrDst != nil {
				markWrite(ti, t.acceptErrDst)
			}
		case termAwait:
			for _, d := range t.awaitDsts {
				if d != nil {
					markWrite(ti, d)
				}
			}
		case termDynAwait:
			for _, tmp := range t.dynResTmps {
				if tmp != nil {
					markRead(ti, tmp)
				}
			}
			for _, d := range t.dynDsts {
				if d != nil {
					markWrite(ti, d)
				}
			}
		}
	}

	for bi, bb := range g.blocks {
		for _, stmt := range bb.stmts {
			visitNode(bi, stmt, false, false)
		}
		recordTermUseDef(bi, &bb.term, markRead, markWrite)
	}

	// Standard backward dataflow fixed-point:
	//   liveOut[b]     = union_{s in succs(b)} liveIn[s]
	//   liveIn[b]      = use[b] U (liveOut[b] \ def[b])
	// And for address-taken locals (whose heap cell allocation happens at ODCL),
	// track any read OR write reachable across a suspension without an intervening ODCL:
	//   addrLiveOut[b] = union_{s in succs(b)} addrLiveIn[s]
	//   addrLiveIn[b]  = addrTouch[b] U (addrLiveOut[b] \ addrDecl[b])
	for changed := true; changed; {
		changed = false
		for bi := nBlocks - 1; bi >= 0; bi-- {
			bb := g.blocks[bi]
			for _, succ := range bb.succs {
				si := succ.id
				for w := range words {
					old := liveOut[bi][w]
					nv := old | liveIn[si][w]
					if nv != old {
						liveOut[bi][w] = nv
						changed = true
					}
					aold := addrLiveOut[bi][w]
					anv := aold | addrLiveIn[si][w]
					if anv != aold {
						addrLiveOut[bi][w] = anv
						changed = true
					}
				}
			}
			for w := range words {
				old := liveIn[bi][w]
				nv := use[bi][w] | (liveOut[bi][w] &^ def[bi][w])
				if nv != old {
					liveIn[bi][w] = nv
					changed = true
				}
				aold := addrLiveIn[bi][w]
				anv := addrTouch[bi][w] | (addrLiveOut[bi][w] &^ addrDecl[bi][w])
				if anv != aold {
					addrLiveIn[bi][w] = anv
					changed = true
				}
			}
		}
	}

	// A local must be stored in the heap frame if:
	//   - it is live at entry of any resume target block (crosses a suspension), OR
	//   - it is address-taken and read/written after a suspension without a fresh ODCL, OR
	//   - it is a CFG terminator output/scratch slot (written on resume or passed by address to runtime).
	needFrame := make([]bool, nVars)
	for _, bb := range g.blocks {
		if bb.resumeState > 0 {
			for i := range nVars {
				if hasBit(liveIn[bb.id], i) || (locals[i].Addrtaken() && hasBit(addrLiveIn[bb.id], i)) {
					needFrame[i] = true
				}
			}
		}
	}
	for i, nm := range locals {
		if g.pinnedLocals[nm] {
			needFrame[i] = true
		}
	}

	// Identify basic blocks that lie on a CFG cycle (loops / backward gotos).
	inCycle := make([]bool, nBlocks)
	for start := range nBlocks {
		visited := make([]bool, nBlocks)
		stack := append([]*basicBlock(nil), g.blocks[start].succs...)
		for len(stack) > 0 {
			cur := stack[len(stack)-1]
			stack = stack[:len(stack)-1]
			if cur.id == start {
				inCycle[start] = true
				break
			}
			if visited[cur.id] {
				continue
			}
			visited[cur.id] = true
			stack = append(stack, cur.succs...)
		}
	}
	// Promote non-loop PAUTO locals whose interior address (&v or arr[:]) is
	// passed to a suspension terminator (e.g. `var payload [4096]byte;
	// readFullTCP(conn, payload[:gotLen])`). Keeping them in the caller's own
	// pooled frame prevents Go's escape analysis from heap-allocating them per
	// call when the callee stores the slice/pointer into its own heap frame.
	promoteTermAddr := func(expr ir.Node) {
		if expr == nil {
			return
		}
		ir.Visit(expr, func(n ir.Node) {
			var base *ir.Name
			switch x := n.(type) {
			case *ir.AddrExpr:
				base = frameBaseVar(x.X)
			case *ir.SliceExpr:
				if x.X != nil && x.X.Type() != nil && x.X.Type().IsArray() {
					base = frameBaseVar(x.X)
				}
			}
			if base == nil || g.internalTemps[base] {
				return
			}
			idx, ok := localIdx[base]
			if !ok || needFrame[idx] || intraLoopDecl[idx] || len(declBlocks[idx]) != 1 {
				return
			}
			if !inCycle[declBlocks[idx][0]] {
				needFrame[idx] = true
			}
		})
	}
	for _, bb := range g.blocks {
		t := &bb.term
		switch t.kind {
		case termIO:
			promoteTermAddr(t.ioRecv)
			promoteTermAddr(t.ioBuf)
		case termSync:
			promoteTermAddr(t.syncRecv)
		case termAccept:
			if t.acceptKind != acceptIface {
				promoteTermAddr(t.acceptRecv)
			}
		case termAwait:
			for i, a := range t.awaitArgs {
				if plan.samePkgParamDoesNotEscape(t.awaitCallee, i) {
					promoteTermAddr(a)
				}
			}
		}
	}

	capturedByClosure := make(map[*ir.Name]bool)
	ir.VisitList(fn.Body, func(n ir.Node) {
		ce, ok := n.(*ir.ClosureExpr)
		if !ok || ce.Func == nil || isUnwrappableGoDeferWrapper(ce.Func) {
			return
		}
		for _, cv := range ce.Func.ClosureVars {
			if cv.Outer != nil && cv.Outer.Curfn == fn {
				capturedByClosure[cv.Outer.Canonical()] = true
			}
		}
	})

	needBox := make(map[*ir.Name]bool)
	for i, nm := range locals {
		if !needFrame[i] || (!nm.Addrtaken() && !capturedByClosure[nm]) || g.internalTemps[nm] || len(declBlocks[i]) == 0 {
			continue
		}
		if intraLoopDecl[i] || len(declBlocks[i]) > 1 {
			needBox[nm] = true
			continue
		}
		for _, dbi := range declBlocks[i] {
			if inCycle[dbi] {
				needBox[nm] = true
				break
			}
		}
	}

	// Sound non-escaping interior-address & closure-capture analysis:
	// box escaping PAUTO locals individually and mark provably non-escaping
	// interior addresses & read-only closure captures so the frame stays pooled.
	plan.analyzeFrameInteriorEscapes(info, g, locals, needFrame, declBlocks, needBox)
	plan.analyzeClosureCaptures(info, g, locals, needFrame, declBlocks, inCycle, needBox)

	// 2. Assemble fields of the combined frame struct.
	fields := coroHeaderFields(pos)
	stateField := types.NewField(pos, types.LocalPkg.Lookup("_state"), types.Types[types.TUINT32])
	fields = append(fields, stateField)
	info.StateField = stateField
	info.VarFields = make(map[*ir.Name]*types.Field)
	info.BoxedVars = make(map[*ir.Name]*types.Field)

	fieldSeq := 0
	addField := func(prefix string, t *types.Type) *types.Field {
		sym := types.LocalPkg.Lookup(fmt.Sprintf("_%s%d", prefix, fieldSeq))
		fieldSeq++
		f := types.NewField(pos, sym, t)
		fields = append(fields, f)
		return f
	}

	// Captured closure variables (first, matching FactoryFn parameter order).
	for i, cv := range fn.ClosureVars {
		ft := cv.Type()
		if i < len(info.CapByRef) && info.CapByRef[i] {
			ft = types.NewPtr(ft)
		}
		f := addField("cap", ft)
		info.CapFields = append(info.CapFields, f)
		info.VarFields[cv.Canonical()] = f
	}

	// Receiver + regular parameters.
	sig := fn.Type()
	if recv := sig.Recv(); recv != nil {
		var rname *ir.Name
		if recv.Nname != nil {
			rname = recv.Nname.(*ir.Name).Canonical()
		}
		f := addField("recv", recv.Type)
		info.ParamFields = append(info.ParamFields, f)
		if rname != nil {
			info.VarFields[rname] = f
		}
	}
	for _, p := range sig.Params() {
		var pname *ir.Name
		if p.Nname != nil {
			pname = p.Nname.(*ir.Name).Canonical()
		}
		f := addField("arg", p.Type)
		info.ParamFields = append(info.ParamFields, f)
		if pname != nil {
			info.VarFields[pname] = f
		}
	}

	// Return values (always in frame so caller/parent reads them before coroReleaseFrame).
	for _, r := range sig.Results() {
		var rname *ir.Name
		if r.Nname != nil {
			rname = r.Nname.(*ir.Name).Canonical()
		}
		f := addField("res", r.Type)
		info.ResFields = append(info.ResFields, f)
		if rname != nil {
			info.VarFields[rname] = f
		}
	}

	// Frame-resident locals (sorted deterministically by name for reproducible builds).
	var chosen []*ir.Name
	for i, nm := range locals {
		if needFrame[i] {
			chosen = append(chosen, nm)
		}
	}
	slices.SortFunc(chosen, func(a, b *ir.Name) int {
		if c := strings.Compare(a.Sym().Name, b.Sym().Name); c != 0 {
			return c
		}
		return int(a.Pos().Line()) - int(b.Pos().Line())
	})
	for _, nm := range chosen {
		if needBox[nm] {
			f := addField("box", types.NewPtr(nm.Type()))
			info.VarFields[nm] = f
			info.BoxedVars[nm] = f
		} else {
			f := addField("loc", nm.Type())
			info.VarFields[nm] = f
		}
	}

	// Scratch fields required by terminators (awaitChild, dynAwait, io, sync, accept, select, chan ok).
	if g.needAwaitChild {
		g.awaitChildField = addField("child", types.Types[types.TUNSAFEPTR])
	}
	if g.needDynAwait {
		g.resCopyField = addField("resCp", types.Types[types.TUNSAFEPTR])
	}
	if g.needIO {
		g.ioNField = addField("ioN", types.Types[types.TINT])
		g.ioErrField = addField("ioErr", types.ErrorType)
		g.ioDirectField = addField("ioDir", types.Types[types.TBOOL])
		g.ioStatusField = addField("ioSt", types.Types[types.TUINTPTR])
	}
	if g.needIfaceIO {
		g.ioFinField = addField("ioFin", types.Types[types.TUNSAFEPTR])
		g.ioRawField = addField("ioRaw", types.Types[types.TUNSAFEPTR])
	}
	if g.needSync {
		g.syncStField = addField("syncSt", types.NewArray(types.Types[types.TUINT64], 2))
	}
	if g.needAccept {
		g.acceptHeldField = addField("accH", types.Types[types.TBOOL])
		g.acceptStepField = addField("accS", types.Types[types.TUNSAFEPTR])
		g.acceptRawField = addField("accR", types.Types[types.TUNSAFEPTR])
	}
	if g.needChanOK {
		g.chanOKField = addField("chOK", types.Types[types.TBOOL])
	}
	if g.maxSelectCases > 0 {
		// runtime.scase is struct { c unsafe.Pointer; elem unsafe.Pointer }.
		scaseType := types.NewStruct([]*types.Field{
			types.NewField(pos, types.LocalPkg.Lookup("c"), types.Types[types.TUNSAFEPTR]),
			types.NewField(pos, types.LocalPkg.Lookup("elem"), types.Types[types.TUNSAFEPTR]),
		})
		types.CalcSize(scaseType)
		g.selCasesField = addField("selC", types.NewArray(scaseType, int64(g.maxSelectCases)))
		g.selChosenField = addField("selI", types.Types[types.TINT])
		g.selOKField = addField("selOK", types.Types[types.TBOOL])
	}

	frameType := types.NewStruct(fields)
	types.CalcSize(frameType)
	info.FrameType = frameType
}

func recordTermUseDef(bi int, t *blockTerm, markRead, markWrite func(int, ir.Node)) {
	switch t.kind {
	case termBranch:
		markRead(bi, t.cond)
	case termSleep:
		markRead(bi, t.arg)
	case termChanSend:
		markRead(bi, t.ch)
		markRead(bi, t.val)
	case termChanRecv:
		markRead(bi, t.ch)
	case termSelect:
		for _, c := range t.selCases {
			markRead(bi, c.ch)
			markRead(bi, c.val)
		}
	case termIO, termIfaceIO:
		markRead(bi, t.ioRecv)
		markRead(bi, t.ioBuf)
	case termSync:
		markRead(bi, t.syncRecv)
	case termAccept:
		markRead(bi, t.acceptRecv)
	case termAwait:
		for _, a := range t.awaitArgs {
			markRead(bi, a)
		}
	case termDynAwait:
		markRead(bi, t.dynRecv)
		markRead(bi, t.dynFun)
		for _, a := range t.dynArgs {
			markRead(bi, a)
		}
	case termPanic:
		markRead(bi, t.arg)
	}
}
