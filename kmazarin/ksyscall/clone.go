//go:build arm64

package ksyscall

import (
	"mazzy/kmazarin/kmem"
	"mazzy/kmazarin/proc"
	"mazzy/kmazarin/usermode"
	"mazzy/shared/linuxabi"
)

// SyscallClone implements the clone(2) syscall for ARM64.
//
// THREAD-flavor clones (CLONE_THREAD set) spawn a new thread via CloneThread,
// running the Go entry function (fn) on the new stack.
//
// PROCESS-flavor clones (CLONE_THREAD clear) implement kernel-emulated vfork (MAZ-127):
// the kernel spawns a transient child-context thread and suspends the parent. The
// transient runs the Go child block (dup3/close/fcntl/chdir/execve); the parent is
// parked in ThreadBlockedKernelWork state, woken by the child's execve with the
// child PID (or an errno on failure/abort).
//
// Go's runtime.clone stores what the child needs below the stack pointer it
// passes:
//
//	stack-8:  mp (m pointer)
//	stack-16: gp (g pointer)
//	stack-24: fn (entry function)
//	stack-32: a magic number the child checks
//
// Note: No //go:nosplit because CloneThread / CloneVforkThread allocate memory for thread nodes.
func SyscallClone(flags, stack, ptid, tls, ctid, _ uint64) int64 {
	// Get the actual return address (instruction after SVC) for both parent and child
	returnAddr := GetSyscallELR()
	spsr := GetSyscallSPSR()
	parentTID := GetCurrentThreadTID()

	// Suppress unused warnings
	_ = ptid
	_ = tls
	_ = ctid

	// PROCESS-flavor clone (CLONE_THREAD clear) — kernel-emulated vfork (MAZ-127)
	if linuxabi.IsProcessClone(flags) {
		// Reserve a child PID at clone time (D3, vfork-faithful)
		reservedPID := ReserveChildPID()
		if reservedPID == 0 {
			return -12 // ENOMEM - PID allocator exhausted
		}

		// Spawn the transient child-context thread and suspend the parent
		transientTID := CloneVforkThread(stack, returnAddr, spsr, parentTID, int16(reservedPID))
		if transientTID < 0 {
			// Failed — release the reserved PID
			ReleaseChildPID(reservedPID)
			return int64(transientTID)
		}

		// Parent is now suspended in ThreadBlockedKernelWork state.
		// The transient thread will run next (via SetSyscallSwitchTarget).
		// The parent's return value (child PID) will be injected by the execve worker.
		// The child (transient) returns with x0=0 (its own TID semantically, but x0=0 for vfork).
		return 0 // Parent returns here on resume; child continues below
	}

	// THREAD-flavor clone (CLONE_THREAD set) — regular thread spawn.
	// The accessors read kernel addresses too, so a program's stack is checked:
	// gp would come back to it in the child's X28.
	if proc.CurrentShepherd() != nil && !usermode.Range(stack-24, 24) {
		return -14 // EFAULT
	}
	mp, ok1 := kmem.ReadUserUint64(uintptr(stack - 8))
	gp, ok2 := kmem.ReadUserUint64(uintptr(stack - 16))
	fn, ok3 := kmem.ReadUserUint64(uintptr(stack - 24))
	if !ok1 || !ok2 || !ok3 {
		return -14 // EFAULT
	}

	// Create the thread using CloneThread from main package
	tid := CloneThread(stack, returnAddr, spsr, mp, gp, fn)

	if tid < 0 {
		return -1 // EAGAIN - no free thread slots
	}

	// Return TID to parent
	// CRITICAL: CloneThread has called SetSyscallSwitchTarget, so after this
	// syscall returns, the assembly will switch to the NEW thread (B).
	// The parent (A) will be saved to ready queue and will return from clone()
	// with this TID when it's eventually scheduled.
	return int64(tid)
}
