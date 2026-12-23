//go:build arm64

// ARM64 SMP support using PSCI (Power State Coordination Interface).
//
// PSCI is the ARM standard for power management across cores. The calls in
// psci_arm64.s use the HVC conduit, which is what QEMU's virt machine offers
// when the guest runs at EL1. A platform whose PSCI conduit is SMC (QEMU with
// virtualization=on, most real boards) needs SMC here instead; the conduit is
// not read from the device tree or ACPI.

package main

import "sync/atomic"

// PSCI error codes
const (
	PsciSuccess       = 0
	PsciNotSupported  = -1
	PsciInvalidParams = -2
	PsciDenied        = -3
	PsciAlreadyOn     = -4
	PsciOnPending     = -5
	PsciInternalError = -6
)

// PSCI affinity info return values
const (
	PsciAffinityOn        = 0
	PsciAffinityOff       = 1
	PsciAffinityOnPending = 2
)

// arm64SecondaryEntryReady says whether a CPU that PSCI has just turned on can
// run secondaryCPUEntry. It cannot, so platformSMPAvailable refuses before
// any PSCI call is made.
//
// PSCI CPU_ON starts the target CPU at the given address with the MMU off, so
// that address is used as a physical address. getSecondaryCPUEntryAddr returns
// the kernel's link address, which is a high virtual address and is not where
// the code sits in physical memory (Diplomat maps the kernel image at its link
// address separately from the linear map). The CPU would take a fault on its
// first instruction fetch, with no vectors installed.
//
// What is missing is a trampoline that is entered at a physical address and,
// using only PC-relative code, loads the same TTBR1_EL1, TCR_EL1 and MAIR_EL1
// as CPU 0, installs an identity mapping of itself in TTBR0_EL1, sets
// SCTLR_EL1.M, and then branches to secondaryCPUEntry at its link address.
// Set this to true when that exists and WakeCPU passes its physical address.
const arm64SecondaryEntryReady = false

// Track which CPUs have been started
var cpuStarted [MaxCPUs]uint32

// Assembly functions implemented in psci_arm64.s
func psciCpuOnAsm(targetMpidr, entryPoint, contextId uint64) int64
func psciVersionAsm() int64
func psciAffinityInfoAsm(targetAffinity uint64, lowestLevel uint64) int64

// GetPsciVersion returns the PSCI version as (major, minor).
// Returns (0, 0) if PSCI is not supported.
//
//go:nosplit
func GetPsciVersion() (major, minor uint16) {
	result := psciVersionAsm()
	if result < 0 {
		return 0, 0
	}
	major = uint16((result >> 16) & 0xFFFF)
	minor = uint16(result & 0xFFFF)
	return
}

// WakeCPU wakes a secondary CPU using PSCI CPU_ON.
//
// Parameters:
//   - cpuID: The CPU ID to wake (1 to MaxCPUs-1, CPU 0 is already running)
//   - entryPoint: The address where the CPU should start executing. PSCI
//     treats it as physical; see arm64SecondaryEntryReady.
//   - contextId: Value passed to the entry point in X0. secondaryCPUEntry
//     ignores it and reads its CPU ID from MPIDR_EL1.
//
// Returns:
//   - 0 on success
//   - negative PSCI error code on failure
//
//go:nosplit
func WakeCPU(cpuID uint64, entryPoint uintptr, contextId uint64) int64 {
	if cpuID == 0 {
		return PsciInvalidParams // Can't wake CPU 0, it's already running
	}
	if cpuID >= MaxCPUs {
		return PsciInvalidParams
	}

	// Check if already started
	if atomic.LoadUint32(&cpuStarted[cpuID]) != 0 {
		return PsciAlreadyOn
	}

	// Construct MPIDR for the target CPU.
	// This assumes CPU n has MPIDR Aff0 = n and Aff1..Aff3 = 0, which holds
	// on QEMU virt with GICv2 (at most 8 CPUs, fewer than MaxCPUs). Real
	// hardware and GICv3 machines use the upper affinity fields, so the
	// MPIDR values would have to come from the device tree or ACPI MADT.
	targetMpidr := cpuID

	result := psciCpuOnAsm(targetMpidr, uint64(entryPoint), contextId)
	if result == PsciSuccess {
		atomic.StoreUint32(&cpuStarted[cpuID], 1)
	}
	return result
}

// GetCPUPowerState returns the power state of a CPU.
//
// Returns:
//   - PsciAffinityOn (0) if CPU is on
//   - PsciAffinityOff (1) if CPU is off
//   - PsciAffinityOnPending (2) if CPU is powering on
//   - negative error code on failure
//
//go:nosplit
func GetCPUPowerState(cpuID uint64) int64 {
	if cpuID >= MaxCPUs {
		return PsciInvalidParams
	}
	// MPIDR for target CPU (Aff0 = cpuID)
	targetMpidr := cpuID
	return psciAffinityInfoAsm(targetMpidr, 0) // Level 0 = Aff0
}

// PsciErrorString returns a human-readable error string for PSCI error codes.
func PsciErrorString(code int64) string {
	switch code {
	case PsciSuccess:
		return "success"
	case PsciNotSupported:
		return "not supported"
	case PsciInvalidParams:
		return "invalid parameters"
	case PsciDenied:
		return "denied"
	case PsciAlreadyOn:
		return "already on"
	case PsciOnPending:
		return "on pending"
	case PsciInternalError:
		return "internal error"
	default:
		return "unknown error"
	}
}

// ============================================================================
// Platform SMP interface implementation for ARM64
// ============================================================================

// platformSMPAvailable returns true if the platform can wake secondary CPUs.
// On ARM64 that needs an entry point a freshly started CPU can run, and PSCI.
//
//go:nosplit
func platformSMPAvailable() bool {
	if !arm64SecondaryEntryReady {
		print("[SMP] ARM64: no MMU-on entry trampoline for secondary CPUs\n")
		return false
	}
	major, minor := GetPsciVersion()
	if major == 0 && minor == 0 {
		return false
	}
	print("[SMP] PSCI version: ")
	print(uint64String(uint64(major)))
	print(".")
	print(uint64String(uint64(minor)))
	print("\n")
	return true
}

// platformWakeCPU wakes a secondary CPU using the platform-specific mechanism.
// On ARM64, this uses PSCI CPU_ON.
// Returns 0 on success, non-zero error code on failure.
//
//go:nosplit
func platformWakeCPU(cpuID uint64, entryPoint uintptr, contextID uint64) int64 {
	return WakeCPU(cpuID, entryPoint, contextID)
}

// platformWakeErrorString returns a human-readable string for a wake error code.
func platformWakeErrorString(code int64) string {
	return PsciErrorString(code)
}
