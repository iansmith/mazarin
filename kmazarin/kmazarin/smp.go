// Package main provides SMP (Symmetric Multi-Processing) boot support.
//
// This file coordinates the boot sequence for secondary CPUs:
// 1. Check that the platform has a way to wake them
// 2. Allocate per-CPU stacks
// 3. Wake each secondary CPU via the platform-specific mechanism
// 4. Wait for each woken CPU to mark itself online

package main

import (
	"mazzy/kmazarin/ktimer"
	"sync/atomic"
)

// smpBringUpEnabled gates the call to StartSecondaryCPUs in KernelMain.
//
// It is false because a secondary CPU cannot do anything useful yet, and on
// neither architecture can it even be woken:
//
//   - ARM64: PSCI CPU_ON starts the CPU with the MMU off, so it needs a
//     physical entry address and entry code that turns the MMU on before it
//     touches a kernel virtual address. That code is not written; see
//     arm64SecondaryEntryReady in smp_arm64.go.
//   - amd64: Diplomat neither parks the application processors nor publishes
//     a mailbox, so there is nothing to wake; see smp_amd64.go.
//   - Both: a secondary has no Go g or m, no timer and no scheduler loop, so
//     secondaryCPUEntry marks the CPU online and parks it with interrupts
//     masked. Kernel state that is still one-per-machine rather than
//     one-per-CPU is listed in MAZ-142.
//
// Turning this on today changes nothing at boot except the "[SMP]" lines that
// say which of the above stopped it.
const smpBringUpEnabled = false

// secondaryOnlineTimeoutMs is how long StartSecondaryCPUs waits for one woken
// CPU to mark itself online. The entry path is a few dozen instructions, so
// this is generous even under emulation.
const secondaryOnlineTimeoutMs = 100

// Assembly function declarations (per-architecture)
func secondaryCPUEntry()
func getSecondaryCPUEntryAddr() uintptr

// StartSecondaryCPUs wakes all secondary CPUs (1 to cpuCount-1).
// Must be called after:
// - Per-CPU data structures are initialized (InitPerCPU)
// - Memory allocator is ready (for stack allocation)
// - Exception vectors are set up
// - The platform timer is initialized (ktimer.Init), for the online timeout
//
// Returns the number of secondary CPUs that came online.
func StartSecondaryCPUs() int {
	cpuCount := GetCPUCount()
	if cpuCount <= 1 {
		return 0 // Only one CPU, nothing to do
	}

	// Cap at MaxCPUs
	if cpuCount > MaxCPUs {
		cpuCount = MaxCPUs
	}

	// Ask before allocating: with no way to wake a CPU the stacks are wasted.
	if !platformSMPAvailable() {
		print("[SMP] No way to wake secondary CPUs; staying on one CPU\n")
		return 0
	}

	// The stacks must be recorded in perCPUData before any CPU is woken:
	// secondaryCPUEntry reads them and parks for good if they are missing.
	if !AllocSecondaryCPUStacks(cpuCount) {
		print("[SMP] Failed to allocate secondary CPU stacks\n")
		return 0
	}

	// Get the entry point address for secondary CPUs
	entryPoint := getSecondaryCPUEntryAddr()
	print("[SMP] Secondary CPU entry point: ")
	printHex64(uint64(entryPoint))
	print("\n")

	// Wake each secondary CPU
	var woken [MaxCPUs]bool
	for cpuID := uint64(1); cpuID < cpuCount; cpuID++ {
		print("[SMP] Waking CPU ")
		print(uint64String(cpuID))
		print("... ")

		// Wake via platform-specific mechanism
		// context_id = cpuID (passed to entry point)
		result := platformWakeCPU(cpuID, entryPoint, cpuID)

		if result == 0 {
			print("OK\n")
			woken[cpuID] = true
		} else {
			print("FAILED (")
			print(platformWakeErrorString(result))
			print(")\n")
		}
	}

	// Wait for each woken CPU to mark itself online. A CPU whose wake call
	// failed is not waited for.
	timeoutTicks := uint64(ktimer.Frequency()) * secondaryOnlineTimeoutMs / 1000
	secondariesOnline := 0
	for cpuID := uint64(1); cpuID < cpuCount; cpuID++ {
		if !woken[cpuID] {
			continue
		}
		start := ktimer.ReadCounter()
		for atomic.LoadUint32(&perCPUData[cpuID].Online) == 0 &&
			ktimer.ReadCounter()-start < timeoutTicks {
		}
		if atomic.LoadUint32(&perCPUData[cpuID].Online) != 0 {
			secondariesOnline++
		} else {
			print("[SMP] CPU ")
			print(uint64String(cpuID))
			print(" did not come online\n")
		}
	}

	// The count includes CPU 0, which is always online.
	print("[SMP] ")
	print(uint64String(uint64(secondariesOnline + 1)))
	print(" of ")
	print(uint64String(cpuCount))
	print(" CPUs online\n")

	return secondariesOnline
}

// GetOnlineCPUCount returns the number of CPUs currently online.
//
//go:nosplit
func GetOnlineCPUCount() int {
	count := 0
	for i := 0; i < MaxCPUs; i++ {
		if atomic.LoadUint32(&perCPUData[i].Online) != 0 {
			count++
		}
	}
	return count
}

// IsCPUOnline returns true if the specified CPU is online.
//
//go:nosplit
func IsCPUOnline(cpuID uint64) bool {
	if cpuID >= MaxCPUs {
		return false
	}
	return atomic.LoadUint32(&perCPUData[cpuID].Online) != 0
}

// printHex64 outputs a uint64 as a 16-digit hex string (local helper)
//
//go:nosplit
func printHex64(val uint64) {
	const hexChars = "0123456789ABCDEF"
	for i := 15; i >= 0; i-- {
		nibble := (val >> uint(i*4)) & 0xF
		print(string(hexChars[nibble]))
	}
}

// uint64String converts a uint64 to its decimal string representation
func uint64String(n uint64) string {
	if n == 0 {
		return "0"
	}

	var buf [20]byte
	i := 19
	for n > 0 {
		buf[i] = byte('0' + (n % 10))
		n /= 10
		i--
	}

	return string(buf[i+1:])
}
