// Package kmem provides memory management for the kmazarin kernel.
// This includes physical frame allocation for heap pages and page table management.
package kmem

import (
	_ "unsafe" // for go:linkname
)

// Page size (4KB)
const PageSize = 0x1000

// KmazarinTotalLimit is the 64MB limit for kmazarin kernel memory.
// This includes: static regions (code/data/bss) + TTBR1 region + PT pool + heap frames.
const KmazarinTotalLimit = 64 * 1024 * 1024 // 64 MB

// Frame pool boundaries are retrieved from runtime configuration (auxv).
// NO hardcoded addresses - everything comes from Cardinal at runtime.
//
// NOTE: The frame allocator now uses the unified page pool (unified_pool.go).
// The old separate kernel/user pools are deprecated.

// Auxv-backed config values, set by archauxv() during runtime init.
// These replace the old getStartupConfigValue() which read from StartupParams.

//go:linkname kmazarinTTBR1L0Phys runtime.kmazarinTTBR1L0Phys
var kmazarinTTBR1L0Phys uintptr

//go:linkname kmazarinTTBR0L0Phys runtime.kmazarinTTBR0L0Phys
var kmazarinTTBR0L0Phys uintptr

//go:linkname kmazarinFramePoolStart runtime.kmazarinFramePoolStart
var kmazarinFramePoolStart uintptr

//go:linkname kmazarinFramePoolEnd runtime.kmazarinFramePoolEnd
var kmazarinFramePoolEnd uintptr

//go:linkname kmazarinUnifiedPoolStart runtime.kmazarinUnifiedPoolStart
var kmazarinUnifiedPoolStart uintptr

//go:linkname kmazarinUnifiedPoolEnd runtime.kmazarinUnifiedPoolEnd
var kmazarinUnifiedPoolEnd uintptr

//go:linkname kmazarinKmazarinSize runtime.kmazarinKmazarinSize
var kmazarinKmazarinSize uintptr

// AllocKernelFrame allocates a single physical frame from the unified pool.
// Returns the physical address of the frame, or 0 if the pool is exhausted.
// The frame is NOT zeroed - caller should use Bzero4K after mapping if needed.
// Thread-safe via the unified pool's spinlock.
//
// For userspace allocations, use AllocUserFrame() instead.
//
//go:nosplit
func AllocKernelFrame() uintptr {
	return AllocPage(PageKernelHeap, 0)
}

// ZeroFrame zeros the physical frame at physAddr through the kernel's linear map.
//
//go:nosplit
func ZeroFrame(physAddr uintptr) {
	Bzero4K(MapPAToKernelScratch(physAddr))
}

// GetFrameStats returns the current frame allocator statistics.
// Returns kernel heap pages as "allocated" for backwards compatibility.
//
//go:nosplit
func GetFrameStats() (allocated, remaining uint64) {
	stats := GetPoolStats()
	allocated = stats.KernelHeapPages
	remaining = stats.RemainingPages
	return
}

// =============================================================================
// Userspace Frame Allocator
// =============================================================================
//
// Userspace pages are now allocated from the unified pool (unified_pool.go).
// The accounting tracks user vs kernel allocations separately.

// AllocUserFrame allocates a single physical frame from the unified pool.
// Returns the physical address of the frame, or 0 if the pool is exhausted.
// The frame is NOT zeroed - caller should zero it if needed.
// Thread-safe via the unified pool's spinlock.
//
//go:nosplit
func AllocUserFrame() uintptr {
	return AllocPage(PageUserHeap, pfContextShepherdID)
}

// FreeUserFrame returns a single physical frame back to the unified pool.
// Symmetric inverse of AllocUserFrame — used by the allocate-then-map
// sites to release a freshly-allocated frame when mapping fails before
// the frame is reachable from any page table.
// Thread-safe via the unified pool's spinlock.
//
//go:nosplit
func FreeUserFrame(pa uintptr) {
	BuddyFreeTyped(pa, 0, PageUserHeap)
}
