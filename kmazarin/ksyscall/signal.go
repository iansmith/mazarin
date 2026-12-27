package ksyscall

import (
	"mazzy/kmazarin/klog"
	"mazzy/kmazarin/kmem"
	"mazzy/kmazarin/proc"
	"mazzy/kmazarin/usermode"
	"runtime"
	"unsafe"
)

// Signal constants matching Linux definitions.
const (
	sigNSIG      = 65 // Linux signal count (1-64 + sentinel)
	sigSEGV      = 11
)

// structWords is the size in words of the largest struct below.
const structWords = 4

// readStruct copies n words from addr. For a program the whole struct must be
// in its own memory. The kernel's Go runtime makes these calls too, with
// kernel addresses, on stacks where only the nosplit way is safe.
//
//go:nosplit
func readStruct(dst *[structWords]uint64, addr, n uint64) bool {
	if proc.CurrentShepherd() != nil {
		return addr != 0 && usermode.Range(addr, n*8) &&
			kmem.CopyFromUser((*[structWords * 8]byte)(unsafe.Pointer(dst))[:], uintptr(addr), int(n*8))
	}
	for i := uint64(0); i < n && i < structWords; i++ {
		v, ok := kmem.ReadUserUint64(uintptr(addr + i*8))
		if !ok {
			return false
		}
		dst[i] = v
	}
	return true
}

// writeStruct is readStruct the other way.
//
//go:nosplit
func writeStruct(addr uint64, src *[structWords]uint64, n uint64) bool {
	if n > structWords {
		return false
	}
	if proc.CurrentShepherd() != nil {
		return addr != 0 && usermode.Range(addr, n*8) &&
			kmem.CopyToUser(uintptr(addr), (*[structWords * 8]byte)(unsafe.Pointer(src))[:n*8])
	}
	for i := uint64(0); i < n; i++ {
		if !kmem.WriteUserUint64(uintptr(addr+i*8), src[i]) {
			return false
		}
	}
	return true
}

// signalAction mirrors main.SignalAction for use in ksyscall.
// Layout matches Go runtime's sigactiont struct.
type signalAction struct {
	Handler  uint64
	Flags    uint64
	Restorer uint64
	Mask     uint64
}

// SyscallRtSigaction records signal handlers installed by the Go runtime.
//
// Linux signature: rt_sigaction(int sig, const struct sigaction *act,
//
//	struct sigaction *oact, size_t sigsetsize)
//
// The Go runtime's sigactiont struct layout (all architectures):
//
//	sa_handler  uintptr   (offset 0)
//	sa_flags    uint64    (offset 8)
//	sa_restorer uintptr   (offset 16)
//	sa_mask     uint64    (offset 24)
//
// Total: 32 bytes
//
//go:nosplit
func SyscallRtSigaction(signum, actPtr, oactPtr, sigsetsize, _, _ uint64) int64 {
	sig := int(signum)
	if sig <= 0 || sig >= sigNSIG {
		return -22 // EINVAL
	}

	// Read the new action before the old one is written: they may be the same
	// memory. Nothing changes if either cannot be used.
	var act, old [structWords]uint64
	if actPtr != 0 && !readStruct(&act, actPtr, 4) {
		return -14 // EFAULT
	}
	if oactPtr != 0 {
		o := GetSignalAction(sig)
		old = [structWords]uint64{o.Handler, o.Flags, o.Restorer, o.Mask}
		if !writeStruct(oactPtr, &old, 4) {
			return -14 // EFAULT
		}
	}
	if actPtr != 0 {
		SetSignalAction(sig, act[0], act[1], act[2], act[3])
	}
	return 0
}

// SyscallSigaltstack manages the alternate signal stack for the current thread.
//
// Linux signature: sigaltstack(const stack_t *ss, stack_t *oss)
//
// stack_t layout:
//
//	ss_sp:    *byte   (offset 0, 8 bytes)
//	ss_flags: int32   (offset 8, 4 bytes)
//	pad:      [4]byte (offset 12)
//	ss_size:  uintptr (offset 16, 8 bytes)
//
//go:nosplit
func SyscallSigaltstack(newPtr, oldPtr, _, _, _, _ uint64) int64 {
	tPtr := GetCurrentThread()
	if tPtr == 0 {
		return 0 // No thread context, ignore
	}

	var ss, old [structWords]uint64
	if newPtr != 0 && !readStruct(&ss, newPtr, 3) {
		return -14 // EFAULT
	}

	// Return current state if oldPtr is non-nil.
	if oldPtr != 0 {
		base, _, size := GetThreadSignalStack(tPtr)
		flags := uint64(0)
		if base == 0 {
			flags = usermode.SSDisable
		} else if InSignalHandler(tPtr) {
			flags = usermode.SSOnStack
		}
		old = [structWords]uint64{base, flags, size}
		if !writeStruct(oldPtr, &old, 3) {
			return -14 // EFAULT
		}
	}
	if newPtr == 0 {
		return 0
	}

	// Install new signal stack.
	sp, flags, size := ss[0], uint32(ss[1]), ss[2]
	if proc.CurrentShepherd() != nil {
		if InSignalHandler(tPtr) {
			return -1 // EPERM: the stack is in use
		}
		min := uint64(usermode.MinStackAMD64)
		if runtime.GOARCH == "arm64" {
			min = usermode.MinStackARM64
		}
		if e := usermode.CheckStack(sp, size, flags, min); e != 0 {
			return e
		}
	}
	if flags&usermode.SSDisable != 0 {
		SetThreadSignalStack(tPtr, 0, 0, 0)
		return 0
	}
	if proc.CurrentShepherd() != nil {
		// Pre-fault the top of the signal stack BEFORE installing it on the
		// thread. BuildSignalFrame writes the signal frame there from nosplit
		// kernel context where the nosplit budget is too tight for
		// demand-paging allocation. A frame is less than two pages, so it is in
		// at most three. If pre-fault fails the stack is bad — return EFAULT
		// here and leave the thread's prior altstack untouched so later signal
		// delivery doesn't try to use the rejected stack.
		l0PA := uintptr(kmem.ReadCurrentL0PA())
		last := (sp + size - 1) &^ 4095
		for i := uint64(0); i < 3 && last-i*4096 >= sp&^4095; i++ {
			if _, ok := kmem.EnsureUserPageMappedWithL0(uintptr(last-i*4096), l0PA); !ok {
				return -14 // EFAULT
			}
		}
	}
	SetThreadSignalStack(tPtr, sp, sp+size, size)
	return 0
}

// SyscallTgkill sends a signal to a specific thread.
// Linux: tgkill(tgid, tid, sig)
//
// For kmazarin: sets a pending signal bit on the target thread.
// The signal is delivered when the thread next goes on in user mode; for the
// calling thread that is before this call returns.
// Validates that tgid matches the target thread's PID (same process).
//
// Security: userspace callers cannot target kernel-reserved TIDs or PIDs.
// Kernel threads (PID 0, TIDs 0..ReservedKernelTIDs-1) can only be
// signaled by the kernel itself.
//
//go:nosplit
func SyscallTgkill(tgid, tid, sig, _, _, _ uint64) int64 {
	signum := int(sig)
	if signum <= 0 || signum >= sigNSIG {
		return -22 // EINVAL
	}

	// Userspace callers must not target kernel-reserved TIDs or PIDs.
	if IsCurrentThreadUserspace() {
		if int32(tid) < ReservedKernelTIDs() {
			return -1 // EPERM — kernel thread
		}
		if tgid == 0 || int16(tgid) < ReservedKernelPIDs() {
			return -1 // EPERM — kernel PID
		}
	}

	// Find the target thread by TID.
	targetThread := ThreadLookupByTID(int32(tid))
	if targetThread == 0 {
		return -3 // ESRCH — no such process/thread
	}

	// Validate tgid matches target thread's PID (cross-shepherd signal rejected)
	if tgid != 0 {
		targetPID := GetThreadPID(targetThread)
		if int16(tgid) != targetPID {
			return -3 // ESRCH — tgid mismatch
		}
	}

	// Set the pending signal bit and wake the thread if blocked.
	SetThreadPendingSignal(targetThread, signum)
	WakeThreadForSignal(targetThread)

	return 0
}

// SyscallRtSigreturn restores thread state from signal frame.
//
// Called when the signal handler returns via the sigreturn trampoline.
// This reads the saved ucontext from the thread's SignalUctxAddr, restores
// all registers back into the thread's Context, clears InSignalHandler,
// and sets SigreturnPending so the exception return path loads the restored
// context instead of the normal exception frame.
//
// The return value is ignored — the thread resumes at the pre-signal PC.
//
// Only programs return from a signal: the kernel's own threads get none. A
// program whose frame cannot be used ends with SIGSEGV, as on Linux.
//
//go:nosplit
func SyscallRtSigreturn(_, _, _, _, _, _ uint64) int64 {
	tPtr := GetCurrentThread()
	if tPtr == 0 || proc.CurrentShepherd() == nil {
		return -22 // EINVAL
	}
	return sigreturnImpl(tPtr)
}

// sigreturnImpl is the non-nosplit body of SyscallRtSigreturn, like
// exitGroupImpl.
//
//go:noinline
func sigreturnImpl(tPtr uintptr) int64 {
	if RestoreFromSignalFrame(tPtr) {
		return 0
	}
	klog.Criticalf("", "[signal] rt_sigreturn with a frame that cannot be used\n")
	return exitGroupImpl(128 + sigSEGV)
}
