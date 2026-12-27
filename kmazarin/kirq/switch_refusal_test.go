package kirq

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// TestKernelSwitchRefusal runs runtime.KernelSwitchRefusal, the check that
// keeps the scheduler from leaving thread 0 in the middle of a runtime update
// (MAZ-284). The function lives in the kernel's patched runtime, so the test
// builds a program with runtime-patches/preempt.go laid over the stock file
// and lets it ask about real addresses of its own code.
func TestKernelSwitchRefusal(t *testing.T) {
	goTool := os.Getenv("GO")
	if goTool == "" {
		goTool = "go"
	}
	run := func(name string, args ...string) string {
		t.Helper()
		cmd := exec.Command(name, args...)
		var stderr strings.Builder
		cmd.Stderr = &stderr
		out, err := cmd.Output()
		if err != nil {
			t.Fatalf("%s %v: %v\n%s%s", name, args, err, out, stderr.String())
		}
		return strings.TrimSpace(string(out))
	}
	patched, err := filepath.Abs("../../runtime-patches/preempt.go")
	if err != nil {
		t.Fatal(err)
	}
	stock := filepath.Join(run(goTool, "env", "GOROOT"), "src", "runtime", "preempt.go")
	overlay, err := json.Marshal(map[string]map[string]string{"Replace": {stock: patched}})
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	overlayFile, bin := filepath.Join(dir, "overlay.json"), filepath.Join(dir, "switchcheck")
	if err := os.WriteFile(overlayFile, overlay, 0o644); err != nil {
		t.Fatal(err)
	}
	run(goTool, "build", "-overlay="+overlayFile, "-o", bin, "./testdata/switchcheck")

	got := map[string]string{}
	for _, line := range strings.Split(run(bin), "\n") {
		name, reasons, _ := strings.Cut(line, " ")
		got[name] = reasons
	}
	// The numbers are the SwitchRefusal constants of runtime-patches/preempt.go.
	// 0 means that the thread may be switched away from.
	for _, c := range []struct{ name, want, why string }{
		{"plain", "0", "ordinary kernel code must stay preemptible"},
		{"after-write-barrier-call", "7", "the slots of the write barrier buffer are not filled yet"},
		{"runtime-function", "9", "runtime code may be in the middle of an update"},
		{"sync-function", "9", "sync.Pool takes a lock of its own that a logging system call takes too"},
		{"atomic-function", "9", "it may be inlined in code of internal/sync that holds a lock"},
		{"no-function", "6", "nothing is known about the code"},
		{"assembly", "8", "assembly may be in the middle of anything"},
		{"wait-for-interrupt", "0", "the idle loop sits here; refusing it delays every wake"},
		{"wait-for-interrupt-wrapper", "0", "Go code calls the assembly through this"},
		{"stack-below", "4", "the code runs on another stack than the goroutine's"},
		{"stack-above", "4", "the code runs on another stack than the goroutine's"},
		{"locks-held", "1", "m.locks is not 0"},
		{"locks-released", "0", "m.locks is 0 again"},
	} {
		if r, ok := got[c.name]; !ok {
			t.Errorf("%s: no answer", c.name)
		} else if r != c.want {
			t.Errorf("%s: answered %q, want %q: %s", c.name, r, c.want, c.why)
		}
	}
}
