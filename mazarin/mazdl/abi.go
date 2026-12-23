package mazdl

import (
	"debug/elf"
	"strings"
	"unsafe"
)

// The ABI stamp check.
//
// A plugin is compiled against the export data of the host-resident
// packages (mazlink-patches/policy/dlopen-host-packages.txt) and runs
// against the host's copy of their code. mazlink stamps both with one
// data symbol, abiStampSym, that names the policy it was linked with
// and lists each policy package it linked with the fingerprint of that
// package's export data:
//
//	mazlink-abi-2\n
//	policy <hex hash of the policy's entries>\n
//	<import path> <hex fingerprint>\n      (one per package)
//	\x00
//
// (emitABIStamp in mazlink-patches/cmd/link/internal/ld/mazdl.go writes
// it; keep the two in step.) checkABI refuses a plugin unless its
// policy equals the host's and every package it lists is in the host's
// stamp with the same fingerprint. The host may carry packages the
// plugin does not use.
//
// A fingerprint is a hash of the package's export data, which records
// source positions. For a package outside GOROOT those are absolute
// file names (GOROOT files are recorded as $GOROOT/...), so the same
// sources built in another directory give another fingerprint for
// mazdl, mazhost and fsclient. Host and plugins therefore have to be
// built from one tree at one path; the mismatch error says so.
//
// The policy has to match as well as the packages: a plugin linked with
// a policy that lacks a package the host's has would carry its own copy
// of that package, with its own state, and would not list it.
//
// This replaces the check stock Go does in runtime.plugin_lastmoduleinit,
// which cannot fire here: it compares the plugin's go:link.pkghash
// symbols with the main program's through a dynamic symbol binding, and
// a mazlink plugin defines those symbols itself.
const (
	abiStampSym   = "mazlink.abistamp"
	abiStampMagic = "mazlink-abi-2"

	// abiStampMax bounds the scan for the stamp's terminating NUL when
	// only its address is known (the host's). A real stamp is under 1 KB.
	abiStampMax = 1 << 16
)

// abiStamp is a parsed ABI stamp.
type abiStamp struct {
	policy string            // hash of the policy the module was linked with
	pkgs   map[string]string // import path -> export-data fingerprint
}

// parseABIStamp parses stamp text.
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

// cstring copies the NUL-terminated bytes at addr, up to max.
func cstring(addr uintptr, max int) (string, bool) {
	p := unsafe.Slice((*byte)(unsafe.Pointer(addr)), max)
	for i, c := range p {
		if c == 0 {
			return string(p[:i]), true
		}
	}
	return "", false
}

// hostABI returns the host's stamp, reading it on first use. Caller
// holds modulesMu.
func hostABI() (*abiStamp, error) {
	host := modules[hostSoname]
	if host.abi != nil {
		return host.abi, nil
	}
	addr, ok := host.exports[abiStampSym]
	if !ok {
		return nil, errorf("Open", "", abiStampSym, "the host has no ABI stamp: it was not linked by a mazlink that stamps -dlopen-host-exports builds")
	}
	text, ok := cstring(addr, abiStampMax)
	if ok {
		host.abi, ok = parseABIStamp(text)
	}
	if !ok {
		return nil, errorf("Open", "", abiStampSym, "the host's ABI stamp is malformed")
	}
	return host.abi, nil
}

// checkABI compares the plugin's ABI stamp with the host's. The plugin
// is mapped so that file address v is at relocBase+v, and its image
// covers file addresses loLoad to hiLoad. Caller holds modulesMu.
func checkABI(filename string, relocBase, loLoad, hiLoad uintptr, dynsyms []elf.Symbol) error {
	host, err := hostABI()
	if err != nil {
		return err
	}
	var text string
	found := false
	for _, s := range dynsyms {
		if s.Name != abiStampSym || s.Section == elf.SHN_UNDEF {
			continue
		}
		// Compare without adding Value and Size, which a corrupt file can
		// choose so that the sum wraps.
		if s.Size == 0 || uintptr(s.Value) < loLoad || uintptr(s.Value) > hiLoad || uintptr(s.Size) > hiLoad-uintptr(s.Value) {
			return errorf("Open", filename, abiStampSym, "the plugin's ABI stamp lies outside its image")
		}
		raw := unsafe.Slice((*byte)(unsafe.Pointer(relocBase+uintptr(s.Value))), s.Size)
		text = strings.TrimSuffix(string(raw), "\x00")
		found = true
		break
	}
	if !found {
		return errorf("Open", filename, abiStampSym, "the plugin has no ABI stamp: relink it with the current mazlink")
	}
	plugin, ok := parseABIStamp(text)
	if !ok {
		return errorf("Open", filename, abiStampSym, "the plugin's ABI stamp is malformed")
	}
	if plugin.policy != host.policy {
		return errorf("Open", filename, "", "plugin was linked with a different host-package policy than the host (plugin %s, host %s): the two would not agree on which packages live in the host", plugin.policy, host.policy)
	}
	if len(plugin.pkgs) == 0 {
		return errorf("Open", filename, abiStampSym, "the plugin's ABI stamp lists no host package; every plugin uses the host's runtime")
	}
	// In sorted order, so that a plugin that differs from the host in
	// several packages always names the same one. (A hand sort: mazdl is
	// host-resident, and a new import would join the host's package set.)
	names := make([]string, 0, len(plugin.pkgs))
	for pkg := range plugin.pkgs {
		names = append(names, pkg)
	}
	for i := 1; i < len(names); i++ {
		for j := i; j > 0 && names[j] < names[j-1]; j-- {
			names[j], names[j-1] = names[j-1], names[j]
		}
	}
	for _, pkg := range names {
		fp := plugin.pkgs[pkg]
		hostFP, ok := host.pkgs[pkg]
		if !ok {
			return errorf("Open", filename, "", "plugin was built against host package %s, which this host does not carry", pkg)
		}
		if hostFP != fp {
			return errorf("Open", filename, "", "plugin was built against a different version of host package %s (plugin %s, host %s); host and plugins must be built from the same sources, in the same tree at the same path, with the same overlay and tags", pkg, fp, hostFP)
		}
	}
	return nil
}
