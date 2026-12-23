// Package testpkgs holds one check and no kernel code: the root Taskfile's
// `test` task must run every package under kmazarin/ that has host tests.
//
// The task names its packages one by one, because `./kmazarin/...` cannot be
// used: most kernel packages do not build for the host. A list written by
// hand goes stale without a sound. MAZ-254 found kmazarin/util and
// kmazarin/vfork missing from it and kmazarin/ds cut down to one suite by a
// `-run` filter, so their tests had not run for months. This check compares
// the list with the directories on disk and fails when they differ.
package testpkgs

import (
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// kernelRoot is the tree the check covers, relative to the repository root.
const kernelRoot = "kmazarin"

// testTaskPatterns returns the kmazarin package patterns that the `test` task
// of a root Taskfile passes to `go test`, without the leading "./" and any
// trailing "/". filtered holds the patterns of a `go test` command that also
// carries -run or -skip: such a command runs part of a package, so it does not
// count.
func testTaskPatterns(taskfile string) (run, filtered []string) {
	inTest := false
	for _, line := range strings.Split(taskfile, "\n") {
		// Task headers sit at two spaces of indent; anything deeper belongs
		// to the task above it.
		if strings.HasPrefix(line, "  ") && !strings.HasPrefix(line, "   ") && strings.HasSuffix(strings.TrimSpace(line), ":") {
			inTest = strings.TrimSpace(line) == "test:"
			continue
		}
		if !inTest || strings.HasPrefix(strings.TrimSpace(line), "#") {
			continue
		}
		fields := strings.Fields(strings.NewReplacer("'", " ", `"`, " ").Replace(line))
		isGoTest, partial := false, false
		var pats []string
		for i, f := range fields {
			switch {
			case f == "test" && i > 0 && strings.HasSuffix(fields[i-1], "}}"):
				isGoTest = true
			case f == "-run" || strings.HasPrefix(f, "-run="),
				f == "-skip" || strings.HasPrefix(f, "-skip="):
				partial = true
			case strings.HasPrefix(f, "./"+kernelRoot+"/"):
				pats = append(pats, strings.TrimSuffix(strings.TrimPrefix(f, "./"), "/"))
			}
		}
		if !isGoTest {
			continue
		}
		if partial {
			filtered = append(filtered, pats...)
		} else {
			run = append(run, pats...)
		}
	}
	return run, filtered
}

// covers reports whether a `go test` pattern runs the package in dir.
func covers(pattern, dir string) bool {
	if base, ok := strings.CutSuffix(pattern, "/..."); ok {
		return dir == base || strings.HasPrefix(dir, base+"/")
	}
	return pattern == dir
}

// compare returns the test directories no pattern runs, and the patterns that
// run no test directory.
func compare(patterns, testDirs []string) (missing, stale []string) {
	for _, dir := range testDirs {
		if !slices.ContainsFunc(patterns, func(p string) bool { return covers(p, dir) }) {
			missing = append(missing, dir)
		}
	}
	for _, p := range patterns {
		if !slices.ContainsFunc(testDirs, func(dir string) bool { return covers(p, dir) }) {
			stale = append(stale, p)
		}
	}
	return missing, stale
}

// dirsWithTests returns every directory under root/kernelRoot that holds a
// _test.go file, as a slash path relative to root.
func dirsWithTests(t *testing.T, root string) []string {
	t.Helper()
	seen := map[string]bool{}
	err := filepath.WalkDir(filepath.Join(root, kernelRoot), func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if !d.IsDir() && strings.HasSuffix(d.Name(), "_test.go") {
			rel, err := filepath.Rel(root, filepath.Dir(path))
			if err != nil {
				return err
			}
			seen[filepath.ToSlash(rel)] = true
		}
		return nil
	})
	if err != nil {
		t.Fatalf("walking %s: %v", kernelRoot, err)
	}
	return slices.Sorted(maps.Keys(seen))
}

// TestTaskRunsEveryKernelTestPackage is the check itself, against the real
// Taskfile and the real tree.
func TestTaskRunsEveryKernelTestPackage(t *testing.T) {
	wd, err := os.Getwd()
	if err != nil {
		t.Fatalf("os.Getwd: %v", err)
	}
	root := filepath.Clean(filepath.Join(wd, "..", ".."))
	taskfile, err := os.ReadFile(filepath.Join(root, "Taskfile.yml"))
	if err != nil {
		t.Fatalf("reading the root Taskfile: %v", err)
	}
	run, filtered := testTaskPatterns(string(taskfile))
	if len(run) == 0 {
		t.Fatalf("found no %s package in the `test` task of Taskfile.yml: the task moved or this parser no longer reads it", kernelRoot)
	}
	dirs := dirsWithTests(t, root)
	if len(dirs) == 0 {
		t.Fatalf("found no _test.go file under %s", kernelRoot)
	}

	for _, p := range filtered {
		t.Errorf("the `test` task runs ./%s with -run or -skip, so only part of the package runs: run the whole package", p)
	}
	missing, stale := compare(run, dirs)
	for _, dir := range missing {
		t.Errorf("./%s has _test.go files but the `test` task of Taskfile.yml does not run it: add it to the kernel `go test` line", dir)
	}
	for _, p := range stale {
		t.Errorf("the `test` task of Taskfile.yml runs ./%s, but no directory there has _test.go files: remove it from the list", p)
	}
}

// TestCheckCatchesAStaleList shows the check fails on each fault MAZ-254
// found: a package left out, a package cut down by -run, and a list entry
// with no tests behind it.
func TestCheckCatchesAStaleList(t *testing.T) {
	const taskfile = `
tasks:
  other:
    cmds:
      - '{{.GO}} test -v ./kmazarin/elsewhere/'

  test:
    deps: [check-env]
    cmds:
      # - '{{.GO}} test -v ./kmazarin/commented/'
      - '{{.GO}} test -v ./shared/... ./kmazarin/proc/... ./kmazarin/gone/'
      - '{{.GO}} test -v -run TestMonotonic ./kmazarin/ds/'
      - '{{.GO}} test -v -skip=TestSlow ./kmazarin/util/'

  clean:
    cmds:
      - '{{.GO}} test -v ./kmazarin/after/'
`
	run, filtered := testTaskPatterns(taskfile)
	if got, want := strings.Join(run, " "), "kmazarin/proc/... kmazarin/gone"; got != want {
		t.Errorf("patterns the task runs = %q, want %q", got, want)
	}
	if got, want := strings.Join(filtered, " "), "kmazarin/ds kmazarin/util"; got != want {
		t.Errorf("patterns cut down by -run or -skip = %q, want %q", got, want)
	}

	dirs := []string{"kmazarin/ds", "kmazarin/proc", "kmazarin/proc/sub", "kmazarin/util"}
	missing, stale := compare(run, dirs)
	if got, want := strings.Join(missing, " "), "kmazarin/ds kmazarin/util"; got != want {
		t.Errorf("packages reported as not run = %q, want %q", got, want)
	}
	if got, want := strings.Join(stale, " "), "kmazarin/gone"; got != want {
		t.Errorf("list entries reported as stale = %q, want %q", got, want)
	}

	// A pattern must not run a package that merely shares its prefix.
	if covers("kmazarin/proc", "kmazarin/proc/sub") || covers("kmazarin/pro/...", "kmazarin/proc") {
		t.Errorf("covers matched a package the pattern does not run")
	}
}
