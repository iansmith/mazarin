//go:build (darwin && arm64) || (linux && !mazhost)

package mazdl

import (
	"bytes"
	"debug/elf"
	"os"
	"runtime"
	"strings"
	"testing"
	"unsafe"
)

// abiStampName is the symbol mazlink stamps into hosts and plugins
// (mazlink-patches/cmd/link/internal/ld/mazdl.go). It is spelled out
// here, not shared with the loader, so the test pins the contract.
const abiStampName = "mazlink.abistamp"

// registerFixtureHost stands in for RegisterHost: it fills the host
// module from the .symtab of a host ELF, which is what the kernel does
// for a real shepherd (kmazarin/ksyscall/launch.go buildSymbolTable).
// The host is not running, so its addresses are only ever written into
// the plugin image, never read through. The exception is the ABI stamp,
// whose bytes the loader reads: it is copied out of the file and the
// table points at the copy.
func registerFixtureHost(t *testing.T, path string) *Handle {
	t.Helper()
	f, err := elf.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	syms, err := f.Symbols()
	if err != nil {
		t.Fatal(err)
	}
	h := &Handle{soname: hostSoname, exports: map[string]uintptr{}}
	for _, s := range syms {
		typ := elf.ST_TYPE(s.Info)
		if s.Value == 0 || (typ != elf.STT_FUNC && typ != elf.STT_OBJECT) {
			continue
		}
		addr := uintptr(s.Value)
		if s.Name == abiStampName {
			sec := f.Sections[s.Section]
			data := make([]byte, s.Size)
			if _, err := sec.ReadAt(data, int64(s.Value-sec.Addr)); err != nil {
				t.Fatalf("reading %s from %s: %v", s.Name, path, err)
			}
			fixtureHostData = append(fixtureHostData, data)
			addr = addrOf(data)
		}
		h.exports[s.Name] = addr
	}
	if len(h.exports) == 0 {
		t.Fatalf("%s: no symbols", path)
	}

	modulesMu.Lock()
	defer modulesMu.Unlock()
	modules = map[string]*Handle{hostSoname: h}
	globalSyms = map[string]symEntry{}
	for name, addr := range h.exports {
		globalSyms[name] = symEntry{addr: addr, module: h}
	}
	t.Cleanup(func() {
		modulesMu.Lock()
		defer modulesMu.Unlock()
		modules = map[string]*Handle{}
		globalSyms = map[string]symEntry{}
	})
	return h
}

// fixtureHostData keeps the copied host bytes alive.
var fixtureHostData [][]byte

func addrOf(b []byte) uintptr { return uintptr(unsafe.Pointer(&b[0])) }

// bindFile runs the bind half of Open on a plugin file.
func bindFile(t *testing.T, path string) (*Handle, error) {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	f, err := elf.NewFile(bytes.NewReader(data))
	if err != nil {
		t.Fatal(err)
	}
	modulesMu.Lock()
	defer modulesMu.Unlock()
	return bindELF(path, f)
}

// A plugin compiled against one version of a host-resident package must
// not load into a host that carries another: the plugin's idea of the
// package's types is baked into its code, and the code it calls is the
// host's.
func TestPluginBuiltAgainstChangedHostPackageIsRefusedAtLoad(t *testing.T) {
	mt := tools(t)
	arch := runtime.GOARCH
	dir := t.TempDir()
	policy := mt.policyWith(t, dir, "hostpkg")

	host := mt.mustLink(t, dir, link{arch: arch, pkg: "host", host: true, policy: policy})
	hostHandle := registerFixtureHost(t, host)

	// Control: built from the same hostpkg as the host, the plugin loads.
	same := mt.mustLink(t, dir, link{arch: arch, pkg: "usehost", policy: policy})
	if _, err := bindFile(t, same); err != nil {
		t.Fatalf("a plugin built against the host's own packages was refused: %v", err)
	}

	// The same plugin, compiled against a hostpkg whose Record has
	// another layout.
	skewDir := t.TempDir()
	overlay := mt.mergedOverlay(t, skewDir, map[string]string{
		"mazarin/mazdl/testdata/hostpkg/hostpkg.go": "mazarin/mazdl/testdata/hostpkg_changed.go.txt",
	})
	skewed := mt.mustLink(t, skewDir, link{arch: arch, pkg: "usehost", policy: policy, overlay: overlay})
	_, err := bindFile(t, skewed)
	if err == nil {
		t.Fatalf("a plugin built against a changed hostpkg loaded; want mazdl to refuse it")
	}
	if !strings.Contains(err.Error(), "hostpkg") || !strings.Contains(err.Error(), "different version") {
		t.Fatalf("plugin refused, but not for the changed package: %v", err)
	}

	// A host that carries no stamp cannot vouch for any plugin, so the
	// check must not pass by default.
	modulesMu.Lock()
	hostHandle.abi = nil
	delete(hostHandle.exports, abiStampName)
	modulesMu.Unlock()
	if _, err := bindFile(t, same); err == nil || !strings.Contains(err.Error(), "no ABI stamp") {
		t.Fatalf("with no stamp in the host, loading a plugin gave %v; want a \"no ABI stamp\" error", err)
	}
}
