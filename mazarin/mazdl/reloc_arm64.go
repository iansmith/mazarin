//go:build arm64

package mazdl

import "debug/elf"

// The relocation types mazdl applies (reloc.go).
type relocType = elf.R_AARCH64

const (
	rRelative = elf.R_AARCH64_RELATIVE
	rGlobDat  = elf.R_AARCH64_GLOB_DAT
	rJumpSlot = elf.R_AARCH64_JUMP_SLOT
	rAbs64    = elf.R_AARCH64_ABS64
)
