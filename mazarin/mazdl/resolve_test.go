//go:build (darwin && arm64) || (linux && !mazhost)

package mazdl

import "testing"

// An import binds to the host symbol of exactly that name or not at
// all. "f" is a function's register-ABI entry and "f.abi0" its
// stack-ABI entry; binding a reference to one against the other gives a
// call that runs with garbled arguments, so a miss must stay a miss.
func TestImportDoesNotBindAcrossCallingConventions(t *testing.T) {
	modulesMu.Lock()
	defer modulesMu.Unlock()
	saved := modules
	defer func() { modules = saved }()
	modules = map[string]*Handle{hostSoname: {soname: hostSoname, exports: map[string]uintptr{
		"pkg.both":           0x1000,
		"pkg.both.abi0":      0x2000,
		"pkg.stackonly.abi0": 0x3000,
		"pkg.regonly":        0x4000,
	}}}

	for name, want := range map[string]uintptr{
		"pkg.both":           0x1000,
		"pkg.both.abi0":      0x2000,
		"pkg.stackonly.abi0": 0x3000,
		"pkg.regonly":        0x4000,
	} {
		if got, ok := resolveImport(name); !ok || got != want {
			t.Errorf("resolveImport(%q) = %#x, %v; want %#x", name, got, ok, want)
		}
	}
	for _, name := range []string{"pkg.stackonly", "pkg.regonly.abi0", "pkg.absent"} {
		if got, ok := resolveImport(name); ok {
			t.Errorf("resolveImport(%q) = %#x; want unresolved: the host has no symbol of that name", name, got)
		}
	}
}
