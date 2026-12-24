// The mazlink smoke test's plugin host: a Linux program that loads
// plugin.maz with mazdl and checks, while the plugin's code runs, that
// host and plugin are one Go program with one runtime.
//
// It is built by the root Taskfile (mazlink-smoke-build) with the
// flags a production host gets, except -tags mazhost; the Taskfile says
// why. smoke/run-smoke.sh runs it in a container.
//
// The checks, each of which exits non-zero with a message:
//
//  1. Hello, Bump and Stress, called through Handle.Sym, return what
//     the plugin's source says, and the plugin's code finds runtime.GC
//     at the address the host's code finds it at: one runtime.
//  2. Each system goroutine that every Go program starts exists exactly
//     once in the host's runtime, and each lazily started one at most
//     once: loading a plugin neither stops one nor starts one again. A
//     second runtime's goroutines would not be listed; check 1 is for
//     that. See systemDump for where the list comes from.
//  3. What the plugin allocates shows in the host's MemStats.
//  4. A second 1000-iteration Stress returns the right string.
//
// MAZSMOKE_INJECT selects one of the smoke test's negative controls:
// other-runtime for check 1; for check 2 see ownStack and injectDuplicate.
package main

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"reflect"
	"runtime"
	"syscall"
	"time"
	"unsafe"

	"mazzy/mazarin/mazdl"
)

func die(format string, args ...any) {
	fmt.Fprintf(os.Stderr, format+"\n", args...)
	os.Exit(1)
}

// funcPtr converts an address returned by mazdl Handle.Sym into a Go
// func of type T. T must be a func type matching the plugin symbol's
// signature; mazdl has no type information to validate this, so a
// mismatch is a run-time crash. Same escape hatch mazhost/load.go uses.
func funcPtr[T any](addr uintptr) T {
	fv := &struct{ fn uintptr }{fn: addr}
	return *(*T)(unsafe.Pointer(&fv))
}

// System goroutines, by entry function. These three are started by
// every Go program before main.main runs: forcegchelper by an init
// function of the runtime, the other two by gcenable.
var exactlyOnce = []string{
	"runtime.forcegchelper",
	"runtime.bgsweep",
	"runtime.bgscavenge",
}

// Started on demand, so none is legal; two are not. The finalizer
// goroutine starts with the first SetFinalizer.
var atMostOnce = []string{
	"runtime.runFinalizers",
	// Not started when GOMAXPROCS is set in the environment.
	"runtime.updateMaxProcsGoroutine",
}

// roleEnv marks the child process that systemDump starts.
const roleEnv = "MAZSMOKE_ROLE"

// systemDump returns the stack traces of all goroutines, system
// goroutines included, of a process that has loaded the plugin and run
// its code.
//
// A process cannot list its own system goroutines: runtime.Stack leaves
// them out whatever GOTRACEBACK says (it forces the traceback level to
// 1 for its duration), and so do the goroutine profiles. That is why
// this check counted 0 of everything and passed, for as long as it only
// asked for "not more than one" (MAZ-258). The runtime does print them
// when a program dies of a fatal signal. So the host starts itself
// again as a child that loads the plugin the same way, calls into it,
// and sends itself SIGQUIT; the dump is the child's stderr. The child
// runs with GOTRACEBACK=system, the documented setting for "include
// system goroutines"; as of Go 1.26 a fatal-signal dump has them under
// any setting.
func systemDump(plugin string) []byte {
	exe, err := os.Executable()
	if err != nil {
		die("mazlink smoke: os.Executable: %v", err)
	}
	cmd := exec.Command(exe, plugin)
	cmd.Env = append(os.Environ(), "GOTRACEBACK=system", roleEnv+"=dump")
	var dump bytes.Buffer
	cmd.Stderr = &dump
	err = cmd.Run()
	// The runtime exits with status 2 after the dump.
	var exit *exec.ExitError
	if !errors.As(err, &exit) || exit.ExitCode() != 2 || !bytes.Contains(dump.Bytes(), []byte("SIGQUIT: quit")) {
		die("mazlink smoke: exit2 FAIL: the child did not end in a SIGQUIT dump (%v); its stderr:\n%s", err, dump.Bytes())
	}
	return dump.Bytes()
}

// ownStack is what the check used to count: runtime.Stack of this
// process. It is kept as a negative control (MAZSMOKE_INJECT=own-stack):
// it lists no system goroutine, so the check must fail on it.
func ownStack() []byte {
	for size := 1 << 16; ; size *= 2 {
		buf := make([]byte, size)
		if n := runtime.Stack(buf, true); n < size {
			return buf[:n]
		}
	}
}

// dumpAndDie is the child's side of systemDump.
func dumpAndDie() {
	if err := syscall.Kill(syscall.Getpid(), syscall.SIGQUIT); err != nil {
		die("mazlink smoke: kill(SIGQUIT): %v", err)
	}
	time.Sleep(10 * time.Second)
	die("mazlink smoke: SIGQUIT did not end the process")
}

// countGoroutines counts the goroutines in a dump that have fn on
// their stack. A frame is printed as
//
//	pkg.func(args)
//		file:line +0xoffset
//
// so it is a line that starts with fn + "(". The functions counted here
// are goroutine entry points: nothing else calls them.
func countGoroutines(dump []byte, fn string) int {
	needle := []byte("\n" + fn + "(")
	return bytes.Count(dump, needle)
}

// checkSingletons returns one message per system goroutine that does
// not exist the right number of times.
func checkSingletons(dump []byte) []string {
	var bad []string
	for _, fn := range exactlyOnce {
		if got := countGoroutines(dump, fn); got != 1 {
			bad = append(bad, fmt.Sprintf("%s appears %d times, want exactly 1", fn, got))
		}
	}
	for _, fn := range atMostOnce {
		if got := countGoroutines(dump, fn); got > 1 {
			bad = append(bad, fmt.Sprintf("%s appears %d times, want at most 1", fn, got))
		}
	}
	return bad
}

// injectDuplicate is the negative control for the singleton check. It
// returns the dump with the record of the forcegchelper goroutine in it
// twice, which is what the dump would show had loading the plugin run the
// runtime's start-up code again. The record is the real one; only its
// repetition is made up.
func injectDuplicate(dump []byte) []byte {
	for _, rec := range bytes.Split(dump, []byte("\n\n")) {
		if bytes.Contains(rec, []byte("\nruntime.forcegchelper(")) {
			return append(append(append([]byte{}, dump...), "\n\n"...), rec...)
		}
	}
	die("mazlink smoke: MAZSMOKE_INJECT: the dump has no forcegchelper goroutine to duplicate")
	return nil
}

// stressBytes is a loose lower bound on the heap churn a 1000-iter
// Stress() call should produce — 1000 iterations of fmt.Sprintf +
// map inserts allocates far more than this. Tuned conservatively so
// that GOGC timing variation doesn't flake the check.
const stressBytes = 16 * 1024

func main() {
	if len(os.Args) != 2 {
		fmt.Fprintf(os.Stderr, "usage: %s <plugin.maz>\n", os.Args[0])
		os.Exit(2)
	}
	path := os.Args[1]

	if _, err := mazdl.RegisterHost(); err != nil {
		die("mazdl.RegisterHost: %v", err)
	}

	h, err := mazdl.Open(path)
	if err != nil {
		die("mazdl.Open(%q): %v", path, err)
	}

	// -------- Exit #1: Hello + Bump + first Stress --------
	helloAddr, err := h.Sym("Hello")
	if err != nil {
		die("Sym(Hello): %v", err)
	}
	hello := funcPtr[func() string](helloAddr)
	if got := hello(); got != "hello from mazlink plugin" {
		die("mazlink smoke: exit1 FAIL: Hello() returned %q", got)
	}

	bumpAddr, err := h.Sym("Bump")
	if err != nil {
		die("Sym(Bump): %v", err)
	}
	bump := funcPtr[func() int](bumpAddr)
	// Two calls: the second sees what the first left in the plugin's data.
	if a, b := bump(), bump(); a != 1 || b != 2 {
		die("mazlink smoke: exit1 FAIL: Bump() returned %d, then %d; want 1, then 2", a, b)
	}

	stressAddr, err := h.Sym("Stress")
	if err != nil {
		die("Sym(Stress): %v", err)
	}
	stress := funcPtr[func(int) string](stressAddr)
	if got := stress(8); got != "stressed 8 times" {
		die("mazlink smoke: exit1 FAIL: Stress(8) returned %q", got)
	}

	// The plugin's runtime is this one: an address inside the runtime that
	// the plugin's code resolves is the address the host's code resolves.
	// A plugin bound to a second runtime would give that runtime's. The
	// goroutine count below cannot see this: a dump lists the goroutines
	// of the runtime that prints it, and of no other.
	rtAddr, err := h.Sym("RuntimeAddr")
	if err != nil {
		die("Sym(RuntimeAddr): %v", err)
	}
	theirs, ours := funcPtr[func() uintptr](rtAddr)(), reflect.ValueOf(runtime.GC).Pointer()
	if os.Getenv("MAZSMOKE_INJECT") == "other-runtime" {
		fmt.Println("mazlink smoke: MAZSMOKE_INJECT: moving the runtime address the plugin reported")
		theirs++
	}
	if theirs != ours {
		die("mazlink smoke: exit1 FAIL: the plugin is bound to another runtime: its runtime.GC is at %#x, the host's at %#x", theirs, ours)
	}

	fmt.Println("mazlink smoke: exit1 ok")

	if os.Getenv(roleEnv) == "dump" {
		dumpAndDie()
	}

	// -------- Exit #2: singleton goroutines --------
	var dump []byte
	switch inject := os.Getenv("MAZSMOKE_INJECT"); inject {
	case "":
		dump = systemDump(path)
	case "own-stack":
		fmt.Println("mazlink smoke: MAZSMOKE_INJECT: counting in runtime.Stack of this process, which lists no system goroutine")
		dump = ownStack()
	case "dup-sysgoroutine":
		fmt.Println("mazlink smoke: MAZSMOKE_INJECT: duplicating the forcegchelper goroutine's record in the dump")
		dump = injectDuplicate(systemDump(path))
	default:
		die("mazlink smoke: unknown MAZSMOKE_INJECT=%q", inject)
	}
	if bad := checkSingletons(dump); len(bad) > 0 {
		for _, msg := range bad {
			fmt.Fprintf(os.Stderr, "mazlink smoke: singleton check: %s\n", msg)
		}
		fmt.Fprintf(os.Stderr, "mazlink smoke: the goroutines in the dump that was counted:\n")
		for _, line := range bytes.Split(dump, []byte("\n")) {
			if bytes.HasPrefix(line, []byte("goroutine ")) {
				fmt.Fprintf(os.Stderr, "    %s\n", line)
			}
		}
		die("mazlink smoke: exit2 FAIL (%d system goroutines miscounted)", len(bad))
	}
	fmt.Printf("mazlink smoke: exit2 ok (%d system goroutines, each exactly once)\n", len(exactlyOnce))

	// -------- Exit #3: plugin allocations in host MemStats --------
	var m0, m1 runtime.MemStats
	runtime.ReadMemStats(&m0)
	_ = stress(1000)
	runtime.ReadMemStats(&m1)
	delta := m1.TotalAlloc - m0.TotalAlloc
	if delta < stressBytes {
		die("mazlink smoke: exit3 FAIL: TotalAlloc delta %d < %d (plugin alloc not visible to host heap?)", delta, stressBytes)
	}
	fmt.Printf("mazlink smoke: exit3 ok (TotalAlloc delta=%d bytes)\n", delta)

	// -------- Exit #4: 1000-iteration stress clean --------
	// One stress(1000) already ran above for the MemStats check;
	// repeat to catch any residual state that breaks on re-entry.
	out := stress(1000)
	if out != "stressed 1000 times" {
		die("mazlink smoke: exit4 FAIL: stress(1000) returned %q", out)
	}
	fmt.Println("mazlink smoke: exit4 ok")
}
