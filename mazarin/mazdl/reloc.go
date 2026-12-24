//go:build arm64 || (linux && amd64)

package mazdl

import (
	"debug/elf"
	"encoding/binary"
	"unsafe"
)

// The relocation types named here (relocType and the four r* constants)
// are the architecture's; reloc_arm64.go and reloc_amd64.go define them.

// applyRelative walks a .rela.dyn-style table and applies all RELATIVE
// entries. A RELATIVE reloc has no symbol: the addend is the offset
// within the module at which the target lives, and we write
// `base + addend` to *(base + r_offset). This is the self-contained
// pass that runs before any symbol resolution; after RELATIVE is
// applied, all intra-module pointer fields are valid.
//
// Other reloc types in .rela.dyn (GLOB_DAT and 64-bit absolute against
// named syms) are skipped here and handled in applySymbolRelocs, which
// needs the host's exports.
func applyRelative(base uintptr, rela []byte) error {
	for off := 0; off+24 <= len(rela); off += 24 {
		rOffset := binary.LittleEndian.Uint64(rela[off:])
		rInfo := binary.LittleEndian.Uint64(rela[off+8:])
		rAddend := int64(binary.LittleEndian.Uint64(rela[off+16:]))
		rType := uint32(rInfo & 0xffffffff)

		if relocType(rType) != rRelative {
			continue
		}
		target := base + uintptr(rOffset)
		val := uint64(int64(base) + rAddend)
		*(*uint64)(unsafe.Pointer(target)) = val
	}
	return nil
}

// applySymbolRelocs walks .rela.dyn and .rela.plt and resolves every
// non-RELATIVE entry by looking up its symbol name in the host's exports.
// Supported types:
//   - rGlobDat  : *(base + r_offset) = symaddr + addend
//   - rJumpSlot : *(base + r_offset) = symaddr
//   - rAbs64    : *(base + r_offset) = symaddr + addend
//
// Anything else is reported as an unsupported reloc and aborts the
// load — better to fail loudly than silently leave a slot with a garbage
// value that crashes the plugin later.
func applySymbolRelocs(base uintptr, rela []byte, syms []elf.Symbol) error {
	for off := 0; off+24 <= len(rela); off += 24 {
		rOffset := binary.LittleEndian.Uint64(rela[off:])
		rInfo := binary.LittleEndian.Uint64(rela[off+8:])
		rAddend := int64(binary.LittleEndian.Uint64(rela[off+16:]))
		rType := uint32(rInfo & 0xffffffff)
		rSym := uint32(rInfo >> 32)

		rt := relocType(rType)
		if rt == rRelative {
			continue
		}

		if rSym == 0 || rSym >= uint32(len(syms)+1) {
			return errorf("Open", "", "", "reloc at 0x%x references out-of-range sym index %d", rOffset, rSym)
		}
		// debug/elf returns dynsyms starting at index 1 (skipping the
		// STN_UNDEF entry at index 0), so rSym-1 is the right offset.
		sym := syms[rSym-1]

		// Resolution order:
		//  1. If the symbol is DEFINED in this plugin (section != UND),
		//     use base + sym.Value. A Go plugin can emit GLOB_DAT
		//     against its own data symbols (e.g. internal/strconv
		//     lookup tables) because the compiler threads the reference
		//     through an indirection regardless of who defines it.
		//  2. Otherwise (SHN_UNDEF) look the name up in the host's
		//     exports — this is where host-resident policy symbols land.
		var symAddr uintptr
		if sym.Section != elf.SHN_UNDEF {
			symAddr = base + uintptr(sym.Value)
		} else {
			var ok bool
			if symAddr, ok = resolveImport(sym.Name); !ok {
				return errorf("Open", "", sym.Name, "unresolved symbol (reloc type %v at 0x%x)", rt, rOffset)
			}
		}
		target := base + uintptr(rOffset)

		switch rt {
		case rGlobDat, rAbs64:
			*(*uint64)(unsafe.Pointer(target)) = uint64(int64(symAddr) + rAddend)
		case rJumpSlot:
			*(*uint64)(unsafe.Pointer(target)) = uint64(symAddr)
		default:
			return errorf("Open", "", sym.Name, "unsupported reloc type %v at 0x%x", rt, rOffset)
		}
	}
	return nil
}
