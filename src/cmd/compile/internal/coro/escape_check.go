// Copyright 2026 The Go Authors. All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package coro

import (
	"cmd/compile/internal/escape"
	"cmd/compile/internal/ir"
	"cmd/compile/internal/types"
)

// escapeNoteDoesNotLeak reports whether an imported function parameter's escape
// tag proves the parameter neither leaks to the heap nor flows to any result.
func escapeNoteDoesNotLeak(note string) bool {
	if note == "" {
		return false
	}
	leaks := escape.ParseLeaks(note)
	if leaks.Heap() >= 0 {
		return false
	}
	for i := range 5 {
		if leaks.Result(i) >= 0 {
			return false
		}
	}
	return true
}

// paramFieldForCall returns the *types.Field (carrying the escape Note) for
// receiver (argPos == -1) or positional argument argPos of a static call.
func paramFieldForCall(call *ir.CallExpr, argPos int) *types.Field {
	if call == nil || call.Fun == nil {
		return nil
	}
	sig := call.Fun.Type()
	if sig == nil || sig.Kind() != types.TFUNC {
		return nil
	}
	if argPos == -1 {
		if sel, ok := call.Fun.(*ir.SelectorExpr); ok && sel.Selection != nil && sel.Selection.Type != nil {
			return sel.Selection.Type.Recv()
		}
		return sig.Recv()
	}
	params := sig.Params()
	if argPos >= 0 && argPos < len(params) {
		return params[argPos]
	}
	if sig.IsVariadic() && len(params) > 0 {
		return params[len(params)-1]
	}
	return nil
}

// samePkgParamDoesNotEscape conservatively proves whether parameter paramIdx
// (0 = receiver if method, else first param) of same-package function fn never
// escapes fn (neither to heap, nor to results, nor to closures/globals).
func (p *Plan) samePkgParamDoesNotEscape(fn *ir.Func, paramIdx int) bool {
	if fn == nil || len(fn.Body) == 0 || fn.Type() == nil || fn.Type().IsVariadic() {
		return false
	}
	if p.paramNoEsc == nil {
		p.paramNoEsc = make(map[paramEscKey]bool)
		p.paramEscVis = make(map[paramEscKey]bool)
	}
	key := paramEscKey{fn: fn, idx: paramIdx}
	if res, ok := p.paramNoEsc[key]; ok {
		return res
	}
	if p.paramEscVis[key] {
		// Recursive call cycle: be conservative.
		return false
	}
	p.paramEscVis[key] = true
	defer delete(p.paramEscVis, key)

	// Locate the *ir.Name for paramIdx.
	sig := fn.Type()
	var target *ir.Name
	cur := 0
	if recv := sig.Recv(); recv != nil {
		if cur == paramIdx {
			if recv.Nname != nil {
				target = recv.Nname.(*ir.Name).Canonical()
			}
		}
		cur++
	}
	if target == nil {
		for _, fld := range sig.Params() {
			if cur == paramIdx {
				if fld.Nname != nil {
					target = fld.Nname.(*ir.Name).Canonical()
				}
				break
			}
			cur++
		}
	}
	if target == nil || ir.IsBlank(target) {
		p.paramNoEsc[key] = true
		return true
	}
	if target.Addrtaken() {
		p.paramNoEsc[key] = false
		return false
	}
	res := p.varUsesDoNotEscapeInNodes(fn, fn.Body, nil, target, make(map[*ir.Name]bool))
	p.paramNoEsc[key] = res
	return res
}

type paramEscKey struct {
	fn  *ir.Func
	idx int
}

// forEachTermExpr invokes visit for every expression carried directly by bb.term
// (outside bb.stmts), along with whether passing a pointer/slice at the root of
// that expression is provably non-escaping.
func (p *Plan) forEachTermExpr(bb *basicBlock, visit func(expr ir.Node, safe bool)) {
	t := &bb.term
	switch t.kind {
	case termIO:
		visit(t.ioRecv, true)
		visit(t.ioBuf, true)
	case termIfaceIO:
		visit(t.ioRecv, false)
		visit(t.ioBuf, false)
	case termSync:
		visit(t.syncRecv, true)
	case termAccept:
		visit(t.acceptRecv, t.acceptKind != acceptIface)
	case termAwait:
		for i, a := range t.awaitArgs {
			visit(a, p.samePkgParamDoesNotEscape(t.awaitCallee, i))
		}
	case termDynAwait:
		visit(t.dynRecv, false)
		visit(t.dynFun, false)
		for _, a := range t.dynArgs {
			visit(a, false)
		}
	case termChanSend:
		visit(t.ch, true)
		visit(t.val, false)
	case termChanRecv:
		visit(t.ch, true)
	case termSelect:
		for _, c := range t.selCases {
			visit(c.ch, true)
			visit(c.val, !c.isSend)
		}
	case termBranch:
		visit(t.cond, true)
	case termSleep:
		visit(t.arg, true)
	case termPanic:
		visit(t.arg, false)
	}
}

// varUsesDoNotEscapeInNodes reports whether every use of target (a non-Addrtaken
// local or parameter of fn) within stmts (and cfg terminators, when cfg != nil)
// is provably non-escaping.
func (p *Plan) varUsesDoNotEscapeInNodes(fn *ir.Func, stmts ir.Nodes, cfg *funcCFG, target *ir.Name, visited map[*ir.Name]bool) bool {
	if visited[target] {
		return false
	}
	visited[target] = true
	defer delete(visited, target)

	ok := true
	walkRoot := func(root ir.Node, rootSafe bool) {
		if !ok || root == nil {
			return
		}
		var parentStack []ir.Node
		var walk func(n ir.Node)
		walk = func(n ir.Node) {
			if !ok || n == nil {
				return
			}
			switch x := n.(type) {
			case *ir.Name:
				if x.Canonical() == target {
					if !p.exprUseDoesNotEscape(fn, stmts, cfg, x, parentStack, rootSafe, target, visited) {
						ok = false
					}
				}
				return
			case *ir.ClosureExpr:
				if x.Func != nil {
					for _, cv := range x.Func.ClosureVars {
						if cv.Outer != nil && cv.Outer.Canonical() == target {
							ok = false
							return
						}
					}
				}
				return
			}
			parentStack = append(parentStack, n)
			ir.DoChildren(n, func(child ir.Node) bool {
				walk(child)
				return !ok
			})
			parentStack = parentStack[:len(parentStack)-1]
		}
		walk(root)
	}
	for _, s := range stmts {
		walkRoot(s, true)
		if !ok {
			return false
		}
	}
	if cfg != nil {
		for _, bb := range cfg.blocks {
			p.forEachTermExpr(bb, func(expr ir.Node, safe bool) {
				walkRoot(expr, safe)
			})
			if !ok {
				return false
			}
		}
	}
	return ok
}

// lvalueUseDoesNotEscape checks whether an addressable lvalue residing inside
// a tracked object's memory (e.g. s[i], *p, p.f) is used without taking an
// escaping interior address or array slice of that memory.
func (p *Plan) lvalueUseDoesNotEscape(fn *ir.Func, scope ir.Nodes, cfg *funcCFG, lval ir.Node, parents []ir.Node, rootSafe bool, selfVar *ir.Name, visited map[*ir.Name]bool) bool {
	cur := lval
	for len(parents) > 0 {
		par := parents[len(parents)-1]
		rest := parents[:len(parents)-1]
		switch par.Op() {
		case ir.OPAREN:
			cur = par
			parents = rest
			continue
		case ir.ODOT:
			if par.(*ir.SelectorExpr).X == cur {
				cur = par
				parents = rest
				continue
			}
			return true
		case ir.OINDEX:
			ix := par.(*ir.IndexExpr)
			if ix.X == cur && cur.Type() != nil && cur.Type().IsArray() {
				cur = par
				parents = rest
				continue
			}
			return true
		case ir.OADDR:
			if par.(*ir.AddrExpr).X == cur {
				return p.exprUseDoesNotEscape(fn, scope, cfg, par, rest, rootSafe, selfVar, visited)
			}
			return false
		case ir.OSLICE, ir.OSLICE3, ir.OSLICEARR, ir.OSLICE3ARR:
			sl := par.(*ir.SliceExpr)
			if sl.X == cur && cur.Type() != nil && cur.Type().IsArray() {
				return p.exprUseDoesNotEscape(fn, scope, cfg, par, rest, rootSafe, selfVar, visited)
			}
			return true
		case ir.ODOTMETH:
			sel := par.(*ir.SelectorExpr)
			if sel.X == cur && sel.Selection != nil && sel.Selection.Type != nil &&
				sel.Selection.Type.Recv() != nil && sel.Selection.Type.Recv().Type.IsPtr() {
				if len(rest) == 0 {
					return false
				}
				call, ok := rest[len(rest)-1].(*ir.CallExpr)
				if !ok || call.Fun != par {
					return false
				}
				if call.GoDefer && !isInsideDeferNotGo(rest[:len(rest)-1]) {
					return false
				}
				return p.callArgDoesNotEscape(call, -1)
			}
			return true
		default:
			// Reading the element/field by value or assigning into it does not
			// expose an interior pointer to cur's storage.
			return true
		}
	}
	return true
}

// exprUseDoesNotEscape checks whether child (an address/slice/var expression)
// used within parentStack (innermost parent at end) provably cannot escape fn.
// rootSafe specifies whether reaching the root of the expression tree (len(parents)==0)
// is safe (true for standalone statement roots; terminator-specific for bb.term).
func (p *Plan) exprUseDoesNotEscape(fn *ir.Func, scope ir.Nodes, cfg *funcCFG, child ir.Node, parents []ir.Node, rootSafe bool, selfVar *ir.Name, visited map[*ir.Name]bool) bool {
	if len(parents) == 0 {
		return rootSafe
	}
	par := parents[len(parents)-1]
	rest := parents[:len(parents)-1]

	switch par.Op() {
	case ir.ODCL:
		return true
	case ir.OLEN, ir.OCAP, ir.OEQ, ir.ONE, ir.OCLEAR, ir.OCLOSE:
		// Consuming the pointer/slice value directly does not escape it.
		return true
	case ir.OINDEX:
		ix := par.(*ir.IndexExpr)
		if ix.X != child {
			return ix.X != nil && ix.X.Type() != nil && !ix.X.Type().IsMap()
		}
		return p.lvalueUseDoesNotEscape(fn, scope, cfg, par, rest, rootSafe, selfVar, visited)
	case ir.ODEREF:
		return p.lvalueUseDoesNotEscape(fn, scope, cfg, par, rest, rootSafe, selfVar, visited)
	case ir.ODOTPTR:
		if par.(*ir.SelectorExpr).X != child {
			return false
		}
		return p.lvalueUseDoesNotEscape(fn, scope, cfg, par, rest, rootSafe, selfVar, visited)
	case ir.OCOPY:
		return true
	case ir.ORANGE:
		rng := par.(*ir.RangeStmt)
		return rng.X == child
	case ir.OSLICE, ir.OSLICE3, ir.OSLICEARR, ir.OSLICE3ARR, ir.OSLICESTR:
		sl := par.(*ir.SliceExpr)
		if sl.X != child {
			return true // low/high/max index
		}
		return p.exprUseDoesNotEscape(fn, scope, cfg, par, rest, rootSafe, selfVar, visited)
	case ir.OPAREN:
		return p.exprUseDoesNotEscape(fn, scope, cfg, par, rest, rootSafe, selfVar, visited)
	case ir.OCONVNOP:
		c := par.(*ir.ConvExpr)
		if c.Type() == nil || c.Type().IsUnsafePtr() || c.Type().Kind() == types.TUINTPTR {
			return false
		}
		return p.exprUseDoesNotEscape(fn, scope, cfg, par, rest, rootSafe, selfVar, visited)
	case ir.OAS:
		as := par.(*ir.AssignStmt)
		if as.X == child {
			// Overwriting target itself (e.g. buf = buf[n:]) does not escape it.
			return true
		}
		if as.Y != child {
			return false
		}
		if ir.IsBlank(as.X) {
			return true
		}
		dst, ok := as.X.(*ir.Name)
		if !ok || dst.Canonical().Class != ir.PAUTO || dst.Canonical().Curfn != fn || dst.Canonical().Addrtaken() {
			return false
		}
		if dst.Canonical() == selfVar {
			// Self-reassignment (e.g. buf = buf[n:]) stays within selfVar.
			return true
		}
		return p.varUsesDoNotEscapeInNodes(fn, scope, cfg, dst.Canonical(), visited)
	case ir.OAS2:
		al := par.(*ir.AssignListStmt)
		for i, r := range al.Rhs {
			if r == child {
				if i >= len(al.Lhs) {
					return false
				}
				if ir.IsBlank(al.Lhs[i]) {
					return true
				}
				dst, ok := al.Lhs[i].(*ir.Name)
				if !ok || dst.Canonical().Class != ir.PAUTO || dst.Canonical().Curfn != fn || dst.Canonical().Addrtaken() {
					return false
				}
				if dst.Canonical() == selfVar {
					return true
				}
				return p.varUsesDoNotEscapeInNodes(fn, scope, cfg, dst.Canonical(), visited)
			}
		}
		for _, l := range al.Lhs {
			if l == child {
				return true
			}
		}
		return false
	case ir.ODOTMETH:
		// child is the receiver X of a method selector inside a call.
		sel := par.(*ir.SelectorExpr)
		if sel.X != child || len(rest) == 0 {
			return false
		}
		call, ok := rest[len(rest)-1].(*ir.CallExpr)
		if !ok || call.Fun != par {
			return false
		}
		if call.GoDefer && !isInsideDeferNotGo(rest[:len(rest)-1]) {
			return false
		}
		return p.callArgDoesNotEscape(call, -1)
	case ir.OCALLFUNC, ir.OCALLMETH:
		call := par.(*ir.CallExpr)
		if call.GoDefer && !isInsideDeferNotGo(rest) {
			return false
		}
		for i, a := range call.Args {
			if a == child {
				return p.callArgDoesNotEscape(call, i)
			}
		}
		return false
	}
	return false
}

func isInsideDeferNotGo(parents []ir.Node) bool {
	if len(parents) == 0 {
		return false
	}
	if gd, ok := parents[len(parents)-1].(*ir.GoDeferStmt); ok {
		return gd.Op() == ir.ODEFER
	}
	return false
}

// callArgDoesNotEscape reports whether passing a pointer/slice as argPos
// (-1 for ODOTMETH receiver, 0..N-1 for Args) to call provably does not escape.
func (p *Plan) callArgDoesNotEscape(call *ir.CallExpr, argPos int) bool {
	if call == nil || call.IsDDD {
		return false
	}
	if matchStdlibIO(call) != ioNone || matchStdlibSync(call) != syncNone || matchStdlibAccept(call) != acceptNone {
		return true
	}
	if callee := staticLocalCallee(call, p.inPkgMap()); callee != nil {
		idx := argPos
		if call.Op() == ir.OCALLMETH {
			idx = argPos + 1 // receiver is index 0
		}
		return p.samePkgParamDoesNotEscape(callee, idx)
	}
	// External/imported static call: check Go's own serialized escape summary.
	if call.Op() == ir.OCALLMETH {
		fld := paramFieldForCall(call, argPos)
		return fld != nil && escapeNoteDoesNotLeak(fld.Note)
	}
	if call.Op() == ir.OCALLFUNC {
		if nm, ok := call.Fun.(*ir.Name); ok && nm.Class == ir.PFUNC {
			fld := paramFieldForCall(call, argPos)
			return fld != nil && escapeNoteDoesNotLeak(fld.Note)
		}
		if sel, ok := call.Fun.(*ir.SelectorExpr); ok && sel.Op() == ir.OMETHEXPR {
			fld := paramFieldForCall(call, argPos)
			return fld != nil && escapeNoteDoesNotLeak(fld.Note)
		}
	}
	return false
}

func (p *Plan) inPkgMap() map[*ir.Func]bool {
	if p.inPkg == nil {
		p.inPkg = make(map[*ir.Func]bool, len(p.Funcs))
		for _, fn := range p.Funcs {
			p.inPkg[fn] = true
		}
	}
	return p.inPkg
}

// analyzeFrameInteriorEscapes inspects all OADDR and array-OSLICE expressions
// targeting frame-resident locals in g. Any PAUTO local whose interior address
// might escape is added to needBox (so only that local is heap-allocated while
// the frame stays pooled); any local whose interior addresses are ALL provably
// non-escaping is recorded in info.NonEscapingAddrVars.
func (p *Plan) analyzeFrameInteriorEscapes(info *FuncInfo, g *funcCFG, locals []*ir.Name, needFrame []bool, declBlocks [][]int, needBox map[*ir.Name]bool) {
	fn := info.Orig
	isFrameVar := make(map[*ir.Name]bool)
	canBoxLocal := make(map[*ir.Name]bool)
	for i, nm := range locals {
		if needFrame[i] && !g.internalTemps[nm] {
			isFrameVar[nm] = true
			if len(declBlocks[i]) > 0 {
				canBoxLocal[nm] = true
			}
		}
	}
	sig := fn.Type()
	if recv := sig.Recv(); recv != nil && recv.Nname != nil {
		isFrameVar[recv.Nname.(*ir.Name).Canonical()] = true
	}
	for _, prm := range sig.Params() {
		if prm.Nname != nil {
			isFrameVar[prm.Nname.(*ir.Name).Canonical()] = true
		}
	}
	for _, res := range sig.Results() {
		if res.Nname != nil {
			isFrameVar[res.Nname.(*ir.Name).Canonical()] = true
		}
	}
	if len(isFrameVar) == 0 {
		return
	}

	// Build full statement list for cross-statement local alias checks.
	var allStmts ir.Nodes
	for _, bb := range g.blocks {
		allStmts.Append(bb.stmts...)
	}

	mayEscape := make(map[*ir.Name]bool)
	hasAddrUse := make(map[*ir.Name]bool)

	checkExprInTerm := func(expr ir.Node, safe bool) {
		if expr == nil {
			return
		}
		var walk func(n ir.Node, parents []ir.Node)
		walk = func(n ir.Node, parents []ir.Node) {
			if n == nil {
				return
			}
			switch x := n.(type) {
			case *ir.AddrExpr:
				if base := frameBaseVar(x.X); base != nil && isFrameVar[base] {
					hasAddrUse[base] = true
					if !p.exprUseDoesNotEscape(fn, allStmts, g, x, parents, safe, nil, make(map[*ir.Name]bool)) {
						mayEscape[base] = true
					}
				}
			case *ir.SliceExpr:
				if x.X != nil && x.X.Type() != nil && x.X.Type().IsArray() {
					if base := frameBaseVar(x.X); base != nil && isFrameVar[base] {
						hasAddrUse[base] = true
						if !p.exprUseDoesNotEscape(fn, allStmts, g, x, parents, safe, nil, make(map[*ir.Name]bool)) {
							mayEscape[base] = true
						}
					}
				}
			case *ir.ClosureExpr:
				// Handled separately by closure capture analysis.
				return
			}
			parents = append(parents, n)
			ir.DoChildren(n, func(child ir.Node) bool {
				walk(child, parents)
				return false
			})
		}
		walk(expr, nil)
	}

	for _, bb := range g.blocks {
		for _, st := range bb.stmts {
			var walkStmt func(n ir.Node, parents []ir.Node)
			walkStmt = func(n ir.Node, parents []ir.Node) {
				if n == nil {
					return
				}
				switch x := n.(type) {
				case *ir.AddrExpr:
					if base := frameBaseVar(x.X); base != nil && isFrameVar[base] {
						hasAddrUse[base] = true
						if !p.exprUseDoesNotEscape(fn, allStmts, g, x, parents, true, nil, make(map[*ir.Name]bool)) {
							mayEscape[base] = true
						}
					}
				case *ir.SliceExpr:
					if x.X != nil && x.X.Type() != nil && x.X.Type().IsArray() {
						if base := frameBaseVar(x.X); base != nil && isFrameVar[base] {
							hasAddrUse[base] = true
							if !p.exprUseDoesNotEscape(fn, allStmts, g, x, parents, true, nil, make(map[*ir.Name]bool)) {
								mayEscape[base] = true
							}
						}
					}
				case *ir.ClosureExpr:
					return
				}
				parents = append(parents, n)
				ir.DoChildren(n, func(child ir.Node) bool {
					walkStmt(child, parents)
					return false
				})
			}
			walkStmt(st, nil)
		}

		p.forEachTermExpr(bb, checkExprInTerm)
	}

	if info.NonEscapingAddrVars == nil {
		info.NonEscapingAddrVars = make(map[*ir.Name]bool)
	}
	for nm := range hasAddrUse {
		if needBox[nm] {
			continue
		}
		if mayEscape[nm] {
			// Box escaping PAUTO locals (with explicit ODCL) so only the
			// individual variable is heap-allocated while the coroutine frame
			// stays pooled. Parameters/results fall back to closureKeepsFrame.
			if canBoxLocal[nm] {
				needBox[nm] = true
			}
		} else {
			info.NonEscapingAddrVars[nm] = true
		}
	}
}

// analyzeClosureCaptures inspects non-defer nested closures in g that capture
// outer variables of info.Orig:
//   - Read-only captures (never mutated in closure or after closure creation)
//     are recorded in info.ValCaptureVars so rebindNestedClosure snapshots their
//     value directly instead of retaining fVar.
//   - Mutable PAUTO captures are added to needBox so rebindNestedClosure
//     snapshots their *T heap box instead of retaining fVar.
func (p *Plan) analyzeClosureCaptures(info *FuncInfo, g *funcCFG, locals []*ir.Name, needFrame []bool, declBlocks [][]int, inCycle []bool, needBox map[*ir.Name]bool) {
	fn := info.Orig
	isFrameLocal := make(map[*ir.Name]bool)
	canBoxLocal := make(map[*ir.Name]bool)
	for i, nm := range locals {
		if needFrame[i] && !g.internalTemps[nm] {
			isFrameLocal[nm] = true
			if len(declBlocks[i]) > 0 {
				canBoxLocal[nm] = true
			}
		}
	}

	// Collect ALL closures (including defer closures and non-escaping local
	// closures) so mutation analysis sees every sibling closure that can modify
	// a shared variable, while tracking non-defer closures separately for
	// capture-mode decisions.
	deferClosures := make(map[*ir.Func]bool)
	var allClosures []*ir.Func
	seenAllClo := make(map[*ir.Func]bool)
	var closures []*ir.Func
	seenClo := make(map[*ir.Func]bool)
	closureBlock := make(map[*ir.Func]int)
	addClo := func(clo *ir.Func, bi int, isDefer bool) {
		if clo == nil || clo.ClosureParent != fn || isUnwrappableGoDeferWrapper(clo) {
			return
		}
		if !seenAllClo[clo] {
			seenAllClo[clo] = true
			allClosures = append(allClosures, clo)
		}
		if !isDefer && !seenClo[clo] {
			seenClo[clo] = true
			closures = append(closures, clo)
			closureBlock[clo] = bi
		}
	}
	for bi, bb := range g.blocks {
		for _, st := range bb.stmts {
			if ds, ok := st.(*ir.GoDeferStmt); ok && (ds.Op() == ir.ODEFER || ds.Op() == ir.OGO) {
				if call, ok := ds.Call.(*ir.CallExpr); ok {
					call = unwrapGoDeferCall(call)
					isDefer := ds.Op() == ir.ODEFER
					if ce, ok := call.Fun.(*ir.ClosureExpr); ok && ce.Func != nil {
						if isDefer {
							deferClosures[ce.Func] = true
						}
						addClo(ce.Func, bi, isDefer)
					}
					for _, a := range call.Args {
						ir.Visit(a, func(n ir.Node) {
							if ce, ok := n.(*ir.ClosureExpr); ok && ce.Func != nil {
								addClo(ce.Func, bi, false)
							}
						})
					}
				}
			}
			ir.Visit(st, func(n ir.Node) {
				if ce, ok := n.(*ir.ClosureExpr); ok && ce.Func != nil {
					addClo(ce.Func, bi, deferClosures[ce.Func])
				}
			})
		}
		// Also check terminator arguments (e.g. passing a closure to an awaited call).
		t := &bb.term
		visitTerm := func(n ir.Node) {
			if n == nil {
				return
			}
			ir.Visit(n, func(x ir.Node) {
				if ce, ok := x.(*ir.ClosureExpr); ok && ce.Func != nil {
					addClo(ce.Func, bi, false)
				}
			})
		}
		for _, a := range t.awaitArgs {
			visitTerm(a)
		}
		for _, a := range t.dynArgs {
			visitTerm(a)
		}
		visitTerm(t.dynFun)
		visitTerm(t.val)
		for _, c := range t.selCases {
			visitTerm(c.val)
		}
	}
	if len(closures) == 0 {
		return
	}

	// Count writes to every variable in Orig (and record which blocks write it).
	writeCount := make(map[*ir.Name]int)
	writeBlocks := make(map[*ir.Name]map[int]bool)
	recordWrite := func(bi int, n ir.Node) {
		if n == nil {
			return
		}
		if base := frameBaseVar(n); base != nil && base.Curfn == fn {
			writeCount[base]++
			if writeBlocks[base] == nil {
				writeBlocks[base] = make(map[int]bool)
			}
			writeBlocks[base][bi] = true
		}
	}
	recordMutable := func(bi int, n ir.Node) {
		if n == nil {
			return
		}
		if base := frameBaseVar(n); base != nil && base.Curfn == fn {
			writeCount[base] += 2 // address taken or array sliced -> treat as mutable
			if writeBlocks[base] == nil {
				writeBlocks[base] = make(map[int]bool)
			}
			writeBlocks[base][bi] = true
		}
	}
	for bi, bb := range g.blocks {
		// Resume epilogue writes into bb.
		for _, pred := range g.blocks {
			pt := &pred.term
			if pt.target != bb {
				continue
			}
			switch pt.kind {
			case termChanRecv:
				recordWrite(bi, pt.dst)
				recordWrite(bi, pt.okDst)
			case termIO, termIfaceIO:
				recordWrite(bi, pt.ioNDst)
				recordWrite(bi, pt.ioErrDst)
			case termAccept:
				recordWrite(bi, pt.acceptOutDst)
				recordWrite(bi, pt.acceptErrDst)
			case termAwait:
				for _, d := range pt.awaitDsts {
					recordWrite(bi, d)
				}
			case termDynAwait:
				for _, d := range pt.dynDsts {
					recordWrite(bi, d)
				}
			}
		}
		for _, st := range bb.stmts {
			ir.Visit(st, func(n ir.Node) {
				switch x := n.(type) {
				case *ir.AssignStmt:
					recordWrite(bi, x.X)
				case *ir.AssignOpStmt:
					recordWrite(bi, x.X)
				case *ir.AssignListStmt:
					for _, l := range x.Lhs {
						recordWrite(bi, l)
					}
				case *ir.RangeStmt:
					recordWrite(bi, x.Key)
					recordWrite(bi, x.Value)
				case *ir.CaseClause:
					if x.Var != nil {
						recordWrite(bi, x.Var)
					}
				case *ir.AddrExpr:
					recordMutable(bi, x.X)
				case *ir.SliceExpr:
					if x.X != nil && x.X.Type() != nil && x.X.Type().IsArray() {
						recordMutable(bi, x.X)
					}
				}
			})
		}
	}

	// Precompute reachability from any block bi.
	blockCanReachWrite := func(startBI int, v *ir.Name) bool {
		wb := writeBlocks[v]
		if len(wb) == 0 {
			return false
		}
		visited := make([]bool, len(g.blocks))
		stack := append([]*basicBlock(nil), g.blocks[startBI].succs...)
		for len(stack) > 0 {
			cur := stack[len(stack)-1]
			stack = stack[:len(stack)-1]
			if visited[cur.id] {
				continue
			}
			visited[cur.id] = true
			if wb[cur.id] {
				return true
			}
			stack = append(stack, cur.succs...)
		}
		return false
	}

	// Helper: check if closure (or any nested closure inside it) mutates,
	// writes fields/array elements of, takes the address of, or slices array target.
	var closureMutates func(cl *ir.Func, target *ir.Name) bool
	closureMutates = func(cl *ir.Func, target *ir.Name) bool {
		mutated := false
		ir.VisitList(cl.Body, func(n ir.Node) {
			if mutated {
				return
			}
			switch x := n.(type) {
			case *ir.AssignStmt:
				if frameBaseVar(x.X) == target {
					mutated = true
				}
			case *ir.AssignOpStmt:
				if frameBaseVar(x.X) == target {
					mutated = true
				}
			case *ir.AssignListStmt:
				for _, l := range x.Lhs {
					if frameBaseVar(l) == target {
						mutated = true
					}
				}
			case *ir.RangeStmt:
				if frameBaseVar(x.Key) == target || frameBaseVar(x.Value) == target {
					mutated = true
				}
			case *ir.AddrExpr:
				if frameBaseVar(x.X) == target {
					mutated = true
				}
			case *ir.SliceExpr:
				if x.X != nil && x.X.Type() != nil && x.X.Type().IsArray() && frameBaseVar(x.X) == target {
					mutated = true
				}
			case *ir.ClosureExpr:
				if x.Func != nil {
					for _, childCV := range x.Func.ClosureVars {
						if childCV.Outer != nil && childCV.Outer.Canonical() == target {
							if closureMutates(x.Func, childCV.Canonical()) {
								mutated = true
							}
						}
					}
				}
			}
		})
		return mutated
	}

	if info.ValCaptureVars == nil {
		info.ValCaptureVars = make(map[*ir.Name]bool)
	}
	if info.NonEscapingClosures == nil {
		info.NonEscapingClosures = make(map[*ir.Func]bool)
	}

	// Build full statement list to check whether any nested closure value is
	// strictly local (only called directly inside Orig, never escaping).
	var allStmts ir.Nodes
	for _, bb := range g.blocks {
		allStmts.Append(bb.stmts...)
	}
	for _, clo := range closures {
		if p.closureNeverEscapesOrig(fn, allStmts, g, clo) {
			info.NonEscapingClosures[clo] = true
		}
	}

	// First scan EVERY sibling closure (including non-escaping local closures
	// and defer closures) for mutations of any outer variable.
	capturedByAny := make(map[*ir.Name]bool)
	cannotValCap := make(map[*ir.Name]bool)

	for _, clo := range allClosures {
		for _, cv := range clo.ClosureVars {
			if cv.Outer == nil || cv.Outer.Curfn != fn {
				continue
			}
			c := cv.Outer.Canonical()
			if closureMutates(clo, cv.Canonical()) {
				cannotValCap[c] = true
			}
		}
	}

	// Next check every non-defer closure for value-capture safety. Only
	// escaping closures register variables in capturedByAny (non-escaping
	// closures never keep the frame alive), but non-escaping closures still
	// constrain cannotValCap because rebindNestedClosure applies ValCaptureVars
	// uniformly across all non-defer closures.
	for _, clo := range closures {
		isLocalClo := info.NonEscapingClosures[clo]
		cbi := closureBlock[clo]
		for _, cv := range clo.ClosureVars {
			if cv.Outer == nil || cv.Outer.Curfn != fn {
				continue
			}
			c := cv.Outer.Canonical()
			// Only consider variables that will live in FrameType (params/results/frame locals).
			if c.Class == ir.PAUTO && !isFrameLocal[c] {
				continue
			}
			if !isLocalClo {
				capturedByAny[c] = true
			}
			if c.Addrtaken() || needBox[c] || cannotValCap[c] {
				cannotValCap[c] = true
				continue
			}
			if c.Class == ir.PPARAM {
				if writeCount[c] > 0 {
					cannotValCap[c] = true
				}
			} else if c.Class == ir.PAUTO {
				// Safe to value-capture if written at most once, not in a cycle,
				// and not written in any block reachable from the closure's block
				// or in the same block (conservative against post-closure writes).
				if writeCount[c] > 1 || blockCanReachWrite(cbi, c) {
					cannotValCap[c] = true
				} else if writeBlocks[c][cbi] {
					// If written in the same block as clo, allow only if the write
					// strictly precedes the closure statement in bb.stmts.
					if !writePrecedesClosureInBlock(g.blocks[cbi], c, clo) {
						cannotValCap[c] = true
					}
				}
				for wbi := range writeBlocks[c] {
					if inCycle[wbi] {
						cannotValCap[c] = true
					}
				}
			} else {
				// PPARAMOUT (named results) or closure captures: treat as mutable.
				cannotValCap[c] = true
			}
		}
	}

	for c := range capturedByAny {
		if !cannotValCap[c] {
			info.ValCaptureVars[c] = true
		} else if c.Class == ir.PAUTO && canBoxLocal[c] {
			// Mutable PAUTO capture: box it as *T so closures hold *T instead of *Frame.
			needBox[c] = true
		}
	}
}

func writePrecedesClosureInBlock(bb *basicBlock, v *ir.Name, clo *ir.Func) bool {
	seenClo := false
	writeAfter := false
	for _, st := range bb.stmts {
		hasClo := false
		hasWrite := false
		ir.Visit(st, func(n ir.Node) {
			if ce, ok := n.(*ir.ClosureExpr); ok && ce.Func == clo {
				hasClo = true
			}
			switch x := n.(type) {
			case *ir.AssignStmt:
				if frameBaseVar(x.X) == v {
					hasWrite = true
				}
			case *ir.AssignOpStmt:
				if frameBaseVar(x.X) == v {
					hasWrite = true
				}
			case *ir.AssignListStmt:
				for _, l := range x.Lhs {
					if frameBaseVar(l) == v {
						hasWrite = true
					}
				}
			case *ir.RangeStmt:
				if frameBaseVar(x.Key) == v || frameBaseVar(x.Value) == v {
					hasWrite = true
				}
			case *ir.AddrExpr:
				if frameBaseVar(x.X) == v {
					hasWrite = true
				}
			case *ir.SliceExpr:
				if x.X != nil && x.X.Type() != nil && x.X.Type().IsArray() && frameBaseVar(x.X) == v {
					hasWrite = true
				}
			}
		})
		if hasClo {
			if hasWrite {
				// Same statement writes v and creates clo (e.g. f := func(){...}) -> conservative.
				return false
			}
			seenClo = true
		} else if seenClo && hasWrite {
			writeAfter = true
		}
	}
	return seenClo && !writeAfter
}

// closureNeverEscapesOrig reports whether nested closure literal clo is only
// invoked synchronously within Orig (e.g. `uerr := func(err error) error { ... }`
// in net/http.(*Client).do) and never leaks a pointer to Orig's frame.
func (p *Plan) closureNeverEscapesOrig(fn *ir.Func, allStmts ir.Nodes, g *funcCFG, clo *ir.Func) bool {
	// Ensure clo itself does not spawn goroutines or create deeper closures
	// that could capture Orig's frame.
	leaksInside := false
	ir.VisitList(clo.Body, func(n ir.Node) {
		if leaksInside {
			return
		}
		switch n.Op() {
		case ir.OGO, ir.OCLOSURE:
			leaksInside = true
		}
	})
	if leaksInside {
		return false
	}

	// Find every occurrence of clo.OClosure in g.blocks; each must either be
	// directly called or assigned to a non-Addrtaken PAUTO local `v` of fn
	// whose every use in g.blocks is a direct synchronous call `v(...)`.
	var localHolders []*ir.Name
	escaped := false
	checkCloExpr := func(root ir.Node) {
		var parents []ir.Node
		var walk func(n ir.Node)
		walk = func(n ir.Node) {
			if escaped || n == nil {
				return
			}
			if ce, ok := n.(*ir.ClosureExpr); ok && ce.Func == clo {
				if len(parents) == 0 {
					return
				}
				par := parents[len(parents)-1]
				switch par.Op() {
				case ir.OCALLFUNC:
					call := par.(*ir.CallExpr)
					if call.Fun == n && !call.GoDefer {
						return
					}
					escaped = true
				case ir.OAS:
					as := par.(*ir.AssignStmt)
					if as.Y == n {
						if nm, ok := as.X.(*ir.Name); ok && nm.Canonical().Class == ir.PAUTO && nm.Canonical().Curfn == fn && !nm.Canonical().Addrtaken() {
							localHolders = append(localHolders, nm.Canonical())
							return
						}
					}
					escaped = true
				default:
					escaped = true
				}
				return
			}
			parents = append(parents, n)
			ir.DoChildren(n, func(child ir.Node) bool {
				walk(child)
				return escaped
			})
			parents = parents[:len(parents)-1]
		}
		walk(root)
	}

	for _, st := range allStmts {
		checkCloExpr(st)
		if escaped {
			return false
		}
	}
	// If clo appears in any terminator argument (await/dynAwait/send/select), be conservative.
	for _, bb := range g.blocks {
		t := &bb.term
		checkTerm := func(n ir.Node) {
			if n == nil || escaped {
				return
			}
			ir.Visit(n, func(x ir.Node) {
				if ce, ok := x.(*ir.ClosureExpr); ok && ce.Func == clo {
					escaped = true
				}
			})
		}
		for _, a := range t.awaitArgs {
			checkTerm(a)
		}
		for _, a := range t.dynArgs {
			checkTerm(a)
		}
		checkTerm(t.dynFun)
		checkTerm(t.val)
		for _, c := range t.selCases {
			checkTerm(c.val)
		}
		if escaped {
			return false
		}
	}

	// Verify every local holder is only ever called directly (never passed/returned/captured/spawned).
	for _, holder := range localHolders {
		for _, st := range allStmts {
			var parents []ir.Node
			var walk func(n ir.Node)
			walk = func(n ir.Node) {
				if escaped || n == nil {
					return
				}
				if nm, ok := n.(*ir.Name); ok && nm.Canonical() == holder {
					if len(parents) == 0 {
						return
					}
					par := parents[len(parents)-1]
					switch par.Op() {
					case ir.ODCL:
						return
					case ir.OAS:
						if par.(*ir.AssignStmt).X == n {
							return
						}
						escaped = true
					case ir.OCALLFUNC:
						call := par.(*ir.CallExpr)
						if call.Fun == n && !call.GoDefer {
							return
						}
						escaped = true
					case ir.OEQ, ir.ONE:
						return
					default:
						escaped = true
					}
					return
				}
				if ce, ok := n.(*ir.ClosureExpr); ok && ce.Func != nil {
					for _, cv := range ce.Func.ClosureVars {
						if cv.Outer != nil && cv.Outer.Canonical() == holder {
							escaped = true
							return
						}
					}
					return
				}
				parents = append(parents, n)
				ir.DoChildren(n, func(child ir.Node) bool {
					walk(child)
					return escaped
				})
				parents = parents[:len(parents)-1]
			}
			walk(st)
			if escaped {
				return false
			}
		}
		// Check terminators: holder may only appear as dynFun of a synchronous termDynAwait or cond of termBranch.
		for _, bb := range g.blocks {
			t := &bb.term
			checkNoUse := func(n ir.Node) {
				if n == nil || escaped {
					return
				}
				ir.Visit(n, func(x ir.Node) {
					if nm, ok := x.(*ir.Name); ok && nm.Canonical() == holder {
						escaped = true
					}
				})
			}
			for _, a := range t.awaitArgs {
				checkNoUse(a)
			}
			for _, a := range t.dynArgs {
				checkNoUse(a)
			}
			checkNoUse(t.val)
			for _, c := range t.selCases {
				checkNoUse(c.val)
			}
			if escaped {
				return false
			}
		}
	}
	return true
}

// deferCoroDoesNotLeakByRef reports whether a deferred lowered coroutine callee
// cannot leak pointers to its parent's frame (it runs strictly before the
// parent calls coroReleaseFrame, so it only leaks if it spawns goroutines,
// creates nested closures, or takes escaping addresses of its by-ref captures).
func (p *Plan) deferCoroDoesNotLeakByRef(callee *ir.Func) bool {
	if callee == nil {
		return false
	}
	calleeInfo := p.Lowered[callee]
	if calleeInfo == nil {
		return false
	}
	byRefCaps := make(map[*ir.Name]bool)
	for i, cv := range callee.ClosureVars {
		if i < len(calleeInfo.CapByRef) && calleeInfo.CapByRef[i] {
			byRefCaps[cv.Canonical()] = true
		}
	}
	if len(byRefCaps) == 0 {
		return true
	}
	leaks := false
	ir.VisitList(callee.Body, func(n ir.Node) {
		if leaks {
			return
		}
		switch x := n.(type) {
		case *ir.GoDeferStmt:
			if x.Op() == ir.OGO {
				leaks = true
			}
		case *ir.ClosureExpr:
			leaks = true
		case *ir.AddrExpr:
			if base := frameBaseVar(x.X); base != nil && byRefCaps[base] {
				leaks = true
			}
		}
	})
	return !leaks
}
