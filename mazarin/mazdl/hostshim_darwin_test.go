//go:build darwin

package mazdl

import (
	"syscall"
	"unsafe"
)

// The package has no memory layer for darwin: a Mazarin plugin cannot
// run there. The host tests only bind plugins (map, relocate, check)
// and never run them, so an anonymous read-write mapping is enough.

func reserveAndMap(totalLen uintptr) (uintptr, error) {
	p, err := syscall.Mmap(-1, 0, int(totalLen), syscall.PROT_READ|syscall.PROT_WRITE, syscall.MAP_PRIVATE|syscall.MAP_ANON)
	if err != nil {
		return 0, errorf("Open", "", "", "mmap(%d): %v", totalLen, err)
	}
	return uintptr(unsafe.Pointer(&p[0])), nil
}

// mprotectSegment does nothing: the tests read the bound image back and
// darwin refuses to make an ordinary anonymous mapping executable.
func mprotectSegment(base, length uintptr, perms uint8) error { return nil }

const (
	segPermR uint8 = 1 << 0
	segPermW uint8 = 1 << 1
	segPermX uint8 = 1 << 2
)
