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

// smpBringUpEnabled gates the call to StartSecondaryCPUs in simpleMain.
//
// It is false because neither architecture can wake a secondary CPU yet
// (arm64SecondaryEntryReady in smp_arm64.go and platformSMPAvailable in
// smp_amd64.go say why), and a woken CPU would only mark itself online and
// park: it has no Go g or m, no timer and no scheduler loop. Kernel state
// that is still one per machine rather than one per CPU is listed in MAZ-142.
const smpBringUpEnabled = false

// secondaryOnlineTimeoutMs is how long StartSecondaryCPUs waits, after the
// last wake call, for the woken CPUs to mark themselves online. The entry
// path is a few dozen instructions, so this is generous even under emulation.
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
	// The platform prints its own reason.
	if !platformSMPAvailable() {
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

	// The CPUs were all woken above and start in parallel, so they share one
	// deadline. A CPU whose wake call failed is not waited for.
	timeoutTicks := uint64(ktimer.Frequency()) * secondaryOnlineTimeoutMs / 1000
	start := ktimer.ReadCounter()
	for cpuID := uint64(1); cpuID < cpuCount; cpuID++ {
		if !woken[cpuID] {
			continue
		}
		for !IsCPUOnline(cpuID) && ktimer.ReadCounter()-start < timeoutTicks {
		}
		if !IsCPUOnline(cpuID) {
			print("[SMP] CPU ")
			print(uint64String(cpuID))
			print(" did not come online\n")
		}
	}

	// Count from the Online flags, not from this call's wakes, so a CPU that
	// was already running is counted. CPU 0 is always online.
	online := GetOnlineCPUCount()
	print("[SMP] ")
	print(uint64String(online))
	print(" of ")
	print(uint64String(cpuCount))
	print(" CPUs online\n")

	return int(online) - 1
}

// GetOnlineCPUCount returns the number of CPUs currently online. The affinity
// syscalls report this to userspace (linkname from ksyscall), not the count
// the firmware gave, so a Go runtime sizes itself for CPUs that exist to run
// it.
//
//go:nosplit
func GetOnlineCPUCount() uint64 {
	count := uint64(0)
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
