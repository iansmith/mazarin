package proc

import (
	"go/ast"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"testing"
)

// MAZ-228: a new thread must not see what the last owner of its slot in the
// kernel's thread table left there. ds.StaticList clears a slot when it hands
// it out (static_list_test.go in kmazarin/ds checks that). The tests here
// check that the kernel gets its slots that way and no other, and that the
// clear is code the exception stack can run.

// inUseWriters returns the functions that assign to an element of a slice or
// array called name, or to an element of a field called name.
func (s *schedSource) inUseWriters(name string) []string {
	var out []string
	for fn, fd := range s.funcs {
		found := false
		ast.Inspect(fd.Body, func(n ast.Node) bool {
			as, ok := n.(*ast.AssignStmt)
			if !ok {
				return true
			}
			for _, l := range as.Lhs {
				ix, ok := l.(*ast.IndexExpr)
				if !ok {
					continue
				}
				switch x := ix.X.(type) {
				case *ast.Ident:
					found = found || x.Name == name
				case *ast.SelectorExpr:
					found = found || x.Sel.Name == name
				}
			}
			return true
		})
		if found {
			out = append(out, fn)
		}
	}
	sort.Strings(out)
	return out
}

// threadListCall reports whether n is threadList.<method>(...).
func threadListCall(n ast.Node, method string) bool {
	c, ok := n.(*ast.CallExpr)
	if !ok {
		return false
	}
	sel, ok := c.Fun.(*ast.SelectorExpr)
	if !ok || sel.Sel.Name != method {
		return false
	}
	x, ok := sel.X.(*ast.Ident)
	return ok && x.Name == "threadList"
}

// A creator that marks a slot used by hand skips the clear.
func TestThreadSlotsAreTakenOnlyFromTheList(t *testing.T) {
	k := parseKernelDir(t, "kmazarin")
	requireOnly(t, "write to threadListInUse", k.inUseWriters("threadListInUse"))
	requireOnly(t, "write to an InUse element", k.inUseWriters("InUse"))

	var takers []string
	for name, fd := range k.funcs {
		ast.Inspect(fd.Body, func(n ast.Node) bool {
			if threadListCall(n, "Allocate") || threadListCall(n, "ReservedSet") {
				takers = append(takers, name)
			}
			return true
		})
	}
	sort.Strings(takers)
	if len(takers) == 0 {
		t.Fatal("no call of threadList.Allocate or ReservedSet found; the check no longer matches the code")
	}

	// ReservedSet clears the slot, and ReservedGet returns the element
	// before that. A field set in between is lost, also one that a function
	// sets through a pointer, so any use of a field counts.
	for _, name := range takers {
		var set, firstField ast.Node
		ast.Inspect(k.funcs[name].Body, func(n ast.Node) bool {
			if set == nil && n != nil && threadListCall(n, "ReservedSet") {
				set = n
			}
			if sel, ok := n.(*ast.SelectorExpr); ok && firstField == nil {
				if x, ok := sel.X.(*ast.Ident); ok && (x.Name == "t" || x.Name == "t0") {
					firstField = sel
				}
			}
			return true
		})
		if firstField == nil {
			t.Errorf("%s takes a thread slot, but no use of a field of t or t0 was found; the check no longer matches the code", name)
			continue
		}
		if set != nil && set.Pos() > firstField.Pos() {
			t.Errorf("%s uses a field of the thread (%s) before ReservedSet clears the slot (%s)",
				name, k.fset.Position(firstField.Pos()), k.fset.Position(set.Pos()))
		}
	}

	// SetupForUserspace sets only the registers that do not start at zero.
	requireOnly(t, "call of SetupForUserspace (needs a cleared slot)",
		k.callersOf("SetupForUserspace"), "createCloneExecThreadImpl")
}

// The clear also runs in system call handlers: on the exception stack, with
// interrupts off and on a borrowed g0. A stack growth check there is a crash,
// and so can a garbage collector write barrier be. The source looks harmless (`*p = zero` is
// enough to get a call of runtime.wbZero), so this reads the built ARM64
// kernel, like the ERET guard test in this package. It looks at the code that
// comes from static_list.go, in the functions that take a slot as well,
// because the compiler may inline it there.
func TestThreadSlotClearNeedsNoRuntimeHelp(t *testing.T) {
	elfPath := filepath.Join(repoRootFromPackageDir(t), "build", "kmazarin.elf")
	if _, err := os.Stat(elfPath); err != nil {
		t.Fatalf("%v; run the tests with `go tool task test`, which builds the ARM64 kernel first", err)
	}
	creators := []string{"InitThreads", "CloneThread", "CloneVforkThread", "createCloneExecThreadImpl"}
	out, err := exec.Command("go", "tool", "objdump", "-s",
		`\.(`+strings.Join(creators, "|")+`)$|StaticList\[.*main\.Thread`, elfPath).Output()
	if err != nil {
		t.Fatalf("go tool objdump %s: %v", elfPath, err)
	}
	text := string(out)
	for _, fn := range creators {
		if !strings.Contains(text, "."+fn+"(SB) ") {
			t.Errorf("no function %s in %s; the check no longer matches the code", fn, elfPath)
		}
	}
	// The getters of static_list.go are inlined in the creators, so lines from
	// that file alone do not show that the clear was looked at.
	for _, fn := range []string{"Allocate", "ReservedSet"} {
		if !strings.Contains(text, "])."+fn+"(SB) ") {
			t.Errorf("no function %s of threadList's type in %s; the check no longer matches the code", fn, elfPath)
		}
	}
	for _, line := range strings.Split(text, "\n") {
		if !strings.HasPrefix(strings.TrimSpace(line), "static_list.go:") {
			continue
		}
		_, callee, isCall := strings.Cut(line, "CALL ")
		if !isCall {
			continue
		}
		switch callee = strings.TrimSpace(callee); {
		case callee == "runtime.panicBounds(SB)", callee == "runtime.gopanic(SB)":
			// The bounds checks and the "no free slots" panic.
		case strings.HasSuffix(callee, "]).take(SB)"):
			// The clear itself, when it is not inlined.
		default:
			t.Errorf("handing out a thread slot calls %s:\n%s", callee, line)
		}
	}
}
