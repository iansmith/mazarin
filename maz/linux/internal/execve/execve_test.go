package execve

import "testing"

// TestExecvePathResolution: absolute paths pass through unchanged; relative
// paths resolve against the per-PID CWD. No $PATH search in v1.
func TestExecvePathResolution(t *testing.T) {
	// Absolute path passes through (cmd/go hands absolute tool paths).
	abs := "/go/pkg/tool/linux_arm64/compile"
	if got := ResolvePath(abs, "/work"); got != abs {
		t.Errorf("ResolvePath(absolute) = %q, want %q (unchanged)", got, abs)
	}

	// Relative path resolves against CWD.
	if got := ResolvePath("a.out", "/work"); got != "/work/a.out" {
		t.Errorf("ResolvePath(\"a.out\", \"/work\") = %q, want \"/work/a.out\"", got)
	}

	// Relative path with a parent ref is cleaned against CWD.
	if got := ResolvePath("../bin/ls", "/work/sub"); got != "/work/bin/ls" {
		t.Errorf("ResolvePath(\"../bin/ls\", \"/work/sub\") = %q, want \"/work/bin/ls\"", got)
	}
}
