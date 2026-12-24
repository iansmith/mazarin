//go:build linux && !mazhost

package mazdl

import (
	"syscall"
	"unsafe"
)

// mprotectSegment flips permissions on a page-aligned region after all
// writes (relocations, init-array) are complete. perms is a mask of
// segPermR/W/X.
func mprotectSegment(base, length uintptr, perms uint8) error {
	var prot int
	if perms&segPermR != 0 {
		prot |= syscall.PROT_READ
	}
	if perms&segPermW != 0 {
		prot |= syscall.PROT_WRITE
	}
	if perms&segPermX != 0 {
		prot |= syscall.PROT_EXEC
	}
	sl := unsafe.Slice((*byte)(unsafe.Pointer(base)), length)
	if err := syscall.Mprotect(sl, prot); err != nil {
		return errorf("Open", "", "", "mprotect(base=0x%x len=%d perms=0x%x): %v", base, length, perms, err)
	}
	return nil
}
