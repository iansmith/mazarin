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
	f, err := elf.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	syms, err := f.Symbols()
	if err != nil {
		return nil, fmt.Errorf("%s: reading .symtab: %w (a host without a symbol table offers its plugins nothing)", path, err)
	}
	h := &Host{Path: path, Machine: f.Machine, syms: make(map[string]bool, len(syms))}
	for _, s := range syms {
		typ := elf.ST_TYPE(s.Info)
		if s.Value == 0 || s.Name == "" || (typ != elf.STT_FUNC && typ != elf.STT_OBJECT) {
			continue
		}
		h.syms[s.Name] = true
		if s.Name == abiStampSym {
			if text, ok := symbolBytes(f, s); ok {
				h.stamp, _ = parseABIStamp(text)
			}
		}
	}
	if len(h.syms) == 0 {
		return nil, fmt.Errorf("%s: its .symtab has no function or data symbol", path)
	}
	return h, nil
}

// symbolBytes returns the bytes of a defined data symbol, without the NUL
// that ends it. It finds them by address, through the PT_LOAD segments, as
// the loader does in memory. The symbol's section index is no help:
// mazlink's .dynsym entries carry one that does not match the section
// the address lies in.
func symbolBytes(f *elf.File, s elf.Symbol) (string, bool) {
	if s.Size == 0 {
		return "", false
	}
	for _, p := range f.Progs {
		if p.Type != elf.PT_LOAD || s.Value < p.Vaddr || s.Value-p.Vaddr > p.Filesz || s.Size > p.Filesz-(s.Value-p.Vaddr) {
			continue
		}
		data := make([]byte, s.Size)
		if _, err := p.ReadAt(data, int64(s.Value-p.Vaddr)); err != nil {
			return "", false
		}
		return strings.TrimSuffix(string(data), "\x00"), true
	}
	return "", false
}

// parseABIStamp parses the stamp mazlink writes (emitABIStamp in
// mazlink-patches/cmd/link/internal/ld/mazdl.go; mazdl/abi.go has the
// loader's parser).
func parseABIStamp(text string) (*abiStamp, bool) {
	lines := strings.Split(strings.TrimSuffix(text, "\n"), "\n")
	if len(lines) < 2 || lines[0] != abiStampMagic {
		return nil, false
	}
	policy, ok := strings.CutPrefix(lines[1], "policy ")
	if !ok || policy == "" {
		return nil, false
	}
	st := &abiStamp{policy: policy, pkgs: make(map[string]string, len(lines)-2)}
	for _, line := range lines[2:] {
		pkg, fp, ok := strings.Cut(line, " ")
		if !ok || pkg == "" || fp == "" {
			return nil, false
		}
		st.pkgs[pkg] = fp
	}
	return st, true
}

// relocKinds says, for a machine, which relocation type needs no symbol
// and which types the loader can apply against one.
func relocKinds(m elf.Machine) (relative uint32, applied map[uint32]bool, name func(uint32) string, ok bool) {
	switch m {
	case elf.EM_AARCH64:
		return uint32(elf.R_AARCH64_RELATIVE), map[uint32]bool{
			uint32(elf.R_AARCH64_GLOB_DAT):  true,
			uint32(elf.R_AARCH64_ABS64):     true,
			uint32(elf.R_AARCH64_JUMP_SLOT): true,
		}, func(t uint32) string { return elf.R_AARCH64(t).String() }, true
	case elf.EM_X86_64:
		return uint32(elf.R_X86_64_RELATIVE), map[uint32]bool{
			uint32(elf.R_X86_64_GLOB_DAT): true,
			uint32(elf.R_X86_64_64):       true,
			uint32(elf.R_X86_64_JMP_SLOT): true,
		}, func(t uint32) string { return elf.R_X86_64(t).String() }, true
	}
	return 0, nil, nil, false
}

// Check returns every reason the host could not load the plugin. An
// error means the plugin file could not be read at all.
func (h *Host) Check(plugin string) ([]Finding, error) {
	f, err := elf.Open(plugin)
	if err != nil {
		return nil, err
	}
	defer f.Close()

	var found []Finding
	add := func(symbol, format string, args ...any) {
		found = append(found, Finding{Plugin: plugin, Symbol: symbol, Msg: fmt.Sprintf(format, args...)})
	}

	if f.Machine != h.Machine {
		add("", "built for %v, but its host %s is %v", f.Machine, h.Path, h.Machine)
		return found, nil
	}
	relative, applied, relocName, ok := relocKinds(f.Machine)
	if !ok {
		add("", "no loader exists for %v", f.Machine)
		return found, nil
	}
	if f.Type != elf.ET_DYN {
		add("", "expected ET_DYN, got %v", f.Type)
		return found, nil
	}
	libs, err := f.ImportedLibraries()
	if err != nil {
		return nil, fmt.Errorf("%s: DT_NEEDED: %w", plugin, err)
	}
	if len(libs) != 1 || libs[0] != hostSoname {
		add("", "DT_NEEDED must be exactly [%q], got %v", hostSoname, libs)
	}
	dynsyms, err := f.DynamicSymbols()
	if err != nil {
		return nil, fmt.Errorf("%s: .dynsym: %w", plugin, err)
	}

	h.checkABI(f, dynsyms, add)

	// The same sections, in the same order, as bindELF.
	relaDyn, err := sectionBytes(f, ".rela.dyn")
	if err == nil && len(relaDyn) == 0 {
		relaDyn, err = sectionBytes(f, ".rela")
	}
	if err != nil {
		return nil, fmt.Errorf("%s: %w", plugin, err)
	}
	relaPlt, err := sectionBytes(f, ".rela.plt")
	if err != nil {
		return nil, fmt.Errorf("%s: %w", plugin, err)
	}
	reported := map[string]bool{}
	for _, rela := range [][]byte{relaDyn, relaPlt} {
		for off := 0; off+24 <= len(rela); off += 24 {
			rOffset := f.ByteOrder.Uint64(rela[off:])
			rInfo := f.ByteOrder.Uint64(rela[off+8:])
			rType, rSym := uint32(rInfo), uint32(rInfo>>32)
			if rType == relative {
				continue
			}
			// debug/elf leaves out the null symbol, so dynamic symbol
			// n is dynsyms[n-1].
			if rSym == 0 || rSym > uint32(len(dynsyms)) {
				add("", "reloc at 0x%x references out-of-range sym index %d", rOffset, rSym)
				continue
			}
			sym := dynsyms[rSym-1]
			if sym.Section == elf.SHN_UNDEF && !h.Has(sym.Name) && !reported[sym.Name] {
				reported[sym.Name] = true
				add(sym.Name, "unresolved symbol: host %s does not define it (reloc type %s at 0x%x)", h.Path, relocName(rType), rOffset)
			}
			if !applied[rType] && !reported["type "+relocName(rType)] {
				reported["type "+relocName(rType)] = true
				add(sym.Name, "unsupported reloc type %s at 0x%x", relocName(rType), rOffset)
			}
		}
	}
	sort.SliceStable(found, func(i, j int) bool { return found[i].Symbol < found[j].Symbol })
	return found, nil
}

// checkABI is mazdl's checkABI (abi.go) on file bytes.
func (h *Host) checkABI(f *elf.File, dynsyms []elf.Symbol, add func(symbol, format string, args ...any)) {
	if h.stamp == nil {
		add(abiStampSym, "the host %s has no ABI stamp, or a malformed one", h.Path)
		return
	}
	var plugin *abiStamp
	for _, s := range dynsyms {
		if s.Name != abiStampSym || s.Section == elf.SHN_UNDEF {
			continue
		}
		text, ok := symbolBytes(f, s)
		if ok {
			plugin, ok = parseABIStamp(text)
		}
		if !ok {
			add(abiStampSym, "the plugin's ABI stamp is malformed")
			return
		}
		break
	}
	if plugin == nil {
		add(abiStampSym, "the plugin has no ABI stamp: relink it with the current mazlink")
		return
	}
	if plugin.policy != h.stamp.policy {
		add("", "plugin was linked with a different host-package policy than the host (plugin %s, host %s): the two would not agree on which packages live in the host", plugin.policy, h.stamp.policy)
		return
	}
	if len(plugin.pkgs) == 0 {
		add(abiStampSym, "the plugin's ABI stamp lists no host package; every plugin uses the host's runtime")
		return
	}
	pkgs := make([]string, 0, len(plugin.pkgs))
	for pkg := range plugin.pkgs {
		pkgs = append(pkgs, pkg)
	}
	sort.Strings(pkgs)
	for _, pkg := range pkgs {
		hostFP, ok := h.stamp.pkgs[pkg]
		switch {
		case !ok:
			add("", "plugin was built against host package %s, which this host does not carry", pkg)
		case hostFP != plugin.pkgs[pkg]:
			add("", "plugin was built against a different version of host package %s (plugin %s, host %s); host and plugins must be built from the same sources, in the same tree at the same path, with the same overlay and tags", pkg, plugin.pkgs[pkg], hostFP)
		}
	}
}

func sectionBytes(f *elf.File, name string) ([]byte, error) {
	s := f.Section(name)
	if s == nil {
		return nil, nil
	}
	return s.Data()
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
	f, err := elf.Open(plugin)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	syms, err := f.Symbols()
	if err != nil {
		return nil, fmt.Errorf("%s: reading .symtab: %w", plugin, err)
	}
	var found []Finding
	seen := map[string]bool{}
	for _, s := range syms {
		// Size 0: runtime.text and runtime.etext, which the linker
		// puts at the ends of every module's code. They mark a range
		// and are no function of the runtime's.
		if s.Section == elf.SHN_UNDEF || elf.ST_TYPE(s.Info) != elf.STT_FUNC || s.Size == 0 || seen[s.Name] {
			continue
		}
		pkg, ok := p.packageOf(s.Name)
		if !ok {
			continue
		}
		seen[s.Name] = true
		found = append(found, Finding{Plugin: plugin, Symbol: s.Name,
			Msg: "the plugin defines this function of host-resident package " + pkg + ": it carries its own copy of code that must exist once, in the host"})
	}
	sort.Slice(found, func(i, j int) bool { return found[i].Symbol < found[j].Symbol })
	return found, nil
}

// packageOf returns the host-resident package a function symbol belongs
// to. A linker symbol is named "<import path>.<name>".
//
// An instantiation of a generic function ("runtime.AddCleanup[...]") is
// not the package's own code: the compiler emits it into the package
// that instantiates it, so every plugin that calls runtime.AddCleanup
// defines one, and rightly. The same goes for a method-value wrapper
// ("fsclient.FSClient.ReadFile-fm"), which the compiler emits where the
// method value is taken.
//
// The name is all there is to go by here; the linker goes by the package a
// symbol was compiled in. A runtime function that is named into another
// package by go:linkname ("sync.runtime_Semacquire") is therefore missed. A
// plugin with its own runtime defines thousands that are not.
func (p *Policy) packageOf(symbol string) (string, bool) {
	if strings.Contains(symbol, "[") || strings.HasSuffix(symbol, "-fm") {
		return "", false
	}
	for pkg := range p.exact {
		if strings.HasPrefix(symbol, pkg+".") {
			return pkg, true
		}
	}
	for _, prefix := range p.prefixes {
		if rest, ok := strings.CutPrefix(symbol, prefix); ok {
			// rest is "<sub/package>.<name>"; the path ends at the
			// first dot after its last slash.
			slash := strings.LastIndex(rest, "/")
			if dot := strings.Index(rest[slash+1:], "."); dot >= 0 {
				return prefix + rest[:slash+1+dot], true
			}
		}
	}
	return "", false
}

type abiStamp struct {
	policy string
	pkgs   map[string]string
}
