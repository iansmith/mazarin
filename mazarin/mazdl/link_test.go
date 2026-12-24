//go:build (darwin && arm64) || (linux && !mazhost)

package mazdl

import (
	"debug/elf"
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

// A plugin linked without -dlopen-host-packages would carry its own
// copy of the runtime, and no host could load it. It must not link.
func TestPluginWithoutHostPackagesFlagIsRefusedAtLink(t *testing.T) {
	mt := tools(t)
	for _, arch := range linkArches {
		t.Run(arch, func(t *testing.T) {
			// The last -ldflags wins, so this drops the policy flag.
			noPolicy := []string{"-ldflags=-linkmode=internal"}
			_, log, err := mt.run(t, t.TempDir(), link{arch: arch, pkg: "plain", extra: noPolicy})
			if err == nil {
				t.Fatalf("a plugin without -dlopen-host-packages linked; want mazlink to refuse it")
			}
			if !strings.Contains(log, "requires -dlopen-host-packages") {
				t.Fatalf("link failed, but not for the missing flag:\n%s", log)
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

// arm64 only: an initial-exec TLS access in a plugin needs a load-time
// TLS relocation (R_AARCH64_TLS_TPREL64) that mazdl does not apply, so
// the plugin could link but never load. It must not link.
func TestPluginTLSInitialExecIsRefusedAtLink(t *testing.T) {
	mt := tools(t)
	dir := t.TempDir()
	shared := "-asmflags=" + fixturePkg + "tlsie=-shared"
	out, log, err := mt.run(t, dir, link{arch: "arm64", pkg: "tlsie", extra: []string{shared}})
	if err == nil {
		t.Fatalf("a plugin with an R_ARM64_TLS_IE relocation linked (%s); want mazlink to refuse it", out)
	}
	if !strings.Contains(log, "R_ARM64_TLS_IE") {
		t.Fatalf("link failed, but not because of R_ARM64_TLS_IE:\n%s", log)
	}
}

// A plugin host is a fixed-address executable (ET_EXEC): every address
// in it is final at link time. It must carry no R_*_RELATIVE dynamic
// relocation. The Mazarin kernel applies none, so there they are only
// dead weight, but a dynamic loader that does apply them (ld.so, when
// the smoke test runs a host on Linux) writes into the host's read-only
// segment and the host dies before its first instruction (MAZ-258).
func TestHostHasNoRelativeRelocations(t *testing.T) {
	mt := tools(t)
	relative := map[string]uint32{
		"arm64": uint32(elf.R_AARCH64_RELATIVE),
		"amd64": uint32(elf.R_X86_64_RELATIVE),
	}
	for _, arch := range linkArches {
		t.Run(arch, func(t *testing.T) {
			out := mt.mustLink(t, t.TempDir(), link{arch: arch, pkg: "host", host: true})
			f, err := elf.Open(out)
			if err != nil {
				t.Fatal(err)
			}
			defer f.Close()
			if f.Type != elf.ET_EXEC {
				t.Fatalf("host is %v; this test is about fixed-address hosts (ET_EXEC)", f.Type)
			}
			n := 0
			for _, s := range f.Sections {
				if s.Type != elf.SHT_RELA || s.Flags&elf.SHF_ALLOC == 0 {
					continue
				}
				data, err := s.Data()
				if err != nil {
					t.Fatalf("%s: %v", s.Name, err)
				}
				for off := 0; off+24 <= len(data); off += 24 {
					if uint32(f.ByteOrder.Uint64(data[off+8:])) == relative[arch] {
						n++
					}
				}
			}
			if n != 0 {
				t.Fatalf("fixed-address host carries %d R_*_RELATIVE dynamic relocations; want 0", n)
			}
		})
	}
}
