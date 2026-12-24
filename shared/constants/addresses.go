// addresses.go - High-Memory Kernel Address Constants
//
// This file contains FIXED constants for high-memory (TTBR1) kernel addressing.
// These values are hardcoded design decisions and QEMU hardware addresses.

package constants

// ============================================================================
// Kernel Virtual Base Address
// ============================================================================
// This is a DESIGN DECISION - the base address where the kernel is mapped
// in high memory (TTBR1 space). This must have bit 63 set (high half).

const (
	// Kernel virtual base - mirrors physical RAM offset in high memory
	// Physical 0x4000_0000 -> Virtual 0xFFFF_FFFF_4000_0000
	KernelVABase = 0xFFFFFFFF40000000
)

// ============================================================================
// Kernel Linear Map
// ============================================================================
// diplomat builds a full linear map of physical RAM (and the low MMIO window)
// into the kernel's high half: any physical address < 4GB is reachable at
// PA + KernelVAOffset. See diplomat/main/kernelvm_arm64.go:createDiplomatLinearMap.
// MMIO device bases below are just fixed points within that same map.

const (
	// KernelVAOffset is the kernel linear-map offset: add it to any physical
	// address < 4GB to get its kernel VA. The buddy allocator caps the pool at
	// the 4GB boundary so PA + KernelVAOffset never wraps.
	KernelVAOffset = 0xFFFFFFFF00000000

	// KernelUartBase is arch-specific — see addresses_{arm64,amd64}.go

	// GIC - physical 0x0800_0000 -> virtual 0xFFFF_FFFF_0800_0000
	KernelGicBase = KernelVAOffset + 0x08000000
)

// ============================================================================
// Kernel Memory Limits (Policy Decisions)
// ============================================================================

const (
	// Maximum size for kmazarin binary (text + rodata + data + bss)
	// Not referenced; nothing enforces it.
	KmazarinBinaryMaxSize = 0x00800000 // 8MB

	// Total memory limit for kmazarin (binary + heap combined).
	// Not referenced; nothing enforces it.
	KmazarinTotalLimit = 512 * 1024 * 1024 // 512MB

	// Kernel memory budget: fixed allocation for kernel region
	KernelMemoryBudget = 64 * 1024 * 1024 // 64MB

	// Minimum RAM required
	MinRAMRequired = 256 * 1024 * 1024 // 256MB

	// Stack sizes. diplomat and the ARM64 exception vectors hard-code copies of
	// these; keep them in step.
	KernelG0StackSize  = 0x8000 // 32KB - g0 stack for normal kernel execution
	KernelExcStackSize = 0x20000 // 128KB - exception stack for handlers

	// Page table allocation for TTBR1
	KernelPageTableSize = 0x00800000 // 8MB (policy)

	// Parameter buffer size
	ParamBufferSize = 128 * 1024 // 128KB
)

// ============================================================================
// High-Memory Stack Addresses
// ============================================================================
// These are VIRTUAL addresses in kernel space (TTBR1)
// The sizes and tops are computed from KernelStacksVirtBase.
// Memory layout: g0 stack immediately followed by exception stack

const (
	// Base address for kernel stacks in high memory.
	KernelStacksVirtBase = 0xFFFFFFFF44100000

	// g0 stack - used for normal kernel execution in EL1t mode (SP_EL0)
	// Range: 0xFFFFFFFF44100000 - 0xFFFFFFFF44108000 (32KB)
	KernelG0StackBottom = KernelStacksVirtBase
	KernelG0StackTop    = KernelG0StackBottom + KernelG0StackSize

	// Exception stack - used for exception handlers in EL1h mode (SP_EL1)
	// Range: 0xFFFFFFFF44108000 - 0xFFFFFFFF44128000 (128KB)
	KernelExcStackBottom = KernelG0StackTop
	KernelExcStackTop    = KernelExcStackBottom + KernelExcStackSize
)

// ============================================================================
// Kernel Text and PT Pool Layout
// ============================================================================
// These are used by kmazarin to compute its own memory layout.

const (
	// KernelTextBase is the high-memory VA where kmazarin code starts.
	// Computed from KernelVAOffset + KmazarinLoadAddr.
	// KmazarinLoadAddr is defined in shared/constants/layout.go.
	KernelTextBase = KernelVAOffset + KmazarinLoadAddr // 0xFFFFFFFF45800000

	// TTBR1 page table region and PT pool sizes (fixed policy decisions)
	KernelTTBR1RegionSize = 0x10000 // 64KB (16 page tables max)
	KernelPTPoolSize      = 0x80000 // 512KB (128 pages)
)

// ============================================================================
// Kernel Heap Virtual Address Space
// ============================================================================
// Demand-paged heap for kmazarin. Go runtime reserves large contiguous VA
// regions for arena metadata. VA space is free - only accessed pages consume
// physical frames.
//
// Heap addresses are arch-specific:
// - ARM64: 0xFFFF000100000000 (TTBR1 space, valid VA)
// - x86_64: 0xFFFF800100000000 (canonical negative half, required for 48-bit paging)
//
// See addresses_arm64.go and addresses_amd64.go for arch-specific values.
// KernelHeapSize is computed from them.
