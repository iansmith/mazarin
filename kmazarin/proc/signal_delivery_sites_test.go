package proc

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// A signal waits in the thread until some code that gives the thread the CPU
// delivers it. The switch from a blocking system call, the commonest one, did
// not, so on a quiet machine a signal could wait for minutes. These read the
// kernel's source, like the tests in sched_wake_sites_test.go.

// Every function that makes another thread the current one delivers its
// signals.
func TestEverySwitchDeliversSignals(t *testing.T) {
	k := parseKernelDir(t, "kmazarin")
	elsewhere := map[string]string{
		"tryPickupWorkIdleCPU":       "its caller checkThreadPreemptionImpl delivers",
		"boostThread0ForPendingWork": "thread 0 is the kernel's and gets no signals",
		"InitThreads":                "makes thread 0 the first current thread",
		// Self-tests at boot, before any program runs.
		"runContextMarshalSelfTest":    "self-test",
		"saveFromSyntheticFrame":       "self-test",
		"saveFromSyntheticKernelFrame": "self-test",
	}
	switchers := k.callersOf("SetCurrentThreadGlobal")
	for _, must := range []string{"doContextSwitchImpl", "checkThreadPreemptionImpl", "SaveThread0AndYield"} {
		if !contains(switchers, must) {
			t.Errorf("%s does not call SetCurrentThreadGlobal: this test looks for the wrong name", must)
		}
	}
	for _, name := range switchers {
		// A function with one version for each architecture is listed as
		// "name (file)" for the second one.
		base, _, _ := strings.Cut(name, " ")
		if elsewhere[base] != "" {
			continue
		}
		fn := k.funcs[name]
		if fn == nil {
			t.Fatalf("no source for %s", name)
		}
		if len(callPositions(fn, "deliverIfPending")) == 0 {
			t.Errorf("%s gives a thread the CPU and does not call deliverIfPending", name)
		}
	}
	// Once for its own switch and once for tryPickupWorkIdleCPU.
	if n := len(callPositions(k.funcs["checkThreadPreemptionImpl"], "deliverIfPending")); n != 2 {
		t.Errorf("checkThreadPreemptionImpl calls deliverIfPending %d times, want 2", n)
	}
}

// A system call that does not switch delivers at its end. rt_sigreturn leaves
// by another way and delivers itself.
func TestSyscallExitDeliversSignals(t *testing.T) {
	k := parseKernelDir(t, "kmazarin")
	if fn := k.funcs["restoreFromSignalFrameForKsyscall"]; fn == nil || len(callPositions(fn, "deliverIfPending")) == 0 {
		t.Error("restoreFromSignalFrameForKsyscall does not call deliverIfPending")
	}
	for file, label := range map[string]string{
		"exceptions_arm64.s": "el0_no_switch:",
		"exceptions_amd64.s": "syscall_no_switch:",
	} {
		src, err := os.ReadFile(filepath.Join("..", "kmazarin", file))
		if err != nil {
			t.Fatal(err)
		}
		_, after, found := strings.Cut(string(src), "\n"+label+"\n")
		if !found {
			t.Fatalf("%s: no label %s", file, label)
		}
		block, _, _ := strings.Cut(after, "\n\n")
		if !strings.Contains(block, "SignalAtSyscallExit") {
			t.Errorf("%s: %s does not call SignalAtSyscallExit", file, label)
		}
	}
}
