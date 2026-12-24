//go:build (darwin && arm64) || (linux && !mazhost)

package mazdl

// shared/importcheck is the build-time twin of bindELF: `task all` runs
// it (cmd/importaudit) over every .maz and its host. It reads files for
// either architecture and cannot share the loader's code, so these
// tests hold the two together. Each links fixtures with the real tools
// and asks both for a verdict.

import (
	"bytes"
	"debug/elf"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"testing"

	"mazzy/shared/importcheck"
)

func readCheckHost(t *testing.T, path string) *importcheck.Host {
	t.Helper()
	h, err := importcheck.ReadHost(path)
	if err != nil {
		t.Fatalf("importcheck.ReadHost(%s): %v", path, err)
	}
	return h
}

func checkPlugin(t *testing.T, h *importcheck.Host, plugin string) []importcheck.Finding {
	t.Helper()
	fs, err := h.Check(plugin)
	if err != nil {
		t.Fatalf("importcheck: %v", err)
	}
	return fs
}

func findingsText(fs []importcheck.Finding) string {
	var b strings.Builder
	for _, f := range fs {
		b.WriteString(f.String() + "\n")
	}
	return b.String()
}

// anImport returns the name of a symbol the plugin imports from its
// host, preferring one from the package named.
func anImport(t *testing.T, plugin, prefer string) string {
	t.Helper()
	f, err := elf.Open(plugin)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	syms, err := f.DynamicSymbols()
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, s := range syms {
		if s.Section == elf.SHN_UNDEF && s.Name != "" {
			names = append(names, s.Name)
		}
	}
	sort.Strings(names)
	for _, n := range names {
		if strings.HasPrefix(n, prefer) {
			return n
		}
	}
	t.Fatalf("%s imports nothing from %s (imports: %d)", plugin, prefer, len(names))
	return ""
}

// hostWithout writes a copy of a host in which the symbol is renamed,
// in every string table, so the host no longer offers it. This is the
// deliberately broken input for the import check: a host and a plugin
// that disagree about one name.
func hostWithout(t *testing.T, host, symbol string) string {
	t.Helper()
	data, err := os.ReadFile(host)
	if err != nil {
		t.Fatal(err)
	}
	old := []byte("\x00" + symbol + "\x00")
	if !bytes.Contains(data, old) {
		t.Fatalf("%s has no symbol %s to remove", host, symbol)
	}
	renamed := []byte("\x00" + symbol[:len(symbol)-1] + "~\x00")
	data = bytes.ReplaceAll(data, old, renamed)
	out := filepath.Join(t.TempDir(), "host-without")
	if err := os.WriteFile(out, data, 0o755); err != nil {
		t.Fatal(err)
	}
	return out
}

// policyLacking writes the repo's policy without the entries that start
// with prefix.
func (mt *mazTools) policyLacking(t *testing.T, dir, prefix string) string {
	t.Helper()
	data, err := os.ReadFile(mt.policy)
	if err != nil {
		t.Fatal(err)
	}
	var keep []string
	for _, line := range strings.Split(string(data), "\n") {
		if !strings.HasPrefix(strings.TrimSpace(line), prefix) {
			keep = append(keep, line)
		}
	}
	path := filepath.Join(dir, "policy-lacking.txt")
	if err := os.WriteFile(path, []byte(strings.Join(keep, "\n")), 0o644); err != nil {
		t.Fatal(err)
	}
	return path
}

// For the machine the tests run on, the loader binds the fixtures for
// real. The check must refuse what the loader refuses, for the same
// reason, and accept what it binds.
func TestImportCheckAgreesWithTheLoader(t *testing.T) {
	mt := tools(t)
	arch := runtime.GOARCH
	dir := t.TempDir()
	policy := mt.policyWith(t, dir, "hostpkg")
	host := mt.mustLink(t, dir, link{arch: arch, pkg: "host", host: true, policy: policy})
	good := mt.mustLink(t, dir, link{arch: arch, pkg: "usehost", policy: policy})

	skewDir := t.TempDir()
	overlay := mt.mergedOverlay(t, skewDir, map[string]string{
		"mazarin/mazdl/testdata/hostpkg/hostpkg.go": "mazarin/mazdl/testdata/hostpkg_changed.go.txt",
	})
	skewed := mt.mustLink(t, skewDir, link{arch: arch, pkg: "usehost", policy: policy, overlay: overlay})
	narrow := mt.mustLink(t, t.TempDir(), link{arch: arch, pkg: "usehost"})

	victim := anImport(t, good, fixturePkg+"hostpkg.")
	broken := hostWithout(t, host, victim)

	cases := []struct {
		name, host, plugin string
		want               []string // substrings of the refusal; nil: loads
	}{
		{"same sources", host, good, nil},
		{"changed host package", host, skewed, []string{"hostpkg", "different version"}},
		{"another policy", host, narrow, []string{"policy"}},
		{"host lacks an import", broken, good, []string{"unresolved symbol", victim}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			registerFixtureHost(t, c.host)
			_, loadErr := bindFile(t, c.plugin)
			found := checkPlugin(t, readCheckHost(t, c.host), c.plugin)
			text := findingsText(found)
			if c.want == nil {
				if loadErr != nil {
					t.Fatalf("the loader refused the control plugin: %v", loadErr)
				}
				if len(found) != 0 {
					t.Fatalf("the loader binds this plugin, the check refuses it:\n%s", text)
				}
				return
			}
			if loadErr == nil {
				t.Fatalf("the loader bound a plugin this test means to be broken")
			}
			if len(found) == 0 {
				t.Fatalf("the loader refuses this plugin (%v); the check found nothing", loadErr)
			}
			for _, w := range c.want {
				if !strings.Contains(loadErr.Error(), w) {
					t.Errorf("loader's refusal lacks %q: %v", w, loadErr)
				}
				if !strings.Contains(text, w) {
					t.Errorf("check's findings lack %q:\n%s", w, text)
				}
			}
			if !strings.Contains(text, c.plugin) {
				t.Errorf("check's findings do not name the plugin file %s:\n%s", c.plugin, text)
			}
		})
	}
}

// The check reads files for both target architectures, whatever machine
// it runs on.
func TestImportCheckNamesAMissingImportForEachArch(t *testing.T) {
	mt := tools(t)
	for _, arch := range linkArches {
		t.Run(arch, func(t *testing.T) {
			dir := t.TempDir()
			host := mt.mustLink(t, dir, link{arch: arch, pkg: "host", host: true})
			plugin := mt.mustLink(t, dir, link{arch: arch, pkg: "plain"})
			if found := checkPlugin(t, readCheckHost(t, host), plugin); len(found) != 0 {
				t.Fatalf("a plugin and host built from the same tree do not pass:\n%s", findingsText(found))
			}

			victim := anImport(t, plugin, "runtime.")
			found := checkPlugin(t, readCheckHost(t, hostWithout(t, host, victim)), plugin)
			named := false
			for _, f := range found {
				named = named || (f.Symbol == victim && f.Plugin == plugin)
			}
			if !named {
				t.Fatalf("host lacks %s, which %s imports; findings:\n%s", victim, plugin, findingsText(found))
			}

			// A plugin for the other architecture is not this host's.
			other := "arm64"
			if arch == "arm64" {
				other = "amd64"
			}
			foreign := mt.mustLink(t, t.TempDir(), link{arch: other, pkg: "plain"})
			if found := checkPlugin(t, readCheckHost(t, host), foreign); len(found) == 0 {
				t.Fatalf("a %s plugin passed against a %s host", other, arch)
			}
		})
	}
}

// A plugin linked with a policy that lacks host-resident packages
// carries its own copy of them. The loader refuses it by its stamp; the
// build check also says which code was duplicated.
func TestPluginWithItsOwnCopyOfHostCodeIsFound(t *testing.T) {
	mt := tools(t)
	repo, err := importcheck.ReadPolicy(mt.policy)
	if err != nil {
		t.Fatal(err)
	}
	own := func(t *testing.T, plugin string) []importcheck.Finding {
		t.Helper()
		fs, err := repo.OwnCopies(plugin)
		if err != nil {
			t.Fatal(err)
		}
		return fs
	}
	hasPrefix := func(fs []importcheck.Finding, prefix string) bool {
		for _, f := range fs {
			if strings.HasPrefix(f.Symbol, prefix) {
				return true
			}
		}
		return false
	}
	for _, arch := range linkArches {
		t.Run(arch, func(t *testing.T) {
			dir := t.TempDir()
			host := mt.mustLink(t, dir, link{arch: arch, pkg: "host", host: true})
			good := mt.mustLink(t, dir, link{arch: arch, pkg: "plain"})
			if fs := own(t, good); len(fs) != 0 {
				t.Fatalf("a plugin linked with the repo's policy is said to carry host code:\n%s", findingsText(fs))
			}

			lacking := mt.policyLacking(t, dir, "internal/runtime")
			dup := mt.mustLink(t, t.TempDir(), link{arch: arch, pkg: "plain", policy: lacking})
			if fs := own(t, dup); !hasPrefix(fs, "internal/runtime/") {
				t.Fatalf("a plugin with its own internal/runtime/... was not found out:\n%s", findingsText(fs))
			}
			if fs := checkPlugin(t, readCheckHost(t, host), dup); !strings.Contains(findingsText(fs), "policy") {
				t.Fatalf("a plugin linked with another policy passed the host check:\n%s", findingsText(fs))
			}
		})
	}

	// A whole second runtime. Only amd64 can link one: on arm64 mazlink
	// refuses the runtime's initial-exec TLS access in a plugin.
	t.Run("amd64 runtime", func(t *testing.T) {
		dir := t.TempDir()
		lacking := mt.policyLacking(t, dir, "runtime")
		dup := mt.mustLink(t, dir, link{arch: "amd64", pkg: "plain", policy: lacking})
		fs := own(t, dup)
		named := false
		for _, f := range fs {
			named = named || f.Symbol == "runtime.mallocgc"
		}
		if !named {
			t.Fatalf("a plugin with its own runtime was not found out (%d findings)", len(fs))
		}
	})
}
