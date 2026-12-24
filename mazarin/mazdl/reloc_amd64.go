//go:build linux && amd64

package mazdl

import "debug/elf"

// The relocation types mazdl applies (reloc.go).
type relocType = elf.R_X86_64

const (
	rRelative = elf.R_X86_64_RELATIVE
	rGlobDat  = elf.R_X86_64_GLOB_DAT
	rJumpSlot = elf.R_X86_64_JMP_SLOT
	rAbs64    = elf.R_X86_64_64
)
