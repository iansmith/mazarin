//go:build (darwin && arm64) || (linux && !mazhost)

package mazdl

import (
	"strings"
	"testing"
)

var linkArches = []string{"arm64", "amd64"}

// A plugin that mazhost could not start must not link. mazhost looks
// up MazarinMain right after loading (mazhost/load.go), so a .maz
// without it is only found out at boot.
func TestPluginWithoutMazarinMainIsRefusedAtLink(t *testing.T) {
	mt := tools(t)
	for _, arch := range linkArches {
		t.Run(arch, func(t *testing.T) {
			dir := t.TempDir()
			mt.mustLink(t, dir, link{arch: arch, pkg: "plain"})
			_, log, err := mt.run(t, dir, link{arch: arch, pkg: "nomain"})
			if err == nil {
				t.Fatalf("a plugin without MazarinMain linked; want mazlink to refuse it")
			}
			if !strings.Contains(log, "MazarinMain") {
				t.Fatalf("link failed, but not because of MazarinMain:\n%s", log)
			}
		})
	}
}

// A relocation against a host symbol that no dynamic relocation can
// express must fail the link. The fixture's assembly takes the address
// of runtime.writeBarrier; assembled without -dynlink that is a direct
// reference to a symbol the plugin does not contain, and the linker
// used to resolve it against address 0 without a word.
func TestUnsupportedDynamicRelocIsRefusedAtLink(t *testing.T) {
	mt := tools(t)
	noDynlink := "-asmflags=" + fixturePkg + "badreloc=-dynlink=false"
	for _, arch := range linkArches {
		t.Run(arch, func(t *testing.T) {
			dir := t.TempDir()
			// Control: the same fixture links when its reference goes
			// through the GOT.
			mt.mustLink(t, dir, link{arch: arch, pkg: "badreloc"})
			_, log, err := mt.run(t, dir, link{arch: arch, pkg: "badreloc", extra: []string{noDynlink}})
			if err == nil {
				t.Fatalf("a plugin with a direct relocation against a host symbol linked; want mazlink to refuse it")
			}
			if !strings.Contains(log, "unsupported dynamic relocation") || !strings.Contains(log, "runtime.writeBarrier") {
				t.Fatalf("link failed, but not with the unsupported-relocation error for runtime.writeBarrier:\n%s", log)
			}
		})
	}
}
