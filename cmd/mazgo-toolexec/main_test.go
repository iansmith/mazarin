package main

import (
	"bytes"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// beWrapper makes the test binary act as mazgo-toolexec, so the tests run
// the real main() as cmd/go does: as a separate process, by its arguments.
const beWrapper = "MAZGO_TOOLEXEC_TEST_BE_WRAPPER"

func TestMain(m *testing.M) {
	if os.Getenv(beWrapper) == "1" {
		main()
		os.Exit(0)
	}
	os.Exit(m.Run())
}

// wrapper runs the wrapper with args and returns its stdout, stderr and
// whether it exited 0.
func wrapper(t *testing.T, args ...string) (stdout, stderr string, ok bool) {
	t.Helper()
	cmd := exec.Command(os.Args[0], args...)
	cmd.Env = append(os.Environ(), beWrapper+"=1")
	var o, e bytes.Buffer
	cmd.Stdout, cmd.Stderr = &o, &e
	err := cmd.Run()
	if _, isExit := err.(*exec.ExitError); err != nil && !isExit {
		t.Fatalf("running the wrapper: %v", err)
	}
	return o.String(), e.String(), err == nil
}

// fakeMazlink writes a stand-in linker: it answers -V=full the way mazlink
// does and otherwise prints its arguments. tag makes two fakes differ in
// content without differing in what they print.
func fakeMazlink(t *testing.T, dir, tag string) string {
	t.Helper()
	p := filepath.Join(dir, "mazlink-"+tag)
	script := "#!/bin/sh\n# " + tag + "\n" +
		"if [ \"$1\" = \"-V=full\" ]; then echo 'mazlink version go1.26.4'; exit 0; fi\n" +
		"echo \"fake-mazlink $*\"\n"
	if err := os.WriteFile(p, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	return p
}

func writeFile(t *testing.T, path, content string) string {
	t.Helper()
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
	return path
}

// versionLine is what cmd/go gets when it asks for the link tool's ID.
func versionLine(t *testing.T, mazlink, policy string) string {
	t.Helper()
	out, errOut, ok := wrapper(t, mazlink, "-policy="+policy, "/goroot/pkg/tool/link", "-V=full")
	if !ok {
		t.Fatalf("link -V=full failed: %s", errOut)
	}
	return out
}

// cmd/go caches a link under the link tool's -V=full line plus the flag
// STRING. The policy file is named in the flags, so its content has to be
// in the line or an edited policy reuses every cached link (MAZ-256).
func TestLinkVersionLineFollowsPolicyContent(t *testing.T) {
	dir := t.TempDir()
	mazlink := fakeMazlink(t, dir, "a")
	policy := writeFile(t, filepath.Join(dir, "policy.txt"), "runtime\n# a comment\n")

	first := versionLine(t, mazlink, policy)
	if !strings.HasPrefix(first, "link version go1.26.4 ") || !strings.HasSuffix(first, "\n") || strings.Count(first, "\n") != 1 {
		t.Fatalf("line is not one `link version go1.26.4 ...` line: %q", first)
	}
	if again := versionLine(t, mazlink, policy); again != first {
		t.Errorf("line changed with nothing changed:\n %q\n %q", first, again)
	}

	// Same bytes at another path: same line. The path is already in the
	// flag string; only the content is this line's business.
	same := writeFile(t, filepath.Join(dir, "copy.txt"), "runtime\n# a comment\n")
	if got := versionLine(t, mazlink, same); got != first {
		t.Errorf("line differs for a policy with the same content:\n %q\n %q", first, got)
	}

	writeFile(t, policy, "runtime\n# another comment\n")
	edited := versionLine(t, mazlink, policy)
	if edited == first {
		t.Errorf("line did not change when one policy line changed: %q", edited)
	}

	// The mazlink binary's content stays in the line too.
	if got := versionLine(t, fakeMazlink(t, dir, "b"), policy); got == edited {
		t.Errorf("line did not change when the mazlink binary changed: %q", got)
	}
}

func TestMissingPolicyIsAnError(t *testing.T) {
	dir := t.TempDir()
	mazlink := fakeMazlink(t, dir, "a")
	missing := filepath.Join(dir, "no-such-policy.txt")

	out, errOut, ok := wrapper(t, mazlink, "-policy="+missing, "/goroot/pkg/tool/link", "-V=full")
	if ok || out != "" {
		t.Errorf("missing policy file: exit ok=%v, stdout %q; want a failure and no version line", ok, out)
	}
	if !strings.Contains(errOut, missing) {
		t.Errorf("error does not name the policy file: %q", errOut)
	}

	// No -policy argument at all (the old two-argument form) is refused
	// rather than read as "no policy".
	out, errOut, ok = wrapper(t, mazlink, "/goroot/pkg/tool/link", "-V=full")
	if ok || out != "" {
		t.Errorf("no -policy argument: exit ok=%v, stdout %q; want a failure", ok, out)
	}
	if !strings.Contains(errOut, "-policy=") {
		t.Errorf("error does not say -policy= is needed: %q", errOut)
	}
}

// When mazlink cannot answer -V=full, what it printed is the reason; its
// exit status alone is not.
func TestMazlinkVersionFailureShowsItsStderr(t *testing.T) {
	dir := t.TempDir()
	mazlink := filepath.Join(dir, "mazlink-broken")
	if err := os.WriteFile(mazlink, []byte("#!/bin/sh\necho 'mazlink: cannot start for a reason' >&2\nexit 3\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	policy := writeFile(t, filepath.Join(dir, "policy.txt"), "runtime\n")

	out, errOut, ok := wrapper(t, mazlink, "-policy="+policy, "/goroot/pkg/tool/link", "-V=full")
	if ok || out != "" {
		t.Errorf("mazlink -V=full failed: exit ok=%v, stdout %q; want a failure and no version line", ok, out)
	}
	if !strings.Contains(errOut, "cannot start for a reason") {
		t.Errorf("error does not carry what mazlink printed: %q", errOut)
	}
	if !strings.Contains(errOut, mazlink) {
		t.Errorf("error does not name the mazlink that failed: %q", errOut)
	}
}

// The policy the wrapper hashes and the policy the linker reads are two
// arguments of one build. If they name different files the hash is of the
// wrong file, so the wrapper refuses the link.
func TestLinkWithAnotherPolicyIsRefused(t *testing.T) {
	dir := t.TempDir()
	mazlink := fakeMazlink(t, dir, "a")
	policy := writeFile(t, filepath.Join(dir, "policy.txt"), "runtime\n")
	other := writeFile(t, filepath.Join(dir, "other.txt"), "runtime\n")

	for _, flag := range []string{"-dlopen-host-packages=", "-dlopen-host-exports="} {
		out, errOut, ok := wrapper(t, mazlink, "-policy="+policy, "/goroot/pkg/tool/link", "-o", "x", flag+policy, "main.a")
		if !ok || out != "fake-mazlink -o x "+flag+policy+" main.a\n" {
			t.Errorf("%s with the wrapper's policy: ok=%v stdout %q stderr %q; want mazlink run with the same arguments", flag, ok, out, errOut)
		}
		out, errOut, ok = wrapper(t, mazlink, "-policy="+policy, "/goroot/pkg/tool/link", "-o", "x", flag+other, "main.a")
		if ok || out != "" {
			t.Errorf("%s with another policy: ok=%v stdout %q; want a failure and mazlink not run", flag, ok, out)
		}
		if !strings.Contains(errOut, other) || !strings.Contains(errOut, policy) {
			t.Errorf("%s: error does not name both files: %q", flag, errOut)
		}
	}
}

// Every tool but link runs unchanged, and the policy is not read for it.
func TestOtherToolsPassThrough(t *testing.T) {
	dir := t.TempDir()
	mazlink := fakeMazlink(t, dir, "a")
	tool := filepath.Join(dir, "compile")
	if err := os.WriteFile(tool, []byte("#!/bin/sh\necho \"fake-compile $*\"\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	out, errOut, ok := wrapper(t, mazlink, "-policy="+filepath.Join(dir, "no-such-policy.txt"), tool, "-V=full")
	if !ok || out != "fake-compile -V=full\n" {
		t.Errorf("ok=%v stdout %q stderr %q; want the tool itself run", ok, out, errOut)
	}
}
