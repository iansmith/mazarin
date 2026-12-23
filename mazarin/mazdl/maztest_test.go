//go:build (darwin && arm64) || (linux && !mazhost)

package mazdl

// Helpers for the host tests of the mazlink/mazdl contract. The tests
// link small fixtures (testdata/) with the real bin/mazgo and
// bin/mazlink, the same way the Taskfiles link a shepherd or a .maz,
// and then either check that the link is refused or bind the result
// with this package's loader.
//
// They run with `go tool task test` (task mazarin:mazdl-test builds the
// tools first). Binding needs the loader's relocation code for the
// machine running the test, so the load tests link fixtures for
// runtime.GOARCH; the link-only tests cover arm64 and amd64.

import (
	"bytes"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
)

const fixturePkg = "mazzy/mazarin/mazdl/testdata/"

type mazTools struct {
	root, mazgo, mazlink, toolexec string
	policy, overlay                string
}

// tools locates the repo root and the built linker tools.
func tools(t *testing.T) *mazTools {
	t.Helper()
	root, err := filepath.Abs("../..")
	if err != nil {
		t.Fatal(err)
	}
	mt := &mazTools{
		root:     root,
		mazgo:    filepath.Join(root, "bin", "mazgo"),
		mazlink:  filepath.Join(root, "bin", "mazlink"),
		toolexec: filepath.Join(root, "bin", "mazgo-toolexec"),
		policy:   filepath.Join(root, "mazlink-patches", "policy", "dlopen-host-packages.txt"),
		overlay:  filepath.Join(root, "build", "userspace-overlay.json"),
	}
	for _, f := range []string{filepath.Join(root, "go.mod"), mt.mazgo, mt.mazlink, mt.toolexec, mt.policy, mt.overlay} {
		if _, err := os.Stat(f); err != nil {
			t.Fatalf("%v\nthese tests need the built linker tools: run them with `go tool task test` (or `go tool task mazarin:mazdl-test`)", err)
		}
	}
	return mt
}

// link describes one mazgo invocation.
type link struct {
	arch    string   // GOARCH
	pkg     string   // fixture directory name under testdata/
	host    bool     // link a plugin host instead of a plugin
	policy  string   // policy file; "" means the repo's
	overlay string   // overlay JSON; "" means the userspace overlay
	extra   []string // extra build flags
}

// run links the fixture into dir and returns the output path and the
// tool output. err is non-nil when the build failed.
func (mt *mazTools) run(t *testing.T, dir string, l link) (out string, log string, err error) {
	t.Helper()
	policy := l.policy
	if policy == "" {
		policy = mt.policy
	}
	overlay := l.overlay
	if overlay == "" {
		overlay = mt.overlay
	}
	out = filepath.Join(dir, l.pkg+"-"+l.arch)
	// Host and plugin compile the host-resident packages the same way
	// (same overlay, same tags); the ABI stamp check depends on it.
	args := []string{"build", "-toolexec=" + mt.toolexec + " " + mt.mazlink + " -policy=" + policy,
		"-overlay=" + overlay, "-tags", "mazhost"}
	if l.host {
		args = append(args,
			"-gcflags=all=-dynlink", "-asmflags=all=-dynlink",
			"-ldflags=-linkmode=internal -dlopen-host-exports="+policy)
	} else {
		args = append(args,
			"-buildmode=plugin",
			"-ldflags=-linkmode=internal -dlopen-host-packages="+policy)
	}
	args = append(args, l.extra...)
	args = append(args, "-o", out, "./mazarin/mazdl/testdata/"+l.pkg)
	cmd := exec.Command(mt.mazgo, args...)
	cmd.Dir = mt.root
	cmd.Env = append(os.Environ(),
		"CGO_ENABLED=0", "GOOS=linux", "GOARCH="+l.arch,
		"GOEXPERIMENT=norandomizedheapbase64,nogreenteagc", "GOFLAGS=")
	var buf bytes.Buffer
	cmd.Stdout, cmd.Stderr = &buf, &buf
	err = cmd.Run()
	return out, buf.String(), err
}

// mustLink is run for a link that has to succeed.
func (mt *mazTools) mustLink(t *testing.T, dir string, l link) string {
	t.Helper()
	out, log, err := mt.run(t, dir, l)
	if err != nil {
		t.Fatalf("linking %s for %s: %v\n%s", l.pkg, l.arch, err, log)
	}
	return out
}

// mergedOverlay writes an overlay JSON holding the userspace overlay
// plus the given replacements (path in the tree -> file to use instead).
func (mt *mazTools) mergedOverlay(t *testing.T, dir string, replace map[string]string) string {
	t.Helper()
	var ov struct{ Replace map[string]string }
	data, err := os.ReadFile(mt.overlay)
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(data, &ov); err != nil {
		t.Fatalf("%s: %v", mt.overlay, err)
	}
	if ov.Replace == nil {
		ov.Replace = map[string]string{}
	}
	for k, v := range replace {
		ov.Replace[filepath.Join(mt.root, k)] = filepath.Join(mt.root, v)
	}
	data, err = json.Marshal(ov)
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "overlay.json")
	if err := os.WriteFile(path, data, 0o644); err != nil {
		t.Fatal(err)
	}
	return path
}

// policyWith writes a policy file holding the repo's policy plus the
// given fixture packages, which makes them host-resident.
func (mt *mazTools) policyWith(t *testing.T, dir string, pkgs ...string) string {
	t.Helper()
	data, err := os.ReadFile(mt.policy)
	if err != nil {
		t.Fatal(err)
	}
	for _, p := range pkgs {
		data = append(data, ("\n" + fixturePkg + p + "\n")...)
	}
	path := filepath.Join(dir, "policy.txt")
	if err := os.WriteFile(path, data, 0o644); err != nil {
		t.Fatal(err)
	}
	return path
}
