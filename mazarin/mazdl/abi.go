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
// data symbol, abiStampSym, that lists each policy package it linked
// and the fingerprint of that package's export data:
//
//	mazlink-abi-1\n
//	<import path> <hex fingerprint>\n      (one per package)
//	\x00
//
// (emitABIStamp in mazlink-patches/cmd/link/internal/ld/mazdl.go writes
// it; keep the two in step.) checkABI refuses a plugin unless every
// package it lists is in the host's stamp with the same fingerprint.
// The host may carry packages the plugin does not use.
//
// This replaces the check stock Go does in runtime.plugin_lastmoduleinit,
// which cannot fire here: it compares the plugin's go:link.pkghash
// symbols with the main program's through a dynamic symbol binding, and
// a mazlink plugin defines those symbols itself.
const (
	abiStampSym   = "mazlink.abistamp"
	abiStampMagic = "mazlink-abi-1"

	// abiStampMax bounds the scan for the stamp's terminating NUL when
	// only its address is known (the host's). A real stamp is under 1 KB.
	abiStampMax = 1 << 16
)

// parseABIStamp turns stamp text into import path -> fingerprint.
func parseABIStamp(text string) (map[string]string, bool) {
	lines := strings.Split(strings.TrimSuffix(text, "\n"), "\n")
	if lines[0] != abiStampMagic {
		return nil, false
	}
	pkgs := make(map[string]string, len(lines)-1)
	for _, line := range lines[1:] {
		pkg, fp, ok := strings.Cut(line, " ")
		if !ok || pkg == "" || fp == "" {
			return nil, false
		}
		pkgs[pkg] = fp
	}
	return pkgs, true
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
func hostABI() (map[string]string, error) {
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
		if uintptr(s.Value) < loLoad || uintptr(s.Value)+uintptr(s.Size) > hiLoad || s.Size == 0 {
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
	if len(plugin) == 0 {
		return errorf("Open", filename, abiStampSym, "the plugin's ABI stamp lists no host package; every plugin uses the host's runtime")
	}
	for pkg, fp := range plugin {
		hostFP, ok := host[pkg]
		if !ok {
			return errorf("Open", filename, "", "plugin was built against host package %s, which this host does not carry", pkg)
		}
		if hostFP != fp {
			return errorf("Open", filename, "", "plugin was built against a different version of host package %s (plugin %s, host %s)", pkg, fp, hostFP)
		}
	}
	return nil
}
