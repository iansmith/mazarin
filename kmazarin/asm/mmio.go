package asm

// The functions declared without a body here are implemented in mmio_arm64.s
// and mmio_amd64.s.

// MmioRead8 reads an 8-bit value from MMIO using volatile memory access
//
//go:nosplit
func MmioRead8(addr uintptr) byte

// MmioRead16 reads a 16-bit value from MMIO using volatile memory access
//
//go:nosplit
func MmioRead16(addr uintptr) uint16

// MmioRead32 reads a 32-bit value from MMIO using volatile memory access
//
//go:nosplit
func MmioRead32(addr uintptr) uint32

// MmioWrite8 writes an 8-bit value to MMIO using volatile memory access
//
//go:nosplit
func MmioWrite8(addr uintptr, val byte)

// MmioWrite32 writes a 32-bit value to MMIO using volatile memory access
//
//go:nosplit
func MmioWrite32(addr uintptr, val uint32)

// MmioRead is an alias for MmioRead32 (for compatibility)
//
//go:nosplit
func MmioRead(addr uintptr) uint32 {
	return MmioRead32(addr)
}

// MmioWrite is an alias for MmioWrite32 (for compatibility)
//
//go:nosplit
func MmioWrite(addr uintptr, val uint32) {
	MmioWrite32(addr, val)
}

// MmioWrite16 writes a 16-bit value to MMIO using volatile memory access
//
//go:nosplit
func MmioWrite16(addr uintptr, val uint16)

// Dsb is a Data Synchronization Barrier: it ensures all memory accesses complete
//
//go:nosplit
func Dsb()

// DmaWmb is a DMA write memory barrier: it ensures stores are visible to DMA devices
// This is equivalent to Linux's dma_wmb() - DMB OSHST on ARM64
//
//go:nosplit
func DmaWmb()

// DmaRmb is a DMA read memory barrier: it ensures device writes are visible to CPU
// This is equivalent to Linux's dma_rmb() - DMB OSH on ARM64
//
//go:nosplit
func DmaRmb()

// CleanDCacheRange cleans (writes back) the data cache for an address range.
// Required before a device reads it by DMA.
//
// Operates on every 64-byte cache line intersecting [start, start+size); the
// range need not be line-aligned. On x86_64 it only fences (MFENCE).
//
//go:nosplit
func CleanDCacheRange(start uintptr, size uintptr)

// InvalidateDCacheRange invalidates (discards) the data cache for an address
// range. Required after a device writes it by DMA.
//
// Operates on every 64-byte cache line intersecting [start, start+size); the
// range need not be line-aligned. On x86_64 it only fences (MFENCE).
//
// CALLER CONTRACT: invalidation discards WHOLE lines, so a range whose start
// or end is not 64-aligned also discards whatever else shares those head/tail
// lines. Any bytes sharing a line with this range must be device-written (or
// dead) — never CPU-written data the CPU still needs, which would silently
// revert to its last written-back value. Keep DMA buffers line-isolated.
//
//go:nosplit
func InvalidateDCacheRange(start uintptr, size uintptr)
