//go:build arm64

package main

import (
	"mazzy/kmazarin/console"
	"mazzy/kmazarin/device"
	"mazzy/shared/constants"
	"unsafe"
)

// unmapCardinal zeroes L1[1] and L1[2] under L0[0] of the boot TTBR0 tables,
// removing any low mapping of 0x40000000-0xBFFFFFFF. The kernel reaches that
// memory through TTBR1. L1[0] is left alone. The name dates from the Cardinal
// bootloader, which diplomat replaced.
//
// SAFETY: This MUST be called only after:
//   - We're executing from Kmazarin (high memory)
//   - All RuntimeConfig data has been copied
//   - Early devices are initialized
//   - Nothing still uses the low mapping
//
//go:nosplit
func unmapCardinal() {
	// KernelVAOffset is a constant - no need to read from RuntimeConfig
	vaOffset := uint64(constants.KernelVAOffset)

	// Read TTBR0_EL1 to get L0 page table physical address
	ttbr0Phys := readTTBR0()

	// Convert to high-memory virtual address (page tables mapped via TTBR1)
	l0VA := uintptr(ttbr0Phys + vaOffset)

	// Read L0[0] to get L1 table address
	l0Table := (*[512]uint64)(unsafe.Pointer(l0VA))
	l0Entry0 := l0Table[0]

	// Check if L0[0] is valid and points to a table
	if (l0Entry0 & 0x3) != 0x3 {
		KernelPanic("unmapCardinal: L0[0] is not a valid table descriptor")
	}

	// Extract L1 table physical address (bits 47:12)
	l1Phys := l0Entry0 & 0x0000FFFFFFFFF000
	l1VA := uintptr(l1Phys + vaOffset)

	// Zero L1 entries 1-2 (covers 0x40000000 - 0xBFFFFFFF); L1[0] stays.
	l1Table := (*[512]uint64)(unsafe.Pointer(l1VA))
	for i := 1; i < 3; i++ { // Start from 1, not 0!
		l1Table[i] = 0
	}

	// Memory barriers and TLB invalidation
	// Sequence: dsb → invalidate → dsb → isb (ensures TLB invalidation completes)
	dsb()
	invalidateTLB()
	dsb()
	isb()
}

// EarlyInit initializes the early console and thread management.
// Called from init() before the Go runtime is fully initialized.
//
// Boot sequence:
// 1. Set up MMIOUartConsole at GetUartBase() (allows debug output)
// 2. Initialize thread management
// 3. Later, main() will run device discovery and wire up interrupts
func EarlyInit() {
	// Set up early console using direct MMIO writes
	// This allows debug output before device discovery and interrupt setup
	uartBase := GetUartBase()
	earlyConsole := console.NewMMIOUartConsole(uartBase)
	console.Set(earlyConsole)

	// Initialize thread management system
	InitThreads()

	// Register all device drivers (no hardware access yet)
	device.RegisterAllDrivers()
}
