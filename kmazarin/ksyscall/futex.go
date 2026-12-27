package ksyscall

import (
	"mazzy/kmazarin/kirq"
	"mazzy/kmazarin/kmem"
	"sync/atomic"
)

// Futex call statistics for debugging fairness
var (
	FutexWaitBlocked  uint64 // Calls that blocked thread (switched to another)
	FutexWakeCalls    uint64 // Total FUTEX_WAKE calls
	TotalSVCCount     uint64 // All SVCs from all threads
	GCCountBySID            [16]uint64 // Per-shepherd GC cycle counter (indexed by PID)
	YieldCallCount     uint64     // Total sched_yield calls (all threads)
	YieldSwitchCount   uint64     // Yields that actually found a thread to switch to
	SVCCountBySID      [32]uint64 // Per-SID SVC counter for diagnostics
	// Per-SysID counters for all shepherds (not SID 0).
	SysIDCounts    [NumSyscallIDs]uint64 // indexed by SysID
	SysIDDelegated [NumSyscallIDs]uint64 // delegated calls by SysID
)

// TODO(ABI0): This file uses the tail-call stub workaround for SyscallFutex.
// We should investigate why the compiler-generated ABI0 wrapper doesn't work
// correctly when called via function pointer from the dispatch table, and fix
// our code to be compatible with it. See abi_stubs_arm64.s for details.

// Futex operations
const (
	FutexWait = 0
	FutexWake = 1
)

// syscallFutexInternal implements the futex(2) syscall
// Properly blocks threads on FUTEX_WAIT and wakes them on FUTEX_WAKE
//
//go:nosplit
//go:noinline
func syscallFutexInternal(uaddr, op, val, timeout, uaddr2, val3 uint64) int64 {
	// Reject NULL but allow kernel addresses. The Go runtime running in
	// kmazarin calls futex with kernel addresses for its own mutexes.
	// isValidUserAddr would reject these when CurrentShepherd() is non-nil
	// (Go scheduler can run kernel goroutines on a shepherd M). WAKE uses the
	// address only as a lookup key. WAIT reads it with kmem.ReadUserUint32,
	// which refuses the low addresses of the x86_64 kernel to a program.
	if uaddr == 0 {
		return -14 // EFAULT
	}

	// Mask off the private flag
	opMasked := int32(op) & 0x7F

	switch opMasked {
	case FutexWait:
		// FUTEX_WAIT: Block until value changes or we're woken
		// Check if value matches expected (spurious wakeup check)
		// Read through the kernel linear map after a page-table walk.
		// Aligned 32-bit reads are atomic on all supported architectures.
		currentVal, ok := kmem.ReadUserUint32(uintptr(uaddr))
		if !ok {
			return -14 // EFAULT
		}

		if currentVal != uint32(val) {
			return -11 // -EAGAIN: value already changed
		}

		// A deadline only if the caller provided an explicit timeout.
		// Untimed futex_wait blocks until futex_wake — no implicit deadline.
		// ThreadBlockFutex arms it, in the same critical section that marks
		// the thread blocked: armed here, it could expire and be thrown away
		// before the thread was blocked (MAZ-279).
		var deadline uint64
		if timeout != 0 {
			ts, ok := kmem.ReadUserInt64Pair(uintptr(timeout))
			if !ok {
				return -14 // EFAULT
			}
			frequency := uint64(kirq.GetTimerFrequency())
			var ticks uint64
			seconds := ts[0]
			nanoseconds := ts[1]
			if seconds > 0 {
				ticks = uint64(seconds) * frequency
			}
			if nanoseconds > 0 {
				ticks += (uint64(nanoseconds) * frequency) / 1000000000
			}
			if ticks == 0 {
				ticks = 1
			}
			deadline = kirq.ReadCounterValue() + ticks
		}

		// Block current thread and context-switch to another.
		// ThreadBlockFutex re-checks the value under lock to prevent missed
		// wakeup race. If the value still matches, the thread is unconditionally
		// marked ThreadBlockedFutex. If no thread is ready, ThreadBlockFutex
		// waits for an interrupt in place until one is, or until this thread
		// is itself woken.
		nextThread, blocked := ThreadBlockFutex(uaddr, uint32(val), deadline)

		if blocked {
			atomic.AddUint64(&FutexWaitBlocked, 1)
			if nextThread != 0 {
				// Context switch to the next thread; this one resumes
				// here, with 0, when it is woken.
				SetSyscallSwitchTarget(nextThread)
			}
			// nextThread == 0: woken before any other thread was ready.
			return 0
		}

		// Value changed before we could block — retry the CAS.
		return -11 // -EAGAIN

	case FutexWake:
		atomic.AddUint64(&FutexWakeCalls, 1)
		// FUTEX_WAKE: Wake up to 'val' threads waiting on this address.
		// Use ThreadWakeFutexWithSwitch to get the first woken thread's
		// context pointer — then immediately context-switch to it via
		// SetSyscallSwitchTarget. This matches Linux's behavior where
		// futex_wake → wake_up_process → try_to_wake_up preempts the
		// caller in favor of the woken thread.
		woken, ctxPtr := ThreadWakeFutexWithSwitch(uaddr, int32(val))
		if ctxPtr != 0 {
			SetSyscallSwitchTarget(ctxPtr)
		}
		return int64(woken)

	default:
		// Unknown futex operation
		return -38 // ENOSYS
	}
}
