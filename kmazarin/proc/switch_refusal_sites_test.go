package proc

import (
	"go/ast"
	"go/printer"
	"go/token"
	"sort"
	"strings"
	"testing"
)

// MAZ-284: a user thread's system calls run on m0 and its P. When an interrupt
// lets a user thread run while the Go runtime is in the middle of an update of
// m0 or that P, the next system call works on the half-done update. These read
// the kernel's source, like the tests in sched_wake_sites_test.go.

// callPositions returns where fn calls callee.
func callPositions(fn *ast.FuncDecl, callee string) []token.Pos {
	var out []token.Pos
	ast.Inspect(fn.Body, func(n ast.Node) bool {
		if c, ok := n.(*ast.CallExpr); ok && calleeName(c) == callee {
			out = append(out, c.Pos())
		}
		return true
	})
	return out
}

// guarded returns the body, as source text, of the if statement of fn whose
// condition calls callee, or "" if there is none.
func guarded(fset *token.FileSet, fn *ast.FuncDecl, callee string) string {
	body := ""
	ast.Inspect(fn.Body, func(n ast.Node) bool {
		i, ok := n.(*ast.IfStmt)
		if !ok {
			return true
		}
		ast.Inspect(i.Cond, func(n ast.Node) bool {
			if c, ok := n.(*ast.CallExpr); ok && calleeName(c) == callee {
				var b strings.Builder
				for _, s := range i.Body.List {
					printer.Fprint(&b, fset, s)
					b.WriteString("\n")
				}
				body = b.String()
			}
			return true
		})
		return true
	})
	return body
}

// checkThreadPreemptionImpl is the only way an interrupt takes the CPU from a
// running thread. It asks refuseSwitch before it does anything that leads to a
// switch.
func TestPreemptionAsksBeforeItSwitches(t *testing.T) {
	k := parseKernelDir(t, "kmazarin")
	fn := k.funcs["checkThreadPreemptionImpl"]
	if fn == nil {
		t.Fatal("checkThreadPreemptionImpl not found")
	}
	ask := callPositions(fn, "refuseSwitch")
	if len(ask) != 1 {
		t.Fatalf("checkThreadPreemptionImpl calls refuseSwitch %d times, want once", len(ask))
	}
	if got := guarded(k.fset, fn, "refuseSwitch"); got != "return 0\n" {
		t.Errorf("checkThreadPreemptionImpl does not simply return 0 when refuseSwitch says so, but: %q", got)
	}
	for _, later := range []string{"boostThread0ForPendingWork", "SaveContextFromFrame", "findReadyThreadSchedLockHeld", "SetCurrentThreadGlobal"} {
		at := callPositions(fn, later)
		if len(at) == 0 {
			t.Errorf("no call of %s in checkThreadPreemptionImpl; the check no longer matches the code", later)
		}
		for _, p := range at {
			if p < ask[0] {
				t.Errorf("checkThreadPreemptionImpl calls %s before refuseSwitch (%s)", later, k.fset.Position(p))
			}
		}
	}
}

// A futex wake switches to the woken thread. The runtime wakes threads while it
// holds locks (startTheWorldWithSema under sched.lock, for example), so the
// kernel's own wakes must look at m.locks first.
func TestFutexWakeAsksForLocks(t *testing.T) {
	k := parseKernelDir(t, "kmazarin")
	fn := k.funcs["ThreadWakeFutexWithSwitch"]
	if fn == nil {
		t.Fatal("ThreadWakeFutexWithSwitch not found")
	}
	if n := len(callPositions(fn, "runtimeLocksHeld")); n != 1 {
		t.Errorf("ThreadWakeFutexWithSwitch calls runtimeLocksHeld %d times, want once", n)
	}
	if got := guarded(k.fset, fn, "runtimeLocksHeld"); !strings.HasPrefix(got, "firstWoken = nil\n") {
		t.Errorf("ThreadWakeFutexWithSwitch does not drop the switch target when locks are held, but: %q", got)
	}
}

// interruptEntries are the Go functions that interrupt code reaches while the
// interrupted thread's runtime state may be half updated: called from the
// exception assembly, or through a function pointer by one that is.
var interruptEntries = []string{
	"timerIRQHandlerInternal", "ProcessDeadlinesTopHalf", "NonTimerIRQTopHalf",
	"checkThreadPreemptionImpl", "tryPickupWorkIdleCPU",
	"topHalfTimeUpdateAndFlush", "topHalfGCWakeImpl", "checkIOUringTimeoutFromTimer",
}

// Interrupt code may not use Go channels or start goroutines: a send takes the
// channel's lock, puts the receiver on m0's run queue and passes write
// barriers. It sets a flag instead, and thread 0's idle loop does the rest.
func TestInterruptCodeUsesNoChannels(t *testing.T) {
	k := parseKernelDir(t, "kmazarin")
	reached := map[string]string{} // function -> how it was reached
	var walk func(name, path string)
	walk = func(name, path string) {
		if _, seen := reached[name]; seen {
			return
		}
		reached[name] = path
		for key, fd := range k.funcs {
			// key is name, Recv.name, or either with " (file)".
			plain, _, _ := strings.Cut(key, " (")
			if plain[strings.LastIndex(plain, ".")+1:] != name {
				continue
			}
			ast.Inspect(fd.Body, func(n ast.Node) bool {
				what := ""
				switch n := n.(type) {
				case *ast.SendStmt:
					what = "sends on a channel"
				case *ast.SelectStmt:
					what = "selects on channels"
				case *ast.GoStmt:
					what = "starts a goroutine"
				case *ast.UnaryExpr:
					if n.Op == token.ARROW {
						what = "receives from a channel"
					}
				case *ast.CallExpr:
					if c := calleeName(n); c != "" {
						walk(c, path+" -> "+c)
					}
				}
				if what != "" {
					t.Errorf("%s: %s %s", k.fset.Position(n.Pos()), path, what)
				}
				return true
			})
		}
	}
	entries := append([]string(nil), interruptEntries...)
	sort.Strings(entries)
	for _, e := range entries {
		found := false
		for key := range k.funcs {
			plain, _, _ := strings.Cut(key, " (")
			found = found || plain == e
		}
		if !found {
			t.Errorf("%s not found; the check no longer matches the code", e)
		}
		walk(e, e)
	}
}
