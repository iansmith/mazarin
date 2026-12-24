package proc

import (
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"
)

// MAZ-279 / MAZ-227 — structural tests of the scheduler's block and wake
// paths. The scheduler is in the kernel's main package, which does not build
// for the host, so these read its source.
//
// What they prove: that each rule below has one implementation and no hand
// copy that can drift from it. Every hang these rules came from was a copy
// that had drifted: a wake recorded as pending on a path that never applies
// pending wakes, a block path that looked at the deadline queue before the
// thread was marked blocked, a next-thread selection without the fallback the
// other one had.
//
// What they do not prove: that the one implementation is right. The boot
// stage [schedtest] in maz/xfertest checks behaviour.

// schedSource is the parsed non-test Go source of one kernel directory.
type schedSource struct {
	fset  *token.FileSet
	funcs map[string]*ast.FuncDecl // by function name; methods as Recv.Name
	file  map[string]string        // function name -> file base name
}

func parseKernelDir(t *testing.T, rel string) *schedSource {
	t.Helper()
	dir := filepath.Join("..", rel)
	ents, err := os.ReadDir(dir)
	if err != nil {
		t.Fatalf("read %s: %v", dir, err)
	}
	s := &schedSource{fset: token.NewFileSet(), funcs: map[string]*ast.FuncDecl{}, file: map[string]string{}}
	for _, e := range ents {
		name := e.Name()
		if e.IsDir() || !strings.HasSuffix(name, ".go") || strings.HasSuffix(name, "_test.go") {
			continue
		}
		f, err := parser.ParseFile(s.fset, filepath.Join(dir, name), nil, 0)
		if err != nil {
			t.Fatalf("parse %s: %v", name, err)
		}
		for _, d := range f.Decls {
			fd, ok := d.(*ast.FuncDecl)
			if !ok || fd.Body == nil {
				continue
			}
			key := fd.Name.Name
			if fd.Recv != nil && len(fd.Recv.List) == 1 {
				typ := fd.Recv.List[0].Type
				if star, ok := typ.(*ast.StarExpr); ok {
					typ = star.X
				}
				if id, ok := typ.(*ast.Ident); ok {
					key = id.Name + "." + key
				}
			}
			// The same function in two files is an _arm64/_amd64 pair.
			// Keep both, so that a rule broken on one architecture shows.
			if _, dup := s.funcs[key]; dup {
				key += " (" + name + ")"
			}
			s.funcs[key] = fd
			s.file[key] = name
		}
	}
	if len(s.funcs) == 0 {
		t.Fatalf("no functions parsed from %s", dir)
	}
	return s
}

// calleeName is the called function's name: f for f(...) and x.f(...).
func calleeName(c *ast.CallExpr) string {
	switch fn := c.Fun.(type) {
	case *ast.Ident:
		return fn.Name
	case *ast.SelectorExpr:
		return fn.Sel.Name
	}
	return ""
}

// callersOf returns the functions that call callee, sorted.
func (s *schedSource) callersOf(callee string) []string {
	var out []string
	for name, fd := range s.funcs {
		found := false
		ast.Inspect(fd.Body, func(n ast.Node) bool {
			if c, ok := n.(*ast.CallExpr); ok && calleeName(c) == callee {
				found = true
			}
			return !found
		})
		if found {
			out = append(out, name)
		}
	}
	sort.Strings(out)
	return out
}

// atomicFieldAccess reports whether c is atomic.<op>(&x.<field>, ...) and, for
// a store, the text of the stored value.
func atomicFieldAccess(c *ast.CallExpr, op, field string) (value string, ok bool) {
	if calleeName(c) != op || len(c.Args) == 0 {
		return "", false
	}
	u, isAddr := c.Args[0].(*ast.UnaryExpr)
	if !isAddr || u.Op != token.AND {
		return "", false
	}
	sel, isSel := u.X.(*ast.SelectorExpr)
	if !isSel || sel.Sel.Name != field {
		return "", false
	}
	if len(c.Args) > 1 {
		switch v := c.Args[1].(type) {
		case *ast.BasicLit:
			value = v.Value
		case *ast.Ident:
			value = v.Name
		}
	}
	return value, true
}

// fieldAccessors returns the functions that apply the atomic op to the named
// Thread field, with the stored values seen in each.
func (s *schedSource) fieldAccessors(op, field string) map[string][]string {
	out := map[string][]string{}
	for name, fd := range s.funcs {
		ast.Inspect(fd.Body, func(n ast.Node) bool {
			if c, ok := n.(*ast.CallExpr); ok {
				if v, hit := atomicFieldAccess(c, op, field); hit {
					out[name] = append(out[name], v)
				}
			}
			return true
		})
	}
	return out
}

// requireOnly fails when got has a name that is not allowed. With names
// allowed, it also fails when got has none of them: then the search found
// nothing at all, a renamed field for example, and proves nothing.
func requireOnly(t *testing.T, what string, got []string, allowed ...string) {
	t.Helper()
	if len(allowed) > 0 && len(got) == 0 {
		t.Errorf("%s: found nowhere, not even in %v; the check no longer matches the code", what, allowed)
	}
	ok := map[string]bool{}
	for _, a := range allowed {
		ok[a] = true
	}
	for _, g := range got {
		if !ok[g] {
			t.Errorf("%s: found in %s; allowed only in %v", what, g, allowed)
		}
	}
}

func keys(m map[string][]string) []string {
	var out []string
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

// The wake handshake has one implementation. A wake that finds the target's
// context not yet saved is recorded in PendingWakeKind, and only the code
// that saves a context, or the blocked thread itself, may take it out again.
// A hand copy of "if ContextSaved == 0 { PendingWakeKind = kind }" is how a
// wake got recorded on paths where nothing would ever apply it.
func TestWakeHandshakeHasOneImplementation(t *testing.T) {
	k := parseKernelDir(t, "kmazarin")
	requireOnly(t, "store to Thread.PendingWakeKind",
		keys(k.fieldAccessors("StoreUint32", "PendingWakeKind")),
		"wakeOrParkAt", "applyParkedWake", "takeOwnWakeSchedLockHeld", "SaveThread0AndYield")
	requireOnly(t, "load of Thread.ContextSaved",
		keys(k.fieldAccessors("LoadUint32", "ContextSaved")),
		"wakeOrParkAt")
	requireOnly(t, "call of enqueueReadyPrioritySchedLockHeld",
		k.callersOf("enqueueReadyPrioritySchedLockHeld"), "readyThreadWithKind")
	requireOnly(t, "call of RewindToSyscall (a wake's context change)",
		k.callersOf("RewindToSyscall"), "readyThreadWithKind")
	// A blocked thread is made Ready by the handshake or not at all. The
	// other functions here ready a thread that is new, or that is running and
	// is being preempted or yields: no wake is involved.
	readiers := k.assignersOfState("ThreadReady")
	if !contains(readiers, "readyThreadWithKind") {
		t.Errorf("readyThreadWithKind does not assign ThreadReady: %v", readiers)
	}
	requireOnly(t, "assignment of ThreadReady to a thread's State",
		readiers,
		"readyThreadWithKind",       // the handshake
		"createCloneExecThreadImpl", // a new thread
		"testRuntimeReadiness",      // a boot check on a Thread of its own
		// The running thread, preempted or yielding.
		"SaveThread0AndYield", "checkThreadPreemptionImpl", "boostThread0ForPendingWork", "doContextSwitchImpl")
}

// assignersOfState returns the functions with an assignment x.State = value.
func (s *schedSource) assignersOfState(value string) []string {
	var out []string
	for name, fd := range s.funcs {
		found := false
		ast.Inspect(fd.Body, func(n ast.Node) bool {
			as, ok := n.(*ast.AssignStmt)
			if !ok || len(as.Lhs) != len(as.Rhs) {
				return true
			}
			for i, l := range as.Lhs {
				sel, isSel := l.(*ast.SelectorExpr)
				id, isID := as.Rhs[i].(*ast.Ident)
				if isSel && isID && sel.Sel.Name == "State" && id.Name == value {
					found = true
				}
			}
			return true
		})
		if found {
			out = append(out, name)
		}
	}
	sort.Strings(out)
	return out
}

// YieldToReadyThread stores the running thread's registers in its
// ThreadContext and then blocks it. A timer interrupt that preempts the thread
// in between stores ITS registers in the same place (checkThreadPreemptionImpl
// saves before it decides anything), and the thread later resumes inside
// SaveThread0AndYield with its deadline already used up, where it yields again
// and again instead of returning to its caller. So interrupts are off from
// before the first store until the thread has left, or, when there is no
// thread to switch to, until its registers have been read back.
func TestYieldSavesItsContextWithInterruptsOff(t *testing.T) {
	for _, c := range []struct {
		file          string
		save, mask    string // read the caller's interrupt state; interrupts off
		test, restore string // the no-switch return: look at the saved state; put it back
	}{
		{"abi_stubs_arm64.s", "MRS\tDAIF, R2", "MSR\t$2, DAIFSet", "AND\t$0x3C0, R0", "MSR\tR0, DAIF"},
		{"abi_stubs_amd64.s", "PUSHFQ", "CLI", "TESTQ\t$0x200, AX", "STI"},
	} {
		src, err := os.ReadFile(filepath.Join("..", "kmazarin", c.file))
		if err != nil {
			t.Fatal(err)
		}
		_, body, ok := strings.Cut(string(src), "TEXT ·YieldToReadyThread(SB)")
		if !ok {
			t.Fatalf("%s: YieldToReadyThread not found", c.file)
		}
		if next := strings.Index(body, "\nTEXT "); next >= 0 {
			body = body[:next]
		}
		// The code alone: a comment may name an instruction.
		var lines []string
		for _, l := range strings.Split(body, "\n") {
			l, _, _ = strings.Cut(l, "//")
			lines = append(lines, strings.TrimSpace(l))
		}
		index := func(from int, match func(string) bool) int {
			for i := from; i < len(lines); i++ {
				if match(lines[i]) {
					return i
				}
			}
			return -1
		}
		is := func(want string) func(string) bool { return func(l string) bool { return l == want } }
		uses := func(l string) bool {
			return strings.Contains(l, "ThreadContext_") || strings.HasPrefix(l, "CTX_GPRS(") || strings.HasPrefix(l, "FP_RESTORE(")
		}
		mask, first := index(0, is(c.mask)), index(0, uses)
		if mask < 0 || first < 0 || mask > first {
			t.Errorf("%s: YieldToReadyThread uses the ThreadContext (code line %d) before it masks interrupts (%q at %d)", c.file, first, c.mask, mask)
		}
		// Read after the mask, the state would always say "masked", and every
		// thread that yields would come back with interrupts off for good.
		if save := index(0, is(c.save)); save < 0 || save > mask {
			t.Errorf("%s: the caller's interrupt state (%q, code line %d) is not read before the mask (%d)", c.file, c.save, save, mask)
		}
		ret := index(0, is("yield_restore_return:"))
		if ret < 0 {
			t.Fatalf("%s: no yield_restore_return label", c.file)
		}
		restore := index(ret, is(c.restore))
		if restore < 0 {
			t.Errorf("%s: the no-switch return does not put the caller's interrupt state back (%q)", c.file, c.restore)
			continue
		}
		if test := index(ret, is(c.test)); test < 0 || test > restore {
			t.Errorf("%s: the no-switch return changes the interrupt state without looking at the saved one (%q)", c.file, c.test)
		}
		if late := index(restore, uses); late >= 0 {
			t.Errorf("%s: the no-switch return reads the ThreadContext (code line %d) after interrupts are back on (%d)", c.file, late, restore)
		}
	}
}

// The Go half of the same rule: SaveThread0AndYield runs with the context
// saved and interrupts off, so neither it nor the search for the next thread
// may turn them on.
func TestYieldNeverEnablesInterrupts(t *testing.T) {
	k := parseKernelDir(t, "kmazarin")
	path := []string{"SaveThread0AndYield", "findReadyThreadPreferDifferentShepherdSchedLockHeld"}
	for _, fn := range path {
		if k.funcs[fn] == nil {
			t.Fatalf("%s not found", fn)
		}
	}
	for _, on := range []string{"EnableIRQs", "WaitForInterrupt"} {
		callers := k.callersOf(on)
		if len(callers) == 0 {
			t.Errorf("no call of %s found; the check no longer matches the code", on)
		}
		for _, fn := range intersect(callers, path) {
			t.Errorf("%s calls %s: a preemption there overwrites the yield's saved context", fn, on)
		}
	}
}

// A path that stores ContextSaved = 0 promises that a context save follows and
// stores 1. YieldToReadyThread saves thread 0's context in assembly BEFORE it
// calls SaveThread0AndYield, and no save follows: a 0 stored there stays 0,
// and every later wake of thread 0 (its sleep deadline, the drain of a full
// console ring) is recorded as pending and never applied.
func TestThread0YieldMarksItsContextSaved(t *testing.T) {
	k := parseKernelDir(t, "kmazarin")
	stores := k.fieldAccessors("StoreUint32", "ContextSaved")
	vals, ok := stores["SaveThread0AndYield"]
	if !ok {
		t.Fatalf("SaveThread0AndYield does not store ContextSaved; it must store 1 where it blocks thread 0")
	}
	for _, v := range vals {
		if v != "1" {
			t.Errorf("SaveThread0AndYield stores ContextSaved = %s; its context is already saved, so only 1 is right", v)
		}
	}
	// Every other store of 0 is in a block path whose caller hands the
	// returned context to the system-call exit, which saves through
	// doContextSwitchImpl. A new name here needs the same argument.
	blockPaths := []string{
		"BlockForDelegatedSyscall", "BlockForWaitingIO", "BlockForUringRecv", "UringSendKernel",
		"BlockForIOUring", "blockAndSwitch", "BlockForDirtyNotify", "ThreadBlockSoftIRQ",
		"BlockOnSlot", "CloneVforkThread", "threadBlockFutexImpl", "ThreadBlockSleep",
	}
	allowed := map[string]bool{"SaveThread0AndYield": true, "doContextSwitchImpl": true, "takeOwnWakeSchedLockHeld": true}
	for _, b := range blockPaths {
		allowed[b] = true
	}
	for name, vs := range stores {
		if !allowed[name] {
			t.Errorf("%s stores ContextSaved (%v) and is not a known block path", name, vs)
		}
	}
	if vs := stores["doContextSwitchImpl"]; len(vs) != 1 || vs[0] != "1" {
		t.Errorf("doContextSwitchImpl must store ContextSaved = 1 once, found %v", vs)
	}
}

// The deadline of a sleep or a timed futex wait is put on the queue by the
// block path, under the same lock hold that marks the thread blocked. Put on
// the queue by the system call before that, it can expire and be taken off
// while the thread is still Running, and is then thrown away: the thread
// sleeps with no deadline. That is the [bwstress] hang.
func TestSleepDeadlineIsArmedByTheBlockPath(t *testing.T) {
	sc := parseKernelDir(t, "ksyscall")
	for _, caller := range sc.callersOf("AddDeadlineStatic") {
		switch caller {
		case "SyscallNanosleep", "syscallFutexInternal", "SyscallEpollPwait":
			t.Errorf("%s (%s) arms its own deadline with AddDeadlineStatic before it blocks; "+
				"pass the deadline to the block function instead", caller, sc.file[caller])
		}
	}
	k := parseKernelDir(t, "kmazarin")
	for _, fn := range []string{"ThreadBlockSleep", "threadBlockFutexImpl"} {
		fd := k.funcs[fn]
		if fd == nil {
			t.Fatalf("%s not found", fn)
		}
		hasDeadline := false
		for _, p := range fd.Type.Params.List {
			for _, n := range p.Names {
				if n.Name == "deadline" {
					hasDeadline = true
				}
			}
		}
		if !hasDeadline {
			t.Errorf("%s has no deadline parameter", fn)
		}
	}
}

// One next-thread selection for every path that blocks the current thread,
// and one idle wait. The futex and sleep paths had their own copies, which
// scanned the deadline queue before the thread was marked blocked and did not
// fall back to thread 0.
func TestBlockPathsShareNextThreadSelection(t *testing.T) {
	k := parseKernelDir(t, "kmazarin")
	requireOnly(t, "call of findReadyUserspaceThreadSchedLockHeld",
		k.callersOf("findReadyUserspaceThreadSchedLockHeld"),
		"readyThreadForSchedLockHeld", "ThreadFindReady")
	requireOnly(t, "call of processStaticDeadlinesSchedLockHeld",
		k.callersOf("processStaticDeadlinesSchedLockHeld"),
		"findNextThreadForBlockSchedLockHeld", "KernelIdleLoop", "ProcessDeadlinesTopHalf")
	requireOnly(t, "call of WaitForInterrupt from a block path",
		intersect(k.callersOf("WaitForInterrupt"), []string{
			"ThreadBlockSleep", "threadBlockFutexImpl",
		}))
	for _, fn := range []string{"ThreadBlockSleep", "threadBlockFutexImpl"} {
		if !contains(k.callersOf("waitForNextOrOwnWakeSchedLockHeld"), fn) {
			t.Errorf("%s does not use waitForNextOrOwnWakeSchedLockHeld", fn)
		}
	}
	if !contains(k.callersOf("findNextThreadForBlockSchedLockHeld"), "waitForNextOrOwnWakeSchedLockHeld") {
		t.Errorf("waitForNextOrOwnWakeSchedLockHeld does not use findNextThreadForBlockSchedLockHeld")
	}
}

func contains(list []string, s string) bool {
	for _, l := range list {
		if l == s {
			return true
		}
	}
	return false
}

func intersect(a, b []string) []string {
	var out []string
	for _, x := range a {
		if contains(b, x) {
			out = append(out, x)
		}
	}
	return out
}
