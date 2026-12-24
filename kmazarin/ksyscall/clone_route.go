package ksyscall

// isInKernelClone reports whether sysID is clone(2), which is always handled
// in-kernel and never delegated to the shepherd, whatever its flags.
//
//   - THREAD clones (CLONE_THREAD set) spawn a new thread.
//   - PROCESS clones (CLONE_THREAD clear) on arm64 are kernel-emulated vfork
//     (MAZ-127): a transient child-context thread runs while the parent is
//     suspended until the child's execve. The amd64 SyscallClone returns
//     ENOSYS for them.
//
// Before MAZ-127, process clones were delegated to the linux shepherd's buffering-
// window path (MAZ-118), but that path parked the clone caller and withheld the
// reply until execve flushed — incompatible with rawVforkSyscall, which returns
// twice from a single SVC (child gets x0=0, parent gets childPID). The vfork model
// requires the clone SVC to return immediately: child at PC (x0=0), parent suspended.
//
//go:nosplit
func isInKernelClone(sysID SysID, flags uint64) bool {
	return sysID == SysIDClone // Both thread-flavor and process-flavor: handle in-kernel
}
