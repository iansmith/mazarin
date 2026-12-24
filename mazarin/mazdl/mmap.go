//go:build linux || mazhost

package mazdl

import (
	"syscall"
	"unsafe"
)

// reserveAndMap reserves one anonymous read-write VA range for every
// PT_LOAD segment combined and returns its base. The caller copies the
// segment bytes into place and later sets permissions. On Mazarin this
// is a normal userspace mmap: kmazarin's SyscallMmap handles
// MAP_ANONYMOUS by returning a bump-allocated VA span backed by
// demand-paged frames.
func reserveAndMap(totalLen uintptr) (uintptr, error) {
	const prot = syscall.PROT_READ | syscall.PROT_WRITE
	const flags = syscall.MAP_PRIVATE | syscall.MAP_ANON
	p, err := syscall.Mmap(-1, 0, int(totalLen), prot, flags)
	if err != nil {
		return 0, errorf("Open", "", "", "mmap(%d): %v", totalLen, err)
	}
	return uintptr(unsafe.Pointer(&p[0])), nil
}
