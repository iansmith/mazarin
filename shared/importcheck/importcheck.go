// Package importcheck decides, from the files alone, whether a plugin
// host could load a .maz plugin. It is the build-time twin of the
// loader's bind step (mazarin/mazdl, bindELF): a plugin the loader would
// refuse at boot is refused here, when it is built, with the file and
// the symbol named.
//
// It cannot share code with the loader. The loader relocates a mapped
// image for the machine it runs on; this package runs on the build
// machine and reads files for both target architectures. So the rules
// are written a second time here, and mazarin/mazdl/importcheck_test.go
// holds the two together: it links fixtures with the real tools and
// requires the loader and this package to give the same verdict, and to
// name the same symbol, for each.
//
// The rules, each with the place it comes from:
//
//   - What a host offers is its .symtab: every FUNC or OBJECT symbol
//     with a name and a non-zero value. The kernel builds that table
//     when it launches a shepherd (kmazarin/ksyscall/launch.go,
//     buildSymbolTable) and mazdl.RegisterHost reads it back.
//   - A plugin is ET_DYN and its DT_NEEDED is exactly "mazarin-host".
//   - Plugin and host carry an ABI stamp; the policies are equal and
//     every package the plugin lists is in the host's stamp with the
//     same fingerprint (mazdl/abi.go).
//   - Every relocation in .rela.dyn (or .rela when that is absent) and
//     .rela.plt that is not R_*_RELATIVE names a dynamic symbol. If the
//     symbol is undefined it must be in the host's table under exactly
//     that name, and the relocation type must be one the loader applies
//     (mazdl/reloc_*.go). An undefined dynamic symbol that no relocation
//     uses is never looked up, by the loader or here. There are no weak
//     imports: a miss is an error.
package importcheck

import (
	"bufio"
	"debug/elf"
	"fmt"
	"os"
	"sort"
	"strings"
)

const (
	hostSoname    = "mazarin-host"
	abiStampSym   = "mazlink.abistamp"
	abiStampMagic = "mazlink-abi-2"
)

// A Finding is one reason a plugin would not load, or should not.
type Finding struct {
	Plugin string // the plugin file
	Symbol string // the symbol at fault, if one is
	Msg    string
}

func (f Finding) String() string {
	if f.Symbol != "" {
		return fmt.Sprintf("%s: %s: %s", f.Plugin, f.Symbol, f.Msg)
	}
	return fmt.Sprintf("%s: %s", f.Plugin, f.Msg)
}

// Host is what a plugin host offers its plugins.
type Host struct {
	Path    string
	Machine elf.Machine
	syms    map[string]bool
	stamp   *abiStamp
}

// Has reports whether the host offers a symbol of exactly this name.
func (h *Host) Has(name string) bool { return h.syms[name] }

// ReadHost reads a plugin host's symbol table the way the kernel does.
func ReadHost(path string) (*Host, error) {
	return nil, fmt.Errorf("importcheck: not implemented")
}

// Check returns every reason the host could not load the plugin. An
// error means the plugin file could not be read at all.
func (h *Host) Check(plugin string) ([]Finding, error) {
	return nil, nil
}

// Policy is the list of host-resident packages
// (mazlink-patches/policy/dlopen-host-packages.txt).
type Policy struct {
	exact    map[string]bool
	prefixes []string
}

// ReadPolicy reads a policy file. The grammar is the linker's
// (loadHostPolicy in mazlink-patches/cmd/link/internal/ld/mazdl.go): one
// import path a line, "/..." for a package and its subpackages, "#"
// comments.
func ReadPolicy(path string) (*Policy, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	p := &Policy{exact: map[string]bool{}}
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		if base, ok := strings.CutSuffix(line, "/..."); ok {
			p.exact[base] = true
			p.prefixes = append(p.prefixes, base+"/")
		} else {
			p.exact[line] = true
		}
	}
	if err := sc.Err(); err != nil {
		return nil, err
	}
	if len(p.exact) == 0 {
		return nil, fmt.Errorf("%s: no package listed", path)
	}
	return p, nil
}

// OwnCopies returns a finding for each function the plugin defines that
// belongs to a host-resident package. Such a plugin carries its own copy
// of code that must exist once, in the host: a second runtime, or a
// second copy of a package with state.
func (p *Policy) OwnCopies(plugin string) ([]Finding, error) {
	return nil, nil
}

type abiStamp struct {
	policy string
	pkgs   map[string]string
}

var _ = sort.Strings
