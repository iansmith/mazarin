
package virtio

import (
	"unsafe"
)

// Helper functions for VirtIO device drivers

// CastToPointer casts a uintptr to a typed pointer
//
//go:nosplit
func CastToPointer[T any](addr uintptr) *T {
	return (*T)(unsafe.Pointer(addr))
}

// PointerToUintptr converts an unsafe.Pointer to uintptr
//
//go:nosplit
func PointerToUintptr(ptr unsafe.Pointer) uintptr {
	return uintptr(ptr)
}

// Bzero4K zeros a memory region
// Note: In kmazarin we can be more flexible with alignment than Cardinal
//
//go:nosplit
func Bzero4K(ptr unsafe.Pointer, size uint32) {
	if size == 0 || ptr == nil {
		return
	}

	// Zero memory byte by byte
	p := (*[1 << 30]byte)(ptr)
	for i := uint32(0); i < size; i++ {
		p[i] = 0
	}
}
