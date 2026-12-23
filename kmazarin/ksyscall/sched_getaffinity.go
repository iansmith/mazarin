
package ksyscall

import (
	"mazzy/kmazarin/klog"
	"mazzy/kmazarin/kmem"

	_ "unsafe" // for go:linkname
)

// getCPUCount returns the number of CPUs that are online
//
//go:linkname getCPUCount main.GetOnlineCPUCount
func getCPUCount() uint64

// SyscallSchedGetaffinity implements the sched_getaffinity(2) syscall
// The Go runtime uses this to detect available CPUs
// Reports the CPUs that are online, which is CPU 0 alone until secondary
// CPUs are brought up
//
//go:nosplit
func SyscallSchedGetaffinity(pid, cpusetsize, mask, _, _, _ uint64) int64 {
	if cpusetsize < 8 {
		return -22 // EINVAL
	}

	// Validate user buffer address - reject NULL and kernel addresses
	if !isValidUserAddr(mask) {
		klog.Errf("[sched_getaffinity] EFAULT: invalid mask addr\n")
		return -14 // EFAULT
	}

	// Get actual CPU count and build affinity mask
	// For N CPUs, set bits 0 through N-1
	cpuCount := getCPUCount()
	if cpuCount == 0 {
		cpuCount = 1 // Fallback to 1 CPU
	}
	if cpuCount > 64 {
		cpuCount = 64 // Max 64 CPUs in a uint64 mask
	}

	// Build mask: for 4 CPUs, mask = 0xF (bits 0-3 set)
	var affinityMask uint64
	if cpuCount == 64 {
		affinityMask = ^uint64(0) // All bits set
	} else {
		affinityMask = (uint64(1) << cpuCount) - 1
	}

	if !kmem.WriteUserUint64(uintptr(mask), affinityMask) {
		klog.Errf("[sched_getaffinity] EFAULT: write failed\n")
		return -14 // EFAULT
	}

	return 8 // Return size of mask in bytes
}
