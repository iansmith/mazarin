// Copyright 2026 The Mazarin Authors.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

// Mazlink dlopen support.
//
// When -dlopen-host-packages=<policy> is passed, the linker converts every
// symbol owned by a policy-listed Go package into an UNDEF dynamic import
// (sym.SDYNIMPORT). Stock Go's linker infrastructure then routes:
//
//   - function call sites (R_CALL / R_CALLARM64) through .plt (via addpltsym),
//     which in turn emits R_*_JUMP_SLOT into .rela.plt and an UNDEF entry in
//     .dynsym.
//   - data references (R_GOTPCREL / R_ARM64_GOTPCREL) through .got (via
//     AddGotSym), which emits R_*_GLOB_DAT in .rela.dyn.
//   - .dynamic tags (DT_JMPREL, DT_PLTRELSZ, DT_PLTREL=DT_RELA, DT_PLTGOT)
//     get written by doelf()/elfdynhash() when the .rela.plt section is
//     non-empty.
//
// We also emit DT_NEEDED="mazarin-host" as a sanity label that mazdl.Open
// checks before binding. This file wires up the policy loader, matcher, and
// the symbol-rewrite pass that turns runtime/internal-runtime content into
// host imports. No ELF or architecture code lives here — that's all stock
// Go paths that activate when the symbol type is SDYNIMPORT.
//
// See design/MAZARIN-DLOPEN.md §2 (policy list), §3 (ABI contract), §4
// (linker changes). This is Phase 2.

package ld

import (
	"bufio"
	"cmd/link/internal/loader"
	"cmd/link/internal/sym"
	"crypto/sha256"
	"debug/elf"
	"flag"
	"fmt"
	"os"
	"sort"
	"strings"
)

// Flags declared here so this single file carries the whole dlopen surface.
// flag.String registers against the default FlagSet at init, and the linker's
// main.go flag.Parse() picks it up the same as any flag declared in main.go.
//
// -dlopen-host-packages makes this build a **plugin** (policy-matched symbols
// are rewritten to SDYNIMPORT so they resolve against the host at load time).
// -dlopen-host-exports makes this build a **host** (policy-matched symbols
// that are DEFINED in this binary are marked GLOBAL DEFINED in .dynsym so
// plugins built with -dlopen-host-packages can bind against them).
//
// The two flags are mutually exclusive; one makes a plugin, the other a host.
var (
	flagDlopenHostPackages = flag.String("dlopen-host-packages", "",
		"mazlink: path to policy file listing Go packages resolved against the host at plugin load time (plugin mode)")
	flagDlopenHostExports = flag.String("dlopen-host-exports", "",
		"mazlink: path to policy file listing Go packages this binary exports to plugins (host mode)")
)

// FlagDlopenHostPackages and FlagDlopenHostExports are exported so that
// arch-specific packages (arm64, amd64) can read the flag values from the ld
// package.  Use *ld.FlagDlopenHostPackages and *ld.FlagDlopenHostExports.
// These are the same *string pointers as the unexported flag variables above;
// dereferencing them after flag.Parse() yields the effective flag value.
var (
	FlagDlopenHostPackages = flagDlopenHostPackages
	FlagDlopenHostExports  = flagDlopenHostExports
)

// The soname-ish string we stamp into DT_NEEDED. mazdl.Open refuses to bind a
// plugin whose DT_NEEDED isn't this exact token. There is no glibc "search
// path" behavior — this is just a sanity tag that says "I expect to be loaded
// into a Mazarin host and resolve runtime.* against it."
const mazdlHostTag = "mazarin-host"

// HostPolicy is the parsed form of dlopen-host-packages.txt.
//
// Two match modes:
//   - exact: "runtime" matches only package "runtime".
//   - prefix (trailing /...): "internal/runtime/..." matches "internal/runtime",
//     "internal/runtime/atomic", "internal/runtime/gc", etc.
//
// Matching is done on the Go import path (SymPkg()), not symbol name, so a
// reflection/type symbol like "type:runtime.mspan" stays in the plugin unless
// its owning package is itself on the list.
type HostPolicy struct {
	exact    map[string]bool // import path → true
	prefixes []string        // includes the "internal/runtime/" trailing slash; matched with HasPrefix
	rawLines []string        // entries as written; Hash uses them
}

// loadHostPolicy parses a policy file. Format:
//
//	# comment line
//	runtime
//	internal/runtime/...
//
// Trailing "/..." means "this package and all subpackages." Leading/trailing
// whitespace is stripped. Blank lines and "#" comments are ignored.
func loadHostPolicy(path string) (*HostPolicy, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, fmt.Errorf("mazlink: open %s: %w", path, err)
	}
	defer f.Close()

	p := &HostPolicy{exact: map[string]bool{}}
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		p.rawLines = append(p.rawLines, line)
		if strings.HasSuffix(line, "/...") {
			// Prefix match: store "foo/bar/" (with trailing slash) so "foo/bar"
			// itself matches via == on the bare form, and "foo/bar/baz" via
			// HasPrefix. We handle both below in Matches.
			base := strings.TrimSuffix(line, "/...")
			p.exact[base] = true
			p.prefixes = append(p.prefixes, base+"/")
		} else {
			p.exact[line] = true
		}
	}
	if err := sc.Err(); err != nil {
		return nil, fmt.Errorf("mazlink: read %s: %w", path, err)
	}
	if len(p.exact) == 0 && len(p.prefixes) == 0 {
		return nil, fmt.Errorf("mazlink: policy file %s is empty", path)
	}
	return p, nil
}

// Matches reports whether importPath is owned by a policy-listed package.
// An empty path never matches (non-package symbols like compiler builtins).
func (p *HostPolicy) Matches(importPath string) bool {
	if importPath == "" || p == nil {
		return false
	}
	if p.exact[importPath] {
		return true
	}
	for _, pref := range p.prefixes {
		if strings.HasPrefix(importPath, pref) {
			return true
		}
	}
	return false
}

// rewriteHostSymsAsDynimport walks every loaded symbol; for each whose owning
// package matches the policy it:
//
//  1. flips SymType to SDYNIMPORT (turns DEFINED→UNDEF; stock Go's addpltsym,
//     AddGotSym, and Adddynsym all key off this),
//  2. drops the symbol's content bytes (the function body / data is no longer
//     the authoritative copy — the host's is),
//  3. zeroes its size, clears relocations (so deadcode doesn't drag other
//     runtime content into the plugin via a body that won't be emitted),
//  4. clears the outer/sub-symbol relationship (pclntab / funcdata pieces
//     keyed off the original function body would otherwise point into
//     now-orphaned sub-symbols),
//  5. stamps DynimpLib=mazarin-host + Extname=<name> so
//     elfadddynsym/elfdynhash produce the right .dynsym entry and
//     DT_NEEDED gets the correct soname association,
//  6. sets ELF symbol type (STT_FUNC vs STT_OBJECT) from the pre-rewrite
//     kind so the dynsym entry carries the right type bit — the arch's
//     reloc emission code (R_X86_64_PLT32 vs R_X86_64_GOTPCREL) ordinarily
//     looks at SymElfType.
//
// Must run after loadlib (so packages/syms are loaded) and before deadcode
// (so no orphan bodies survive the sweep). The loadlib hook at the end of
// (*Link).loadlib is the right place.
func rewriteHostSymsAsDynimport(ctxt *Link, p *HostPolicy) (converted int) {
	ldr := ctxt.loader
	// rewrittenText records the text symbols converted so far; see the
	// extname rule below.
	rewrittenText := map[loader.Sym]bool{}
	for i := loader.Sym(1); i < loader.Sym(ldr.NSym()); i++ {
		pkg := ldr.SymPkg(i)
		if !p.Matches(pkg) {
			continue
		}
		// Filter: only convert symbols the plugin would otherwise carry as
		// content (text, data, ro-data, bss). Leave already-undef, already-
		// host-obj, or already-dynimport alone.
		st := ldr.SymType(i)
		if !hostPolicyRewritable(st) {
			continue
		}
		// Don't flip hashed anonymous-type descriptors. `type:.<hash>` symbols
		// are content-hashed names for types the plugin uses internally
		// (interface method sets, closure envs, anon structs). They live in
		// relro data and their hash is stable across compilation units, so
		// the same type would mangle identically in the host and the plugin
		// — BUT the host is free to not instantiate a type that the plugin
		// happens to need, producing an unresolved dynsym at load time. Keep
		// them local so the plugin's own copy fills its GOT/.rela.dyn slots
		// directly (mazdl reloc code uses base + sym.Value whenever the
		// dynsym entry's section is not SHN_UNDEF). Post-load, typelinks /
		// itabs dedup unifies pointer identity against host types.
		if name := ldr.SymName(i); strings.HasPrefix(name, "type:.") {
			continue
		}

		// Record the pre-rewrite kind for the ELF type hint below.
		wasText := st.IsText()

		sb := ldr.MakeSymbolUpdater(i)
		sb.SetType(sym.SDYNIMPORT)
		sb.SetData(nil)
		sb.SetSize(0)
		sb.ResetRelocs()
		// Sub-symbols (pclntab / funcdata slivers) whose outer is this sym
		// will become unreferenced once we drop the content above, and
		// deadcode will sweep them. Loader has no SetOuterSym to clear the
		// back-pointer explicitly; we rely on the reachability walk.
		// DT_NEEDED "mazarin-host" is a single string for every import; the
		// actual binding happens by name against the host's global export
		// table, not by library-file resolution. DynimpLib is still required
		// for elfdynhash to build .gnu.version_r entries consistently.
		ldr.SetSymDynimplib(i, mazdlHostTag)
		// ABI-aware extname. A plugin reloc against an ABI0 text symbol
		// (e.g. internal/runtime/syscall/linux.Syscall6 — declared in
		// assembly, stack-based calling convention) MUST bind to the
		// host's ABI0 body, not an ABIInternal wrapper: the two pass
		// arguments and results differently, so a call bound across ABIs
		// runs with garbled values.
		//
		// The host names a function's ABI0 symbol name+".abi0" exactly
		// when an ABIInternal text symbol of the same name exists, and
		// plain otherwise (symtab.go mangleABIName for .symtab,
		// emitHostExportsDynsym below for .dynsym). Apply the same rule
		// here. Host and plugin load the same objects for a policy
		// package (mazdl's ABI stamp check holds them to that), so the
		// two spellings agree and mazdl binds by exact name, with no
		// fallback from one ABI's name to the other's. The ABIInternal
		// symbol may already have been rewritten by this loop, so it
		// counts whether it is still text or was text.
		extname := ldr.SymName(i)
		if wasText {
			rewrittenText[i] = true
			if ldr.SymVersion(i) == sym.SymVerABI0 && abi0NeedsSuffix(ldr, extname, rewrittenText) {
				extname += ".abi0"
			}
		}
		ldr.SetSymExtname(i, extname)
		ldr.SetSymDynimpvers(i, "")
		if wasText {
			ldr.SetSymElfType(i, elf.STT_FUNC)
		} else {
			ldr.SetSymElfType(i, elf.STT_OBJECT)
		}
		converted++
	}
	// Queue a single DT_NEEDED "mazarin-host" entry for this binary. We can't
	// call adddynlib directly here: ctxt.Dynamic is populated later by
	// setArchSyms (after doelf), so adddynlib would panic on the null symbol.
	// Appending to dynlib (a package-level slice drained by addexport) matches
	// how stock cgo_import_dynamic stages libraries for later emission.
	dynlib = append(dynlib, mazdlHostTag)
	emitABIStamp(ctxt, p)
	return converted
}

// abi0NeedsSuffix reports whether the ABI0 text symbol called name is
// spelled name+".abi0" in a dynamic symbol table: it is exactly when an
// ABIInternal text symbol of the same name exists. A host's exports and
// a plugin's imports must be named by this one rule, since mazdl binds
// by exact name. wasText holds symbols that were text before
// rewriteHostSymsAsDynimport converted them; a host link passes nil.
func abi0NeedsSuffix(ldr *loader.Loader, name string, wasText map[loader.Sym]bool) bool {
	alt := ldr.Lookup(name, sym.SymVerABIInternal)
	return alt != 0 && (ldr.SymType(alt).IsText() || wasText[alt])
}

// The ABI stamp.
//
// A plugin is compiled against the export data of the host-resident
// packages but runs against the host's copy of their code. If the two
// were built from different versions of a package, struct layouts and
// inlined bodies disagree and the plugin corrupts memory. Stock Go
// guards this with go:link.pkghash symbols that glibc binds to the main
// program's copy (runtime.plugin_lastmoduleinit compares them); under
// mazlink a plugin defines those symbols itself, so that check compares
// the plugin with itself.
//
// Instead both sides carry one data symbol, mazdlABIStampSym, naming
// the policy they were linked with and listing every policy package
// they linked with the fingerprint of its export data (the same value
// the stock pkghash uses):
//
//	mazlink-abi-2\n
//	policy <16 hex digits>\n             (HostPolicy.Hash)
//	<import path> <16 hex digits>\n      (sorted, one per package)
//	\x00
//
// mazdl.Open reads the plugin's copy and the host's and refuses the
// plugin unless the policies are equal and every package the plugin
// lists is in the host with the same fingerprint (mazarin/mazdl/abi.go
// parses this format; keep the two in step).
//
// The policy line is needed because the package list only covers what
// the plugin imported from the host. A plugin linked with a policy that
// lacks a package the host's has would link its own copy of that
// package (for mazdl: a second, empty module table) and not list it.
//
// A fingerprint depends on build tags, overlays and, for packages
// outside GOROOT, the absolute path of their sources (export data
// records file positions; the compiler writes GOROOT files as
// $GOROOT/... and everything else as an absolute name unless -trimpath
// is given, which this build does not use). So host and plugins must
// compile the policy packages the same way, from one tree at one path.
const (
	mazdlABIStampSym   = "mazlink.abistamp"
	mazdlABIStampMagic = "mazlink-abi-2"
)

// Hash identifies the policy by its content: the sorted, de-duplicated
// entries as written in the file, without comments or blank lines. Two
// policy files with the same entries in another order hash the same.
func (p *HostPolicy) Hash() string {
	entries := append([]string(nil), p.rawLines...)
	sort.Strings(entries)
	h := sha256.New()
	for i, e := range entries {
		if i > 0 && e == entries[i-1] {
			continue
		}
		h.Write([]byte(e))
		h.Write([]byte{'\n'})
	}
	return fmt.Sprintf("%x", h.Sum(nil)[:8])
}

// emitABIStamp creates the ABI stamp symbol and exports it. Like its
// two callers it runs at the end of loadlib: every library's
// fingerprint is known and deadcode has not run, so adding the symbol
// to dynexp both roots it and puts it in .dynsym. In a host it is also
// in .symtab, which is where the Mazarin kernel reads host exports.
func emitABIStamp(ctxt *Link, p *HostPolicy) {
	ldr := ctxt.loader
	var lines []string
	for _, l := range ctxt.Library {
		if p.Matches(l.Pkg) {
			lines = append(lines, fmt.Sprintf("%s %x\n", l.Pkg, l.Fingerprint[:]))
		}
	}
	sort.Strings(lines)
	blob := mazdlABIStampMagic + "\n" + "policy " + p.Hash() + "\n" + strings.Join(lines, "") + "\x00"

	sb := ldr.CreateSymForUpdate(mazdlABIStampSym, 0)
	sb.SetType(sym.SRODATA)
	sb.SetData([]byte(blob))
	sb.SetSize(int64(len(blob)))
	s := sb.Sym()
	ldr.SetSymExtname(s, mazdlABIStampSym)
	ldr.SetAttrCgoExportDynamic(s, true)
	ctxt.dynexp = append(ctxt.dynexp, s)
}

// hostPolicyRewritable reports whether a symbol's current kind is a sensible
// candidate for conversion to SDYNIMPORT. We deliberately skip kinds that
// either already are imports (SDYNIMPORT, SHOSTOBJ, SUNDEFEXT, SXREF) or
// that correspond to linker-generated metadata we don't own (Sxxx == 0, and
// the pclntab/funcdata kinds which are owner-keyed).
func hostPolicyRewritable(k sym.SymKind) bool {
	// IsText() covers STEXT..STEXTEND; IsData() covers SNOPTRDATA..SNOPTRBSS
	// (which includes SDATA, SRODATA, SBSS, STLSBSS, SGOFUNC, etc.). These are
	// the kinds whose content would otherwise be emitted into the plugin image.
	if k.IsText() || k.IsData() {
		return true
	}
	return false
}

// emitHostExportsDynsym is Phase 3 of design/MAZARIN-DLOPEN.md: walk every
// loaded symbol, and for each DEFINED symbol whose owning Go package is on
// the policy list, mark it as a dynamic cgo export. Stock Go's addexport()
// pass (called from asmb) walks ctxt.dynexp and hands each entry to
// Adddynsym, which in turn calls elfadddynsym — the result is a
// GLOBAL|DEFAULT dynsym entry with STT_FUNC (for text) or STT_OBJECT (for
// data), pointing at the symbol's in-binary address. Plugins built with
// -dlopen-host-packages contain matching UNDEF entries; at load time mazdl
// binds the two by name.
//
// We reuse the existing CgoExportDynamic machinery rather than writing a
// parallel emission path: it is exactly the "GLOBAL DEFINED in .dynsym"
// semantics we want, and it already handles ELF niceties (dynamic linking
// required, symtab sizing, STT_FUNC vs STT_OBJECT, reachability assert).
//
// Must run at the same place as rewriteHostSymsAsDynimport — end of
// loadlib — so all package symbols exist, and before deadcode, because
// every entry of ctxt.dynexp is a deadcode root (deadcode.go marks them
// all). So a policy symbol is kept and exported whether or not the host
// itself references it: a plugin may be the only caller. What a host
// does not export is a policy package it never links, and the symbols
// this function skips below: hashed type helpers, and every name that
// contains ".func". That filter is meant for closures but also drops
// ordinary functions such as runtime.funcline1. A host whose exports come
// from .dynsym (the Linux smoke host) never offers those. Mazarin serves
// plugin imports from the host's whole .symtab, so they are offered there
// when the host itself reaches them; but they are not deadcode roots, so
// one that only a plugin calls is dropped.
// emitABIStamp relies on the same rooting for the stamp symbol.
func emitHostExportsDynsym(ctxt *Link, p *HostPolicy) (exported int) {
	ldr := ctxt.loader
	// Force dynamic-linking mode on the output binary. Stock Go's linksetup
	// sets FlagD=true (suppressing .dynsym) when BuildMode=Exe and nothing
	// has imported a shared library. We are exporting dynsym without any
	// imports, so bump havedynamic to keep the dynamic-linking pipeline alive.
	havedynamic = 1

	for i := loader.Sym(1); i < loader.Sym(ldr.NSym()); i++ {
		pkg := ldr.SymPkg(i)
		if !p.Matches(pkg) {
			continue
		}
		st := ldr.SymType(i)
		// Export text + all data-like kinds. IsData() spans
		// SNOPTRDATA..SNOPTRBSS, covering SDATA, SINITARR, SBSS,
		// SNOPTRBSS — every ordinary writable/zero-init global. A prior
		// version used IsNOPTRDATA() which only covers SNOPTRDATA..
		// SNOPTRDATAEND and silently dropped BSS symbols like
		// runtime.writeBarrier, producing an "unresolved symbol
		// (R_*_GLOB_DAT)" at plugin load. IsRODATA catches read-only
		// vars in their separate kind range. Text is exported for the
		// obvious reason — plugin code calls it through JUMP_SLOT.
		if !st.IsText() && !st.IsData() && !st.IsRODATA() {
			continue
		}
		name := ldr.SymName(i)
		// Don't export hashed anonymous-type descriptors. Plugins keep their
		// own local `type:.<hash>` copies (see rewriteHostSymsAsDynimport),
		// so these would go unused by mazdl and only inflate dynsym.
		// Note we do still export *named* types like `type:runtime.mspan` —
		// only the mangled `type:.<b64hash>` form is skipped.
		if strings.HasPrefix(name, "type:.") {
			continue
		}
		// Skip closures (function literals nested inside another function).
		// Their pcln aux syms are co-owned with the outer function; marking
		// them as independent dynamic exports roots them in deadcode but
		// pclntab generation later trips over partially-resolved aux data.
		// Closures are not useful to export anyway — plugins can't call them
		// by name. See mazdl investigation log for 2026-04-18.
		if strings.Contains(name, ".func") {
			continue
		}
		// Name-collision handling for ABI0 wrapper entry points.
		//
		// The loader may carry both an ABIInternal copy (version=1) AND an
		// ABI0 adapter (version=0) of the same function under the same
		// SymName. The static symtab disambiguates by appending ".abi0" to
		// the wrapper name (see symtab.go:mangleABIName); dynsym emission
		// uses SymExtname verbatim, so two entries would otherwise land in
		// .dynsym under identical names, and a plugin's ABIInternal call
		// (arg in R0) could bind to the ABI0 wrapper, whose prologue loads
		// the argument from the stack.
		//
		// So, as in .symtab: when both exist, ABIInternal keeps the plain
		// name and ABI0 gets the ".abi0" suffix; a function with only an
		// ABI0 body keeps the plain name. rewriteHostSymsAsDynimport names
		// a plugin's imports by the same rule, and mazdl binds by exact
		// name.
		if st.IsText() && ldr.SymVersion(i) == sym.SymVerABI0 {
			if abi0NeedsSuffix(ldr, name, nil) {
				// Both variants present. Rename this one with the .abi0
				// suffix so the ABIInternal copy keeps the plain name.
				ldr.SetSymExtname(i, name+".abi0")
				ldr.SetAttrCgoExportDynamic(i, true)
				ctxt.dynexp = append(ctxt.dynexp, i)
				exported++
				continue
			}
			// ABI0-only: export under the plain name, which is also what
			// a plugin asks for. Falls through to the default
			// SetSymExtname-to-SymName path below.
		}
		if ldr.SymExtname(i) == "" {
			ldr.SetSymExtname(i, ldr.SymName(i))
		}
		ldr.SetAttrCgoExportDynamic(i, true)
		ctxt.dynexp = append(ctxt.dynexp, i)
		exported++
	}
	emitABIStamp(ctxt, p)
	return exported
}
