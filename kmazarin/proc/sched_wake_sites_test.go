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
			s.funcs[fd.Name.Name] = fd
			s.file[fd.Name.Name] = name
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

func requireOnly(t *testing.T, what string, got []string, allowed ...string) {
	t.Helper()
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
		"wakeOrPark", "wakeOrParkHead", "applyParkedWake", "takeOwnWakeSchedLockHeld", "SaveThread0AndYield")
	requireOnly(t, "load of Thread.ContextSaved",
		keys(k.fieldAccessors("LoadUint32", "ContextSaved")),
		"wakeOrPark", "wakeOrParkHead")
	requireOnly(t, "call of enqueueReadyPrioritySchedLockHeld",
		k.callersOf("enqueueReadyPrioritySchedLockHeld"), "readyThreadWithKind")
	requireOnly(t, "call of RewindToSyscall (a wake's context change)",
		k.callersOf("RewindToSyscall"), "readyThreadWithKind")
	// A blocked thread is made Ready by the handshake or not at all. These
	// three used to set ThreadReady themselves.
	for _, fn := range []string{"ThreadWakeSleeper", "topHalfGCWakeImpl", "BlockForUringRecv"} {
		if contains(k.callersOf("enqueueReadySchedLockHeld"), fn) {
			t.Errorf("%s readies a blocked thread itself (enqueueReadySchedLockHeld); it must go through wakeOrPark", fn)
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
			"ThreadBlockSleep", "threadBlockFutexImpl", "idleWaitForReadyThread",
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
