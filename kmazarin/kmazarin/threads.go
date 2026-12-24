package main

import (
	"fmt"
	"mazzy/kmazarin/asm"
	"mazzy/kmazarin/ds"
	"mazzy/kmazarin/kirq"
	"mazzy/kmazarin/klog"
	"mazzy/kmazarin/kmem"
	"mazzy/kmazarin/kmem/mapfail"
	"mazzy/kmazarin/ksyscall"
	"mazzy/kmazarin/ktime"
	"mazzy/kmazarin/proc"
	"mazzy/kmazarin/serial"
	"mazzy/kmazarin/util"
	"mazzy/kmazarin/vfork"
	"mazzy/shared/constants"
	"mazzy/shared/ipc"
	"sync/atomic"
	"unsafe"
)

// Syscall return codes for assembly
const (
	SyscallReturnNormal = 0 // Return normally with value in x0
	SyscallReturnSwitch = 1 // Context switch to thread in x1
	SyscallReturnBlock  = 2 // Block current thread, switch to thread in x1
)

// ============================================================================
// SMP Debug Output - Shows per-CPU scheduling activity
// ============================================================================
//
// Output format (compact to minimize nosplit stack usage):
//   R<cpu><tid><pid>  - Thread TID runs on CPU with shepherd PID
//   S<cpu><tid><from> - CPU stole TID from CPU <from>
//   I<cpu><irq>       - CPU received IRQ number
//
// Example output:
//   R0 08 01  - CPU 0 running thread 0x08, shepherd 0x01
//   S1 0A 0   - CPU 1 stole thread 0x0A from CPU 0
//   I0 001B   - CPU 0 received IRQ 0x1B

// SMPDebugEnabled controls verbose SMP debug output.
// Set to true to see per-CPU scheduling, work stealing, and IRQ handling.
const SMPDebugEnabled = false

// smpDebugPrintRun prints "R<cpu> <tid> <pid>" when a thread starts running.
func smpDebugPrintRun(cpuID uint64, tid ThreadId, pid ShepherdId) {
	if !SMPDebugEnabled {
		return
	}
	klog.Logf("R%d %02x %02x\n", cpuID, uint8(tid), uint8(pid))
}

// smpDebugPrintSteal prints "S<cpu> <tid> <from>" when work is stolen.
func smpDebugPrintSteal(thisCPU uint64, tid ThreadId, victimCPU uint64) {
	if !SMPDebugEnabled {
		return
	}
	klog.Logf("S%d %02x %d\n", thisCPU, uint8(tid), victimCPU)
}

// smpDebugPrintIRQ prints "I<cpu> <irq>" when an IRQ fires.
func smpDebugPrintIRQ(cpuID uint64, irqNum uint32) {
	if !SMPDebugEnabled {
		return
	}
	klog.Logf("I%d %04x\n", cpuID, irqNum)
}

// Timer frequency (set from timer init)
var timerFrequencyHz uint64 = 62500000 // Default 62.5 MHz for QEMU

// kmazarinG0Addr holds kmazarin's g0 address, set at startup.
// The exception handler uses this to switch to a valid kmazarin g
// when handling syscalls from userspace (which has a different g).
var kmazarinG0Addr uint64

// irqSavedSPSR is used by the ARM64 IRQ handler to pass the SPSR value
// from early in the handler to right before ERET. Writing SPSR_EL1 as late
// as possible minimizes the window for QEMU TCG translation artifacts.
var irqSavedSPSR uint64

// kmazarinFSBase holds kmazarin's FS_BASE MSR value (kernel TLS base, x86_64 only).
// Set during InitThreads. Exception handlers WRMSR to this value before writing
// to the TLS slot, so the write targets mapped kernel memory instead of potentially
// unmapped user memory. Without this, a page fault from userspace with FS_BASE
// pointing to a demand-paged TLS page causes a nested #PF → #DF → triple fault.
var kmazarinFSBase uint64

// savedExcFSBase holds the FS_BASE value saved at exception entry (x86_64 only).
// Used by exception_return to restore the original FS_BASE after handling.
// Safe as a global because interrupts are disabled during exception handling.
var savedExcFSBase uint64

// timerDiagCount is incremented by the assembly timer handler on each timer
// interrupt (before any Go code runs). Used to diagnose timer hangs.
var timerDiagCount uint64

// topHalfTimeUpdateHook is called from ProcessDeadlinesTopHalf via function
// pointer (indirect call) so the nosplit checker doesn't trace the
// TopHalfTickTimeUpdate → dirtyPropagate chain against ExceptionVectorTable's
// budget. Set by SetupTopHalfTimeUpdate after kernel attrs are published.
var topHalfTimeUpdateHook func()

// topHalfTimeUpdateAndFlush updates time attributes and wakes any
// threads blocked on WaitDirty. Must be called with schedulerLock held.
//
//go:nosplit
//go:noinline
func topHalfTimeUpdateAndFlush() {
	ksyscall.TopHalfTickTimeUpdate()
	ksyscall.FlushPendingDirtyWakesSchedLockHeld()
}

// SetupTopHalfTimeUpdate installs the time update hook for the timer top-half.
// Called from main after StartKernelAttrUpdaters.
func SetupTopHalfTimeUpdate() {
	topHalfTimeUpdateHook = topHalfTimeUpdateAndFlush
}

// topHalfGCWakeHook is called from ProcessDeadlinesTopHalf via indirect
// function pointer to wake sleeping kernel threads when GC needs STW.
// Uses the same nosplit-budget pattern as topHalfTimeUpdateHook.
// Set by InitTopHalfGCWake after thread system is initialized.
var topHalfGCWakeHook func()

// topHalfGCWakeImpl wakes all sleeping kernel threads (TIDs 0-7) when
// the Go runtime's GC is waiting to stop the world. sysmon sleeps for
// 10s to minimize SVC overhead; this tick-driven wake bounds GC STW
// latency to 4ms (one tick period). Must be called with schedulerLock held.
//
//go:nosplit
//go:noinline
func topHalfGCWakeImpl() {
	if !kmazarinGCWaiting() {
		return
	}
	for i := 0; i < ReservedKernelThreads; i++ {
		t := threadList.ReservedGet(i)
		if t != nil && t.State == ThreadSleeping {
			// Through the handshake, not straight to Ready: this runs in
			// the timer interrupt, and the interrupted thread can be the
			// sleeper itself, marked Sleeping and waiting in
			// waitForNextOrOwnWakeSchedLockHeld, which looks for a parked
			// wake and would not notice a bare state change.
			sleepingQueue.Pluck(t.TID)
			wakeOrPark(t, WakeKindNoMutate) // MAZ-204
		}
	}
}

// deliverSignalHook calls DeliverPendingSignal via an indirect function
// pointer so the nosplit checker cannot trace through the call. This breaks
// the ExceptionVectorTable → checkThreadPreemptionImpl → DeliverPendingSignal
// → BuildSignalFrame → ZeroUserMemoryWithL0 → WalkUserPTLean chain that
// otherwise exceeds the 792-byte nosplit stack limit by 8 bytes.
var deliverSignalHook func(t *Thread)

// tryPickupWorkHook calls tryPickupWorkIdleCPU via an indirect function
// pointer to break the nosplit chain through findReadyThreadWithStealing →
// stealWorkFromOtherCPUs → StaticQueue.PopBack → panicIndex.
var tryPickupWorkHook func(sf *SchedulerFunc) uint64

// InitTopHalfGCWake installs the GC wake hook for the timer top-half.
// Called from InitThreads after the thread system is ready.
func InitTopHalfGCWake() {
	topHalfGCWakeHook = topHalfGCWakeImpl
	deliverSignalHook = DeliverPendingSignal
	tryPickupWorkHook = tryPickupWorkIdleCPU
	buddyFreeHook = kmem.BuddyFreeTyped
}

// timerCtxSwitchCount counts timer interrupts that resulted in a context switch.
var timerCtxSwitchCount uint64

// timerNoSwitchCount counts timer interrupts where no switch happened.
var timerNoSwitchCount uint64

// timerHandlerDoneCount counts timer interrupts where TimerIRQHandler completed
// (rearm happened). If this trails timerDiagCount, the Go handler is hanging.
var timerHandlerDoneCount uint64

// scanTimerCount is incremented by ProcessDeadlinesTopHalf on every timer IRQ.
// ProcessDeadlinesTopHalf is called from the timer top-half on both
// architectures (exceptions_arm64.s, exceptions_amd64.s — grep for the CALL;
// line numbers drift). kirq.TimerIRQCount is only incremented by
// kirq.TimerIRQHandlerAsm which is NOT called on x86_64, so this counter is
// arch-universal.
var scanTimerCount uint64

// scanLastTick records the scanTimerCount value at the last A/D bit scan.
var scanLastTick uint64

// adScanEnabled gates the periodic A/D-bit sweep in KernelIdleLoop. Set once
// from kernel config (ad_scan_enabled, default false — MAZ-171) in simpleMain
// before the idle loop starts; read-only after that.
var adScanEnabled bool

// syscallDiagCount counts total syscalls from user threads.
var syscallDiagCount uint64

// excStackTopForSyscall is the kernel exception stack top address — BOOT
// WINDOW ONLY. It is NOT the live syscall-entry stack top: after
// copyGDTToOwnedBuffer splits the stack and arms the rotations, the live top
// is the rotating TSS.RSP0 cursor (tssBuffer bytes 4-11 — see the RSP0
// ROTATION banner in exceptions_amd64.s). syscallEntry reads this var only
// while rsp0Floor == 0 (SYSCALL lands before the split is published);
// afterwards its sole role is having fed copyGDTToOwnedBuffer's split
// arithmetic. Do not read it as "the" syscall stack top — a fixed top is
// exactly the parked-chain trample MAZ-136's RSP0 rotation exists to fix.
var excStackTopForSyscall uint64

// excStackBottom / excStackTop bound the whole exception stack (both halves
// of the RSP0/IST1 split). Read by syscallEntry (exceptions_amd64.s): a
// ring-0 SYSCALL issued from a handler chain already resident on the
// exception stack must nest at the current SP — resetting to
// excStackTopForSyscall tramples the suspended chain (MAZ-136, variant 1).
var excStackBottom uint64
var excStackTop uint64

// ThreadState represents the state of a thread
type ThreadState int8

// Thread states enumeration
const (
	ThreadFree              ThreadState = 0  // Slot available
	ThreadRunning           ThreadState = 1  // Currently executing
	ThreadReady             ThreadState = 2  // Runnable, waiting to be scheduled
	ThreadBlockedFutex      ThreadState = 3  // Blocked on futex_wait
	ThreadSleeping          ThreadState = 4  // Blocked on nanosleep
	ThreadExited            ThreadState = 5  // Thread has exited (being cleaned up)
	ThreadBlockedSoftIRQ    ThreadState = 6  // Blocked waiting for soft IRQ
	ThreadBlockedKernelWork ThreadState = 7  // Blocked waiting for KernelSVCWorker to complete
	ThreadBlockedDelegate   ThreadState = 10 // Caller blocked waiting for delegated syscall reply
	// ThreadBlockedDelegateRecv (11) — removed, handlers now receive via uring
	ThreadBlockedDirtyNotify ThreadState = 12 // Blocked waiting for constraint dirty notification
	ThreadBlockedInputEvent  ThreadState = 13 // Blocked waiting for input focus event
	// ThreadBlockedMailbox (14) — removed, all IPC uses uring now
	// ThreadBlockedEpoll (15) — removed, unified into ThreadBlockedKernelWork (7)
	ThreadBlockedIOUring        ThreadState = 16 // Blocked waiting for io_uring completions
	ThreadBlockedUringRecv      ThreadState = 17 // Blocked waiting for IPC uring message
	ThreadBlockedWaitingIO      ThreadState = 18 // Blocked waiting for TX ring space (write fd 1/2)
	ThreadBlockedUringSend      ThreadState = 19 // Blocked in SyscallUringSend (target ring full); woken by drainer or 10ms deadline
	ThreadBlockedKernelRingPush ThreadState = 20 // Thread 0 blocked in pushStringFull (topHalfUartRing full); woken by consumer pop or 10ms deadline
)

// MAZ-204 pending-wake kinds.
const (
	WakeKindNone     uint32 = 0 // no pending wake
	WakeKindRewind   uint32 = 1 // rewind SVC + restore arg0/sysnum (recv, send, WaitingIO)
	WakeKindRetVal   uint32 = 2 // set return value (delegate caller)
	WakeKindNoMutate uint32 = 3 // ready only, no context mutation (futex, nanosleep, MmapPageFill)
)

var parkedWakeApplied uint64 // MAZ-204 diag: incremented when applyParkedWake fires
var ownWakeTaken uint64      // MAZ-279 diag: a futex/sleep block ended by the caller's own parked wake
var readerDeadCount uint64   // MAZ-204: incremented when uring reader exits with error

// MaxThreads is the maximum number of threads supported
const MaxThreads = 512

// threadArraySize is the fixed backing array size from the shared constant.
// Using a value larger than MaxThreads avoids .noptrbss layout changes when
// MaxThreads is tuned, which reduces churn in the ELF binary layout.
const threadArraySize = constants.ThreadPoolSize

// ReservedKernelThreads is the number of thread slots reserved for kernel threads.
// These slots (0 to ReservedKernelThreads-1) are for kernel use only.
// Userspace threads get IDs from ReservedKernelThreads to threadArraySize-1,
// issued monotonically (MAZ-179; no immediate reissue of freed TIDs).
const ReservedKernelThreads = 8

// ReservedKernelShepherds is the number of PIDs reserved for the kernel and
// not handed out by shepherdIdAllocator. Per MAZ-68: PID 0 is invalid (Linux
// convention) and PID 1 is the kernel sentinel. Userspace shepherds receive
// PIDs from [proc.MinPID, proc.MaxPID] (MAZ-150 Option A caps MaxPID at
// MaxLiveShepherds-1).
const ReservedKernelShepherds = int(proc.MinPID) // = 2

// startingTicksProgram is the CNTVCT_EL0 value when all shepherds are launched.
// Baseline for ResetTickAccounting; zero means not yet set.
var startingTicksProgram uint64

// ResetTickAccounting zeroes all thread and shepherd tick accumulators and sets
// TicksStartedRunning to startTime for any currently-running thread/shepherd.
// MUST be called with IRQs disabled (no timer preemption during reset).
//
//go:nosplit
func ResetTickAccounting(startTime uint64) {
	for i := 0; i < MaxThreads; i++ {
		if threadListInUse[i] {
			threadListData[i].TotalTicksRunning = 0
			if threadListData[i].State == ThreadRunning {
				threadListData[i].TicksStartedRunning = startTime
			} else {
				threadListData[i].TicksStartedRunning = 0
			}
		}
	}
	proc.Shepherds.ForEach(func(p *proc.Shepherd) bool {
		p.TotalTicksRunning = 0
		p.TicksStartedRunning = 0
		return true
	})
	// proc.Shepherds.ForEach does not visit PID 0 — the kernel shepherd
	// lives in a separate singleton. Reset its accumulator too so kernel
	// CPU stats don't drift from boot onward.
	proc.KernelShepherd.TotalTicksRunning = 0
	proc.KernelShepherd.TicksStartedRunning = 0
	// Restart the clock on every shepherd that currently has a running
	// thread. Walking the thread table (rather than just the current
	// thread) catches shepherds already running on other CPUs whose
	// TicksStartedRunning would otherwise stay 0 until they next switch.
	// (FindShepherdBySID(0) returns &KernelShepherd, so kernel threads
	// are handled by the same lookup as userspace threads.)
	for i := 0; i < MaxThreads; i++ {
		if threadListInUse[i] && threadListData[i].State == ThreadRunning {
			if p := proc.FindShepherdBySID(threadListData[i].PID); p != nil {
				p.TicksStartedRunning = startTime
			}
		}
	}
}

// FixCloneThreadIFFlags forces interrupts-enabled in saved processor state for
// all existing threads. Must be called after EnableIRQs() and before
// KernelIdleLoop.
//
// Go runtime creates clone threads (sysmon, templateThread) during init when
// interrupts are disabled. On AMD64, these threads inherit IF=0 in RFLAGS.
// When the timer scheduler later picks them, they run without interrupts —
// if such a thread picks up a non-blocking goroutine, the system
// freezes permanently because the timer can never preempt it.
//
// ARM64 and RISC-V SetupForCloneChild already fix this (ARM64 clears DAIF.I,
// RISC-V sets SPIE), but we do it here uniformly for safety.
//
//go:nosplit
func FixCloneThreadIFFlags() {
	savedDAIF := SaveAndDisableIRQs()
	for i := 0; i < MaxThreads; i++ {
		if threadListInUse[i] {
			threadListData[i].Context.FixIRQEnabled()
		}
	}
	RestoreIRQs(savedDAIF)
}

// Shepherd and ShepherdId are defined in the proc package and aliased here so
// existing code in this file can use the short names unchanged.
type Shepherd = proc.Shepherd
type ShepherdId = proc.ShepherdId

// ThreadContext is defined in thread_context_<arch>.go (per-architecture).

// ThreadId is a unique thread identifier (0-31)
type ThreadId int16

// Thread represents a single thread (corresponds to a Go M)
type Thread struct {
	State         ThreadState // ThreadRunning, ThreadReady, etc.
	TID           ThreadId    // Unique thread ID from threadIdAllocator (0-31)
	PID           ShepherdId  // Shepherd (process) ID for ASID (-1 = kernel thread)
	FutexAddr     uint64      // Address being waited on (for ThreadBlockedFutex)
	MPtr          uint64      // Pointer to Go M struct
	GPtr          uint64      // Pointer to Go g struct (g0 for this M)
	EntryFunc     uint64      // Entry function (mstart)
	PageTableL0PA uintptr     // Physical address of L0 page table (0 = use kernel's)
	Context       ThreadContext

	// Preemption tracking - deadline-based (raw tick counts, no division in timer handler)
	LastSeenG                uint64 // g pointer seen at last timer tick
	StartTick                uint64 // timer tick when this THREAD started running
	GoroutineStart           uint64 // timer tick when this GOROUTINE started running
	ThreadPreemptDeadline    uint64 // timer tick when thread preemption should occur
	GoroutinePreemptDeadline uint64 // timer tick when goroutine preemption should occur
	PreemptElapsed           uint64 // elapsed ticks saved when thread switched away
	GoroutineElapsed         uint64 // elapsed goroutine ticks saved when thread switched away
	// Runtime accounting
	TotalTicksRunning   uint64 // Cumulative timer ticks this thread has been running
	TicksStartedRunning uint64 // Timer tick count when this thread started its current run (0 = not running)

	// Clone child protection - skip async preempt until clone setup completes
	InCloneSetup uint32 // 1 = thread is in clone setup (reading fn/gp/mp from stack), 0 = normal

	// VforkTransient marks this thread as a transient vfork child (MAZ-127).
	// Set ONLY in CloneVforkThread; never set for CLONE_THREAD goroutines.
	// Used by SyscallExitGroup to reap the transient without killing the parent shepherd.
	VforkTransient uint32

	// CloneNeedsParentRegs: when set, DoContextSwitch copies the parent's full
	// register state to this thread's Context before returning. This ensures the
	// clone child inherits all registers (X1-X27, X29, X30) from the parent,
	// with only X0, X28, SP, and SPSR overridden for clone semantics.
	// Set in CloneThread, cleared in doContextSwitchImpl after the copy.
	CloneNeedsParentRegs uint32

	// HomeCPU is the preferred CPU for this thread (soft affinity).
	// Threads wake to their HomeCPU's local queue for cache locality.
	// Set when thread is created, updated when stolen by another CPU.
	// -1 = no affinity (use current CPU), 0-7 = specific CPU ID.
	HomeCPU int8

	// StolenFromCPU tracks the CPU this thread was stolen from (for debug output).
	// Set by work stealing, cleared after debug print. -1 = not stolen.
	StolenFromCPU int8

	// Per-thread syscall state - prevents race condition when timer IRQ preempts mid-syscall
	// and another thread makes a syscall that overwrites global state.
	SyscallELR    uint64  // ELR for this thread's current syscall (return address)
	SyscallSPSR   uint64  // SPSR for this thread's current syscall (processor state)
	SyscallSwitch uintptr // Context switch target for clone (0 = no switch, else ptr to ThreadContext)

	// Delegate-block instrumentation: when a thread enters ThreadBlockedDelegate
	// in BlockForDelegatedSyscall, ksyscall first calls RecordDelegateBlock to
	// stash the timer tick + sysID. printEpochStatus reads these for any thread
	// still in ThreadBlockedDelegate so we can identify stuck delegated syscalls.
	// Both fields are zero when the thread is not blocked on a delegate.
	DelegateBlockSinceTick uint64 // kirq counter when blocking started (0 = not blocked)
	DelegateBlockSysID     uint16 // sysid.ID being delegated

	// Saved callee-saved registers for clone on AMD64.
	// The standard Go runtime's clone keeps mp/gp/fn in R13/R9/R12 (callee-saved)
	// rather than storing them on the child stack (which ARM64 does).
	// These are saved from the exception frame by the syscall handler.
	SyscallR12 uint64 // fn (entry function pointer)
	SyscallR13 uint64 // mp (m pointer)
	SyscallR9  uint64 // gp (g pointer)

	// CLONE_SETTLS support (AMD64): the newtls value from the clone syscall.
	// On Linux, CLONE_SETTLS sets the child's FS_BASE from this value.
	// Without this, the child inherits the parent's FS_BASE and corrupts the
	// parent's TLS when it writes its g pointer to FS:-8.
	SyscallCloneTLS uint64

	// Soft IRQ blocking state — saved so the wake path can rewind the SVC
	// and re-execute SyscallWaitSoftIRQ with the correct first argument.
	// On ARM64/RISC-V the return value overwrites the arg0 register (X0/a0),
	// so we must restore it before re-executing the SVC instruction.
	// On x86_64, RAX serves as both syscall number and return value, so we
	// also save the original syscall number for restoration on rewind.
	SoftIRQSlotArg    uint64
	SoftIRQSyscallNum uint64

	// UringSendBlockedSlotPtr points at the UringIPCSlot the thread is
	// blocked on while in ThreadBlockedUringSend. Used by the deadline
	// expiry path to clear slot.BlockedSenderTID without scanning all slots.
	// 0 when the thread is not blocked on send.
	//
	// Args 1 and 2 (msgPtr and ringIdx) are not stashed separately because
	// the SVC return path only overwrites X0 (return value); X1/X2 in
	// t.Context retain their original SVC-entry values across block/wake.
	// arg0 (targetSID) is restored from SoftIRQSlotArg via RestoreSyscallArg0.
	UringSendBlockedSlotPtr uintptr

	// UringSendDeadlineExpired is set to 1 by the deadline handler when a
	// blocked sender's 10ms timer fires before any drainer woke it. On the
	// rewind+retry, UringSendKernel checks this flag: if set, return -EAGAIN
	// immediately rather than re-blocking. Cleared when the thread enters
	// the block path or when send succeeds.
	UringSendDeadlineExpired uint32

	// WaitingIO state — used when write(fd=1/2) blocks because the PL011 TX
	// ring buffer is full. The kernel copies user data (with CR expansion) into
	// WaitingIOBuf before blocking. The TX interrupt top-half drains from this
	// buffer into the TX ring. When fully consumed, the top-half wakes the thread.
	WaitingIOBuf       []byte // kernel copy of user data (CR-expanded)
	WaitingIOOffset    int    // bytes consumed by interrupt handler so far
	WaitingIOTotal     int    // total bytes in WaitingIOBuf
	WaitingIOUserBytes int    // original user byte count (return value to caller)
	WaitingIOComplete  uint32 // atomic: 1 = interrupt handler finished draining
	WaitingIOFd        byte   // fd (1 or 2), saved for delegation after wake

	// Signal delivery state
	PendingSignals   uint64 // Bitmask of pending signals (bit N = signal N+1)
	SignalSP         uint64 // gsignal stack top (stack grows down from here)
	SignalStackBase  uint64 // gsignal stack bottom
	SignalStackSize  uint64 // gsignal stack size in bytes
	SignalUctxAddr   uint64 // Address of ucontext in current signal frame
	SignalFaultAddr  uint64 // Fault address for hardware signal (SIGSEGV, etc.)
	SignalSiCode     int32  // si_code for siginfo (e.g., SEGV_MAPERR)
	InSignalHandler  uint32 // 1 = executing signal handler, 0 = normal
	SigreturnPending uint32 // 1 = rt_sigreturn called, load Context for ERET

	// PriorityWoken: set when this thread is woken from a blocking IPC state
	// (uring recv, io_uring). The scheduler favors priority-woken threads so
	// they run before sysmon's 10ms P-retake window, allowing Go's exitsyscall
	// fast path to reacquire the P immediately (no 100ms futex safety-net delay).
	// Cleared by the scheduler when the thread is picked.
	PriorityWoken bool

	// PReleasedWaiter: set at block time when this thread released its Go P
	// before blocking (entersyscallblock — IOUringEnterBlocking / RecvWithRing).
	// On amd64 the wake paths suppress the immediate IRQ-return priority-wake
	// switch for such waiters: fast-resuming a P-released thread races the Go
	// runtime's P-handoff and corrupts g/SP (morestack-on-g0). MAZ-135.
	PReleasedWaiter bool

	// MAZ-204 parked-wake handshake fields.
	// ContextSaved: set to 1 by doContextSwitchImpl after SaveContextFromFrame
	// completes under schedulerLock; cleared by block paths when they record
	// resume intent. Wake sites check this before touching the context.
	//
	// Rule (MAZ-279): a path may store 0 only if a context save that stores
	// 1 follows on every way out of it. The SVC block paths qualify: their
	// callers hand the returned context to the system-call exit, which saves
	// through doContextSwitchImpl. A path whose context is saved BEFORE it
	// blocks (SaveThread0AndYield) stores 1. Futex wait and sleep can end
	// without a switch, when the caller's own wake arrives while it waits in
	// place for a thread to run; takeOwnWakeSchedLockHeld then stores 1 again.
	// kmazarin/proc's sched_wake_sites_test.go lists the paths.
	ContextSaved uint32
	// PendingWakeKind: what the wake should do when ContextSaved transitions
	// to 1. 0 = none, 1 = rewind (recv/send/WaitingIO), 2 = set-retval
	// (delegate), 3 = no-mutation (futex/nanosleep/MmapPageFill).
	PendingWakeKind uint32
	// PendingWakeRetVal: return value for delegate wakes (kind==2).
	PendingWakeRetVal int64
}

// Thread struct field offsets for assembly access.
// These are computed from unsafe.Offsetof() in initThreadOffsets() and MUST be
// initialized before any assembly code reads them (before timer IRQ is enabled).
var (
	ThreadContextOffset          uintptr // Offset of Context field within Thread struct
	ThreadStartTickOffset        uintptr
	ThreadPreemptDeadlineOffset  uintptr
	ThreadInCloneSetupOffset     uintptr
	ThreadSigreturnPendingOffset uintptr
	ThreadInSignalHandlerOffset  uintptr
)

// initThreadOffsets computes Thread struct field offsets using unsafe.Offsetof().
// MUST be called before any assembly code reads these offsets (before timer IRQ is enabled).
//
//go:nosplit
func initThreadOffsets() {
	var t Thread
	ThreadContextOffset = unsafe.Offsetof(t.Context)
	ThreadStartTickOffset = unsafe.Offsetof(t.StartTick)
	ThreadPreemptDeadlineOffset = unsafe.Offsetof(t.ThreadPreemptDeadline)
	ThreadInCloneSetupOffset = unsafe.Offsetof(t.InCloneSetup)
	ThreadSigreturnPendingOffset = unsafe.Offsetof(t.SigreturnPending)
	ThreadInSignalHandlerOffset = unsafe.Offsetof(t.InSignalHandler)
}

// Id implements the ds.Ider interface
// Returns the TID (unique thread ID), NOT the slot index
// Id returns the thread's ID as int32.
// Uses pointer receiver to avoid copying the entire Thread struct (368 bytes).
func (t *Thread) Id() int32 {
	return int32(t.TID)
}

// threadLookupByTID does a direct linear scan of the backing arrays to find a thread by TID.
// This avoids the generic StaticList.FindByIdAll which uses an indirect Id() call
// that adds 48 bytes to the nosplit stack chain.
//
//go:nosplit
func threadLookupByTID(tid int32) *Thread {
	for i := 0; i < threadArraySize; i++ {
		if threadListInUse[i] && int32(threadListData[i].TID) == tid {
			return &threadListData[i]
		}
	}
	return nil
}

// threadLookupByPID finds the first thread belonging to the shepherd with the given PID.
// Returns nil if no matching thread is found. Used by SyscallKill to deliver signals
// to a process by PID.
//
//go:nosplit
func threadLookupByPID(pid int16) *Thread {
	for i := 0; i < threadArraySize; i++ {
		if threadListInUse[i] && int16(threadListData[i].PID) == pid {
			return &threadListData[i]
		}
	}
	return nil
}

// hasReadyThreadForPID returns true if any thread with the given PID is in
// ThreadReady state, excluding excludeTID.  Used by threadBlockFutexImpl to
// prevent blocking the last runnable thread of a shepherd.
// REQUIRES: schedulerLock held.
//
//go:nosplit
func hasReadyThreadForPID(pid ShepherdId, excludeTID ThreadId) bool {
	for i := 0; i < MaxThreads; i++ {
		if threadListInUse[i] &&
			threadListData[i].PID == pid &&
			threadListData[i].TID != excludeTID &&
			threadListData[i].State == ThreadReady {
			return true
		}
	}
	return false
}

// WakeThreadForSignal moves a blocked thread to the ready queue so that
// pending signals are delivered at the next context switch.  Called from
// SyscallKill / SyscallTgkill after setting PendingSignals.
//
// Only transitions ThreadBlockedFutex, ThreadSleeping, and
// ThreadBlockedSoftIRQ — if the thread is already Running or Ready the
// signal will be delivered at the next context switch naturally.
//
//go:nosplit
func WakeThreadForSignal(t *Thread) {
	savedDAIF := SaveAndDisableIRQs()
	schedulerLock.Lock()

	switch t.State {
	case ThreadBlockedFutex:
		t.FutexAddr = 0
		blockedQueue.Pluck(t.TID)
		wakeOrPark(t, WakeKindNoMutate) // MAZ-204
		atomic.AddUint64(&dbgSignalWokeFutex, 1)
	case ThreadSleeping:
		sleepingQueue.Pluck(t.TID)
		wakeOrPark(t, WakeKindNoMutate) // MAZ-204
	case ThreadBlockedSoftIRQ:
		clearSoftIRQSlotForTID(t.TID)
		wakeOrPark(t, WakeKindRewind) // MAZ-204
	case ThreadBlockedKernelWork:
		// Defer signal delivery until kernel work completes — the worker
		// goroutine will wake this thread with the result.
	case ThreadBlockedDelegate:
		// Defer signal delivery until delegated syscall reply arrives.
	// ThreadBlockedDelegateRecv removed — handlers now receive via uring
	case ThreadBlockedDirtyNotify:
		wakeOrPark(t, WakeKindRewind) // MAZ-204
	case ThreadBlockedInputEvent:
		wakeOrPark(t, WakeKindRewind) // MAZ-204
	case ThreadBlockedUringRecv:
		wakeOrPark(t, WakeKindRewind) // MAZ-204
	case ThreadBlockedIOUring:
		// Defer signal delivery until io_uring completions arrive —
		// the IRQ top-half or timeout will wake this thread.
	}
	// ThreadRunning / ThreadReady: signal delivered at next context switch

	schedulerLock.Unlock()
	RestoreIRQs(savedDAIF)
}

// clearSoftIRQSlotForTID scans softIRQSlotData and clears the blockedTID
// field of any slot that matches the given TID.  This is necessary when
// waking a thread out of ThreadBlockedSoftIRQ via signal delivery.
//
// REQUIRES: schedulerLock held.
//
//go:nosplit
func clearSoftIRQSlotForTID(tid ThreadId) {
	for i := 0; i < maxSoftIRQSlots; i++ {
		if softIRQSlotData[i].blockedTID == tid {
			softIRQSlotData[i].blockedTID = -1
			return
		}
	}
}

// ========== Static Allocation Data Structures ==========

// Backing arrays - statically allocated, zero-initialized
var threadListData [threadArraySize]Thread // Stores Thread VALUES (not pointers)
var threadListInUse [threadArraySize]bool  // false = available (zero value)
// Shepherd storage lives in proc.Shepherds (sparse PID-keyed) + proc.KernelShepherd (PID 0).
var blockedQueueData [threadArraySize]ThreadId  // Stores TIDs (unique thread IDs)
var blockedQueueInUse [threadArraySize]bool     // Tracks holes in blocked queue
var sleepingQueueData [threadArraySize]ThreadId // Stores TIDs (unique thread IDs)
var sleepingQueueInUse [threadArraySize]bool    // Tracks holes in sleeping queue

// Static deadline queue backing arrays - used by timer top-half (nosplit path)
var staticDeadlineData [threadArraySize]int16
var staticDeadlineOrderBy [threadArraySize]uint64
var staticDeadlineQueue ds.StaticOrderedList

// ID allocator backing arrays - statically allocated.
// MAZ-179: raw-ThreadId-indexed in-use bitmap for the monotonic allocator
// (indices 0..threadArraySize-1; [0, ReservedKernelThreads) reserved).
var threadIdInUse [threadArraySize]bool // Backing bitmap for thread ID allocator

// nextKernelThreadId is a counter for allocating kernel thread IDs (0 to ReservedKernelThreads-1).
// Kernel threads are identified by PID == 0 (the kernel shepherd) and get IDs from this counter.
// Starts at 0, incremented each time a kernel thread is created.
// Panics if exhausted (kernel has limited threads).
var nextKernelThreadId ThreadId = 0

// Data structures - will be initialized in InitThreads()
// DO NOT initialize slices here - Go's initialization order causes them to be length 0!
var threadList ds.StaticList[*Thread, Thread] // StaticList stores Thread VALUES, returns pointers

var blockedQueue ds.StaticQueue[ThreadId]

var sleepingQueue ds.StaticQueue[ThreadId]

// thread0PendingDeadline is set by KernelBlockSleep before calling KernelYield.
// SaveThread0AndYield checks this under the scheduler lock: if nonzero, thread 0
// is put to sleep with a deadline instead of being placed on the ready queue.
// Only accessed by thread 0 (set before yield, consumed during yield), so no
// cross-thread races.
var thread0PendingDeadline uint64

// pendingYieldBlockState overrides the state SaveThread0AndYield assigns on the
// deadline path. Zero (default) means "use ThreadSleeping", which preserves the
// existing KernelBlockSleep semantics. Setting it to ThreadBlockedKernelRingPush
// (or another future block-state) causes the yielding thread to be parked in
// that state, on the static deadline queue only — the wake side handles the
// queue and state transitions. Consumed (zeroed) inside SaveThread0AndYield.
var pendingYieldBlockState ThreadState

// ID allocators - initialized in InitIdAllocators()
// MAZ-179: thread IDs use the same monotonic strategy as shepherd PIDs — a
// freed TID is not reissued until the cursor wraps the range, closing the
// immediate-reissue window that let a dead thread's TID collide with a live
// delegate-call slot (delegateCallInfos is TID-indexed).
var threadIdAllocator ds.MonotonicAllocator[ThreadId] // Manages unique thread IDs ([ReservedKernelThreads, threadArraySize))
var shepherdIdAllocator proc.PIDAllocator             // Monotonic shepherd PID allocator (MAZ-150; [MinPID, MaxPID])

// ========== Scheduler Lock ==========

// schedulerLock protects ALL scheduler structures:
// - threadList, the per-CPU ready queues (PerCPU.LocalReadyQueue), blockedQueue, sleepingQueue
// - threadIdAllocator, shepherdIdAllocator
// - CurrentThread (via atomic operations)
// - All thread state transitions
//
// LOCK DISCIPLINE: This single lock prevents nested locking deadlocks.
// All scheduler operations must acquire this lock, never individual structure locks.
var schedulerLock ds.Spinlock

// ========== Thread State ==========

// CurrentThread is the current thread pointer (nil = none)
// Uses unsafe.Pointer to avoid GC write barriers in exception context.
// MUST use atomic.LoadPointer/StorePointer for all accesses.
// Direct assignments like "CurrentThread = x" will trigger write barriers!
// Exported for access from assembly (kirq package timer handler).
var CurrentThread unsafe.Pointer // Points to *Thread

// Global tick counter (incremented by timer)
var globalTickCounter uint64 = 0

// Thread preemption threshold in 10ms intervals
// Goroutine preemption is at 5 intervals (50ms), thread preemption is 2x that
const ThreadPreemptionThreshold = 10 // 100ms

// Syscall context switch signaling
// Primary storage is per-thread (Thread.SyscallSwitch) to prevent race conditions
// when timer IRQ preempts mid-syscall. Global is fallback during early boot before
// CurrentThread is set up.
// 0 = no switch, non-zero = pointer to ThreadContext to switch to
var syscallSwitchTarget uintptr = 0

// syscallELR stores the ELR_EL1 for the current syscall
// Primary storage is per-thread (Thread.SyscallELR) to prevent race conditions
// when timer IRQ preempts mid-syscall. Global is fallback during early boot before
// CurrentThread is set up.
var syscallELR uint64 = 0

// syscallSPSR stores the SPSR_EL1 for the current syscall
// Primary storage is per-thread (Thread.SyscallSPSR) to prevent race conditions
// when timer IRQ preempts mid-syscall. Global is fallback during early boot before
// CurrentThread is set up.
var syscallSPSR uint64 = 0

// threadsInitialized tracks if InitThreads has been called
var threadsInitialized bool = false

// deadlineQueue holds TimerDeadlines sorted by deadline time (ascending).
// Used for nanosleep and other timed wakeups.
// nil until InitDeadlineQueue is called.
var deadlineQueue *ds.OrderedList[*util.TimerDeadline]

// setSyscallELRInternal is called by assembly via ABI stub to store the current ELR
// Stores to the current thread's SyscallELR field to prevent race conditions.
// Falls back to global variable during early boot when CurrentThread is not yet set up.
//
//go:nosplit
//go:noinline
func setSyscallELRInternal(elr uint64) {
	t := GetCurrentThread()
	if t != nil {
		t.SyscallELR = elr
	} else {
		// Early boot: no threads yet, use global
		syscallELR = elr
	}
}

// setSyscallSPSRInternal is called by assembly via ABI stub to store the current SPSR
// Stores to the current thread's SyscallSPSR field to prevent race conditions.
// Falls back to global variable during early boot when CurrentThread is not yet set up.
//
//go:nosplit
//go:noinline
func setSyscallSPSRInternal(spsr uint64) {
	t := GetCurrentThread()
	if t != nil {
		t.SyscallSPSR = spsr
	} else {
		// Early boot: no threads yet, use global
		syscallSPSR = spsr
	}
}

// GetSyscallELR returns the ELR for the current syscall
// Called by clone to get the child's return address.
// Reads from the current thread's SyscallELR field to prevent race conditions.
// Falls back to global variable during early boot when CurrentThread is not yet set up.
//
//go:noinline
func GetSyscallELR() uint64 {
	t := GetCurrentThread()
	if t != nil {
		return t.SyscallELR
	}
	// Early boot: no threads yet, use global
	return syscallELR
}

// GetSyscallSPSR returns the SPSR for the current syscall
// Called by clone to get the child's processor state.
// Reads from the current thread's SyscallSPSR field to prevent race conditions.
// Falls back to global variable during early boot when CurrentThread is not yet set up.
//
//go:noinline
func GetSyscallSPSR() uint64 {
	t := GetCurrentThread()
	if t != nil {
		return t.SyscallSPSR
	}
	// Early boot: no threads yet, use global
	return syscallSPSR
}

// setSyscallCloneRegsInternal saves R12/R13/R9 from the exception frame.
// On AMD64, the standard Go runtime's clone keeps mp/gp/fn in callee-saved
// registers instead of storing them on the child stack (like ARM64 does).
//
//go:nosplit
//go:noinline
func setSyscallCloneRegsInternal(r12, r13, r9 uint64) {
	t := GetCurrentThread()
	if t != nil {
		t.SyscallR12 = r12
		t.SyscallR13 = r13
		t.SyscallR9 = r9
	}
}

// GetSyscallCloneRegs returns the saved R12/R13/R9 for clone on AMD64.
// Returns (fn, mp, gp) matching the Go runtime's register assignment.
//
//go:noinline
func GetSyscallCloneRegs() (r12, r13, r9 uint64) {
	t := GetCurrentThread()
	if t != nil {
		return t.SyscallR12, t.SyscallR13, t.SyscallR9
	}
	return 0, 0, 0
}

// SetSyscallCloneTLS stores the CLONE_SETTLS newtls value for the current
// thread's pending clone operation. Called from SyscallClone on AMD64.
// The value is consumed by doContextSwitchImpl when CloneNeedsParentRegs is set.
//
//go:nosplit
func SetSyscallCloneTLS(tls uint64) {
	t := GetCurrentThread()
	if t != nil {
		t.SyscallCloneTLS = tls
	}
}

// getSyscallSwitchTargetInternal returns the switch target and resets it
// Called from assembly via ABI stub after syscall dispatch
// Returns uint64: context pointer to switch to, or 0 for no switch.
// Reads from the current thread's SyscallSwitch field to prevent race conditions.
// Falls back to global variable during early boot when CurrentThread is not yet set up.
//
//go:nosplit
//go:noinline
func getSyscallSwitchTargetInternal() uint64 {
	var target uintptr

	t := GetCurrentThread()
	if t != nil {
		target = t.SyscallSwitch
		t.SyscallSwitch = 0 // Reset for next syscall
	} else {
		// Early boot: no threads yet, use global
		target = syscallSwitchTarget
		syscallSwitchTarget = 0 // Reset for next syscall
	}

	// Return context pointer directly (0 means no switch)
	return uint64(target)
}

// SetSyscallSwitchTarget sets the context pointer to switch to
// Called by syscall handlers that need to block
// target is a ThreadContext pointer, or 0 for no switch.
// Stores to the current thread's SyscallSwitch field to prevent race conditions.
// Falls back to global variable during early boot when CurrentThread is not yet set up.
//
//go:noinline
func SetSyscallSwitchTarget(target uintptr) {
	// Store to current thread's SyscallSwitch field
	// 0 unambiguously means "no switch" and non-zero is valid target
	t := GetCurrentThread()
	if t != nil {
		t.SyscallSwitch = target
	} else {
		// Early boot: no threads yet, use global
		syscallSwitchTarget = target
	}
}

// InitIdAllocators initializes the ID allocators for thread IDs and shepherd IDs.
// Must be called before any threads are created.
// Kernel thread IDs (0 to ReservedKernelThreads-1) are reserved.
// Userspace thread IDs (ReservedKernelThreads to threadArraySize-1) are issued
// monotonically (MAZ-179).
//
//go:nosplit
func InitIdAllocators() {
	// Initialize thread ID allocator with kernel slots reserved.
	// IDs 0..ReservedKernelThreads-1 are for kernel threads (reserved, never issued).
	// IDs ReservedKernelThreads..threadArraySize-1 are issued monotonically to userspace.
	threadIdAllocator.InitWithReserved(threadIdInUse[:], ReservedKernelThreads)

	// Initialize the monotonic shepherd PID allocator (MAZ-150). PIDAllocator's
	// MinPID=2 reserves PID 0 (invalid) and PID 1 (kernel sentinel) — exactly the
	// ReservedKernelShepherds set — then hands out [MinPID, MaxPID] monotonically
	// forward; a freed PID is not reissued until the cursor wraps the range.
	shepherdIdAllocator.Init()

	// Reset kernel thread counter (starts at 0, used by AcquireKernelThreadId)
	nextKernelThreadId = 0
}

// releaseUserThreadId retires the thread's in-flight delegate slot (if any),
// then returns its TID to the monotonic allocator. Retiring before release is
// the MAZ-179 invariant: a dead thread must not leave a live delegate slot
// behind for a later TID reuse to collide with. Call this for every real
// userspace thread death (exit, vfork-reap, shepherd termination) — NOT for a
// rollback of a just-acquired TID that never became a live thread.
//
//go:nosplit
func releaseUserThreadId(tid ThreadId) {
	ksyscall.RetireDelegateSlotForThread(int16(tid))
	threadIdAllocator.Release(tid)
}

// AcquireKernelThreadId allocates the next kernel thread ID.
// Kernel threads belong to PID 0 (kernel shepherd) and get sequential IDs 0..ReservedKernelThreads-1.
// Panics if all kernel thread slots are exhausted.
//
//go:nosplit
func AcquireKernelThreadId() ThreadId {
	if nextKernelThreadId >= ThreadId(ReservedKernelThreads) {
		panic("kernel thread IDs exhausted")
	}
	id := nextKernelThreadId
	nextKernelThreadId++
	return id
}

// IsKernelThread returns true if this is a kernel thread (PID == 0, the kernel shepherd).
// Used by Clone syscall to determine which allocator to use.
//
//go:nosplit
func IsKernelThread(t *Thread) bool {
	return t != nil && t.PID == 0
}

// InitThreads initializes the thread management system
// Creates M0's thread as the current running thread
//
//go:nosplit
//go:noinline
func InitThreads() {
	if threadsInitialized {
		return
	}

	// Compute assembly-accessible offsets from struct layout
	initThreadOffsets()

	// Initialize per-CPU data structures for SMP safety
	InitPerCPU()
	initPerCPUOffsets()

	// Publish resume-guard bounds (must happen before IRQs are enabled):
	// kernel .text for the asm-level IRETQ guards on amd64, the
	// exception-vector blob for the poisoned-pair guard on ARM64 (MAZ-196).
	initResumeGuardBounds()

	// Initialize spinlock timing based on detected timer frequency
	// This must happen before any spinlocks are used (including in ID allocators)
	ds.InitSpinlockTiming(timerFrequencyHz)

	// Initialize ID allocators first (reserves kernel slots)
	InitIdAllocators()

	// CRITICAL: Initialize data structure slices from backing arrays
	// Must be done here, NOT as global initializers (Go init order issue)
	threadList.Data = threadListData[:]
	threadList.InUse = threadListInUse[:]
	blockedQueue.Data = blockedQueueData[:]
	blockedQueue.InUse = blockedQueueInUse[:]
	sleepingQueue.Data = sleepingQueueData[:]
	sleepingQueue.InUse = sleepingQueueInUse[:]
	staticDeadlineQueue.Init(staticDeadlineData[:], staticDeadlineOrderBy[:])

	// Initialize reserved slots for kernel use
	threadList.InitReserved(ReservedKernelThreads)

	// Save kmazarin's g address early - x28 should be pointing to kmazarin's g
	// at this point (early init runs on g0/m0).
	// This is used by the exception handler when handling userspace syscalls.
	kmazarinG0Addr = GetGRegister()

	// Save kernel FS_BASE for exception handlers (x86_64 only; no-op on ARM64/RISC-V).
	// Must happen while FS_BASE still points to kernel TLS, before any userspace runs.
	platformSaveKernelTLS()

	// Save the exception stack bounds for the SYSCALL entry stack switch.
	// copyGDTToOwnedBuffer later moves excStackTopForSyscall down to the
	// RSP0 half; excStackBottom/Top keep covering the whole stack.
	_, _, excTop, excBottom := platformCPU0Stacks()
	excStackTopForSyscall = excTop
	excStackBottom = excBottom
	excStackTop = excTop

	// Initialize all thread DATA to free state (direct access OK during init)
	for i := 0; i < MaxThreads; i++ {
		threadListData[i].State = ThreadFree
		threadListData[i].TID = 0
	}

	// Acquire thread ID 0 for the kernel's entry thread
	firstThreadId := AcquireKernelThreadId()

	// Set up the kernel shepherd — PID 0 lives in proc.KernelShepherd
	// (out of [MinPID, MaxPID] so it doesn't share storage with userspace).
	proc.KernelShepherd.PID = 0

	// Set up thread 0 at reserved slot 0 - the kernel's "entry" thread
	// This thread represents the initial execution context and gets scheduled
	t0 := threadList.ReservedGet(0)
	initThread0Context(&t0.Context)
	t0.State = ThreadRunning
	t0.TID = firstThreadId                    // Should be 0
	t0.PID = 0                                // Belongs to kernel shepherd (slot 0)
	t0.PageTableL0PA = initThread0PageTable() // Arch-specific: kernel page table PA
	currentTick := ds.CurrentTime(0)
	t0.StartTick = currentTick
	t0.ThreadPreemptDeadline = currentTick + kirq.ThreadPreemptTicks
	t0.PreemptElapsed = 0
	t0.TicksStartedRunning = currentTick // Initialize runtime accounting
	t0.TotalTicksRunning = 0

	// CRITICAL: Copy global syscall state to t0 before setting CurrentThread.
	// If SetSyscallELR/SPSR were called before InitThreads (CurrentThread was nil),
	// they stored to globals. After we set CurrentThread = t0, GetSyscallELR/SPSR
	// will read from t0's fields. Without this copy, t0's fields would be 0,
	// causing the clone child to ERET with SPSR.M=0 (EL0) instead of EL1!
	t0.SyscallELR = syscallELR
	t0.SyscallSPSR = syscallSPSR
	t0.SyscallSwitch = syscallSwitchTarget

	// Thread 0 runs on CPU 0 (boot CPU)
	t0.HomeCPU = 0
	t0.StolenFromCPU = -1

	threadList.ReservedSet(0)

	// Register the proc.GetCurrentShepherd hook so ksyscall/kmem can access
	// per-process state without a go:linkname to main.
	proc.GetCurrentShepherd = currentShepherdImpl

	// Use SetCurrentThreadGlobal to update both per-CPU and global CurrentThread
	SetCurrentThreadGlobal(t0)
	InitTopHalfGCWake()
	threadsInitialized = true
}

// currentShepherdImpl is the registered implementation of proc.GetCurrentShepherd.
// Returns nil for kernel threads (PID 0) and early-init calls. Userspace
// syscall handlers rely on the nil result to reject kernel-context callers.
//
//go:nosplit
func currentShepherdImpl() *proc.Shepherd {
	t := GetCurrentThread()
	if t == nil || t.PID == 0 {
		return nil
	}
	return proc.FindShepherdBySID(t.PID)
}

// InitDeadlineQueue initializes the deadline queue.
// Call this after the heap is ready.
//
//go:noinline
func InitDeadlineQueue() {
	if deadlineQueue == nil {
		deadlineQueue = ds.NewOrderedList[*util.TimerDeadline](true) // ascending order
	}
}

// ProcessDeadlines processes all deadlines that have passed.
// Wakes up sleeping threads whose deadlines have been reached.
// Uses the hardware timer counter (CNTVCT_EL0) for accurate timing.
//
//go:nosplit
func ProcessDeadlines() {
	if deadlineQueue == nil {
		return
	}
	currentTick := kirq.ReadCounterValue()
	for !deadlineQueue.IsEmpty() && deadlineQueue.Peek() <= currentTick {
		td := deadlineQueue.Pop()
		td.Execute()
	}
}

// AddDeadlineStatic adds a deadline to the static (nosplit-safe) deadline queue.
// Acquires schedulerLock and masks IRQs.
//
//go:nosplit
//go:noinline
func AddDeadlineStatic(deadline uint64, tid int16) {
	savedDAIF := SaveAndDisableIRQs()
	schedulerLock.Lock()
	// Remove any existing deadline for this thread to prevent duplicates.
	// A thread can accumulate multiple entries if woken by futex before its
	// previous deadline fires, then calls nanosleep/futex_wait again.
	staticDeadlineQueue.Remove(tid)
	staticDeadlineQueue.Insert(tid, deadline)
	schedulerLock.Unlock()
	RestoreIRQs(savedDAIF)
}

// processStaticDeadlinesSchedLockHeld processes expired deadlines from the static queue.
// REQUIRES: schedulerLock held, IRQs masked.
// All operations are nosplit-safe — no interface dispatch, no heap allocation.
//
// For each expired deadline, the thread is moved directly to the ready queue:
// - ThreadBlockedFutex → clear FutexAddr, pluck from blockedQueue, push to the ready queue
// - ThreadSleeping → pluck from sleepingQueue, push to the ready queue
//
//go:nosplit
func processStaticDeadlinesSchedLockHeld() {
	currentTick := kirq.ReadCounterValue()
	for !staticDeadlineQueue.IsEmpty() {
		tid, _ := staticDeadlineQueue.PopIfLess(currentTick)
		if tid == -1 {
			break // No more expired deadlines
		}
		// Timer deadlines are encoded as negative slot IDs: -(slot+2).
		// Decode and push events to the slot, waking whatever thread is blocked.
		if tid <= -2 {
			sec, nsec := ktime.GetTime()
			PushTimerEventAndWake(sec, nsec)
			continue
		}

		// Find the thread by TID and wake it
		t := threadLookupByTID(int32(tid))
		if t == nil {
			continue // Thread exited
		}
		if t.State == ThreadBlockedFutex {
			t.FutexAddr = 0
			blockedQueue.Pluck(ThreadId(tid))
			wakeOrPark(t, WakeKindNoMutate) // MAZ-204
		} else if t.State == ThreadSleeping {
			sleepingQueue.Pluck(ThreadId(tid))
			atomic.AddUint64(&dbgDeadlineWokeSleeper, 1)
			wakeOrPark(t, WakeKindNoMutate) // MAZ-204

			// When waking a sleeping thread (e.g., sysmon from usleep),
			// also wake that shepherd's netpoll waiter if one exists.
			// This implements the kernel-level event delivery that Linux's
			// epoll provides: when sysmon wakes, the netpoll thread should
			// also wake so findRunnable can check timers and run queues.
			if t.PID != 0 {
				p := proc.FindShepherdBySID(proc.ShepherdId(t.PID))
				if p != nil {
					waiterTID := p.NetpollWaiterTID
					if waiterTID != 0 && int32(tid) != waiterTID {
						wt := threadLookupByTID(waiterTID)
						if wt != nil && wt.State == ThreadSleeping {
							sleepingQueue.Pluck(ThreadId(int16(waiterTID)))
							wakeOrPark(wt, WakeKindNoMutate) // MAZ-204
						}
					}
				}
			}
		} else if t.State == ThreadBlockedUringSend {
			// Sender's 10ms deadline fired before any drainer woke it.
			// Clear the per-slot blocker hook so future drainers don't
			// try to wake an already-readied thread, mark the deadline-
			// expired flag so the rewind+retry path returns -EAGAIN
			// instead of re-blocking, then ready the thread.
			if t.UringSendBlockedSlotPtr != 0 {
				slot := (*UringIPCSlot)(unsafe.Pointer(t.UringSendBlockedSlotPtr))
				if slot.BlockedSenderTID == int16(tid) {
					slot.BlockedSenderTID = -1
					slot.BlockedSenderPtr = 0
				}
				t.UringSendBlockedSlotPtr = 0
			}
			atomic.StoreUint32(&t.UringSendDeadlineExpired, 1)
			wakeOrPark(t, WakeKindRewind) // MAZ-204
		} else if t.State == ThreadBlockedKernelRingPush {
			// Kernel pusher's 10ms deadline fired before the consumer
			// drained the topHalfUartRing. Flag the expiry so pushStringFull
			// drops the remainder + bumps softIRQDroppedBytes on resume,
			// clear the global blocker hook (so a late drain doesn't try
			// to wake an already-ready thread), and ready the thread.
			// Unlike ThreadBlockedUringSend, this is not an SVC rewind —
			// pushStringFull is regular kernel code, so YieldToReadyThread
			// returns straight to the caller after the wake.
			atomic.StoreUint32(&pushBlockerDeadlineExpired, 1)
			if int32(tid) == atomic.LoadInt32(&kernelRingPushBlockerTID) {
				atomic.StoreInt32(&kernelRingPushBlockerTID, 0)
				pushBlockerThreadPtr = 0
			}
			wakeOrPark(t, WakeKindNoMutate) // MAZ-204
		} else {
			// Deadline fired but thread in unexpected state — dropped
		}
	}

	// io_uring timeout check is done via topHalfIOUringTimeoutHook (indirect
	// call) in ProcessDeadlinesTopHalf to stay within nosplit stack budget.
}

// ProcessDeadlinesTopHalf processes expired deadlines from the static queue.
// Called from timer IRQ top-half (assembly). Acquires schedulerLock + masks IRQs.
//
//go:nosplit
//go:noinline
func ProcessDeadlinesTopHalf() {
	// Capture the interrupted PC FIRST (before anything clobbers ELR_EL1). If the
	// violation below fires, this is the PC of the code that was running when the
	// timer hit — i.e. the holder of schedulerLock with IRQs enabled.
	interruptedPC := readELR_EL1()
	// Increment arch-universal scan counter (used by KernelIdleLoop A/D scan).
	// This is the only call site that fires on all 3 architectures.
	cnt := atomic.AddUint64(&scanTimerCount, 1)
	savedDAIF := SaveAndDisableIRQs()
	// INVARIANT: schedulerLock is only ever held in an IRQ-masked, non-preemptible
	// critical section. If it is already held when this timer top-half runs, the
	// invariant has been violated (something held the lock with IRQs enabled or
	// yielded under it) — report it loudly with the interrupted PC rather than
	// papering over it. A plain Lock() below would self-deadlock on a single CPU;
	// that deadlock is the *correct* signal that the violation must be fixed.
	if schedulerLock.IsLocked() {
		serial.RawUARTPuts("[SCHEDLK-VIOLATION] schedulerLock held with IRQs enabled; holder PC=")
		serial.RawUARTHex64(interruptedPC)
		serial.RawUARTPuts("\r\n")
	}
	schedulerLock.Lock()
	processStaticDeadlinesSchedLockHeld()
	// io_uring 10ms safety timeout. Called via indirect function pointer
	// (same pattern as topHalfTimeUpdateHook) so the nosplit checker cannot
	// trace it and the exception stack budget is not exceeded.
	ioFn := topHalfIOUringTimeoutHook
	if ioFn != nil {
		ioFn()
	}
	// Update time attributes and propagate dirty notifications
	// at ~10Hz (counter-based threshold). Called through function pointer
	// to keep nosplit stack budget within limits — the checker cannot trace
	// indirect calls, and our exception stack is large enough for the actual
	// chain (~550 bytes worst case vs 4KB+ stack).
	fn := topHalfTimeUpdateHook
	if fn != nil {
		fn()
	}
	// Wake sleeping kernel threads if GC needs to stop the world.
	// Called via indirect function pointer to stay within nosplit budget
	// (same pattern as topHalfIOUringTimeoutHook / topHalfTimeUpdateHook).
	gcFn := topHalfGCWakeHook
	if gcFn != nil {
		gcFn()
	}
	schedulerLock.Unlock()
	RestoreIRQs(savedDAIF)

	// Post-lock work that may allocate or do channel ops.
	// Extracted to a separate function so it is NOT nosplit.
	processDeadlinesPostLock(cnt)
}

// processDeadlinesPostLock handles work after the scheduler lock is released
// in ProcessDeadlinesTopHalf. NOT nosplit — can do channel sends safely.
//
//go:noinline
func processDeadlinesPostLock(cnt uint64) {
	// Flush any pending console ring data to userspace.
	if softIRQConsole != nil {
		softIRQConsole.CheckPendingWake()
	}

	// Epoch status every ~10 seconds (~330 Hz timer → 3300 ticks).
	// Increment counter and wake channel. The bottom-half goroutine deduplicates
	// by comparing its last-seen counter value, so multiple wakeups between
	// goroutine scheduling produce only one status print.
	if cnt%3300 == 0 && cnt > 0 {
		atomic.AddUint64(&epochStatusCounter, 1)
		select {
		case epochStatusChan <- struct{}{}:
		default:
		}
	}

	// Page audit every ~30 seconds (~330 Hz timer → 9900 ticks).
	if cnt%9900 == 0 && cnt > 0 {
		select {
		case pageAuditChan <- struct{}{}:
		default:
		}
	}
}

// printEpochStatus formats a human-readable kernel status report and sends
// it via klog.Criticalf every ~10 seconds. The short tag "[status]" always
// hits the UART; the detailed breakdown goes to stderr (ring when linux is
// up, UART when not).
//
// epochStatusCounter is incremented by processDeadlinesPostLock every ~10s.
// The bottom-half goroutine compares against its local copy to deduplicate.
var epochStatusCounter uint64

// RequestEpochStatusDump asks the bottom-half goroutine to print one
// extra [status] snapshot. Wired into ksyscall.EpochStatusDumpFn so
// that .maz programs can request a dump via sys.DumpKernelStatus when
// they observe an interesting event (slow syscall, async error, etc.).
// Safe to call from any context — it just bumps a counter and pokes
// a buffered channel (drops if already pending).
//
//go:nosplit
func RequestEpochStatusDump() {
	atomic.AddUint64(&epochStatusCounter, 1)
	select {
	case epochStatusChan <- struct{}{}:
	default:
	}
}

//go:noinline
func printEpochStatus() {
	// Uptime
	var uptimeSec uint64
	freq := uint64(kirq.GetTimerFrequency())
	if freq > 0 && kernelBootTick > 0 {
		elapsed := kirq.ReadCounterValue() - kernelBootTick
		uptimeSec = elapsed / freq
	}

	// Thread state summary + collect per-stuck-delegate diagnostics.
	var nReady, nFutex, nSleep, nSoftIRQ, nRunning, nMailbox, nDelegate, nIOUring int
	delegateInfo := ""
	nowTick := kirq.ReadCounterValue()
	for i := 0; i < threadArraySize; i++ {
		if !threadListInUse[i] {
			continue
		}
		t := &threadListData[i]
		switch t.State {
		case ThreadReady:
			nReady++
		case ThreadRunning:
			nRunning++
		case ThreadBlockedFutex:
			nFutex++
		case ThreadSleeping:
			nSleep++
		case ThreadBlockedSoftIRQ:
			nSoftIRQ++
		case ThreadBlockedUringRecv:
			nMailbox++
		case ThreadBlockedIOUring:
			nIOUring++
		case ThreadBlockedDelegate:
			nDelegate++
			var blockedMs uint64
			if freq > 0 && t.DelegateBlockSinceTick != 0 && nowTick > t.DelegateBlockSinceTick {
				blockedMs = ((nowTick - t.DelegateBlockSinceTick) * 1000) / freq
			}
			delegateInfo += fmt.Sprintf(" tid=%d/sid=%d/sysid=%d/for=%dms",
				int(t.TID), int(t.PID), int(t.DelegateBlockSysID), blockedMs)
			// MAZ-7: one-shot critical log when a delegate first crosses 10s.
			if blockedMs > 10000 && dbgDelegate10sLatch[t.TID] == 0 {
				dbgDelegate10sLatch[t.TID] = 1
				klog.Criticalf("[MAZ-7]",
					"DELEGATE-STUCK tid=%d sid=%d sysid=%d blocked=%dms\n",
					int(t.TID), int(t.PID), int(t.DelegateBlockSysID), blockedMs)
			}
		}
	}

	// Syscall counts
	totalSVC := atomic.LoadUint64(&ksyscall.TotalSVCCount)
	yieldCalls := atomic.LoadUint64(&ksyscall.YieldCallCount)
	yieldSwitch := atomic.LoadUint64(&ksyscall.YieldSwitchCount)
	futexWait := atomic.LoadUint64(&ksyscall.FutexWaitBlocked)
	futexWake := atomic.LoadUint64(&ksyscall.FutexWakeCalls)

	// Timer stats
	tcs := atomic.LoadUint64(&timerCtxSwitchCount)
	irqCount := atomic.LoadUint64(&kirq.TimerIRQCount)
	var actualHz uint64
	firstC := atomic.LoadUint64(&kirq.DbgTimerFirstCounter)
	latestC := atomic.LoadUint64(&kirq.DbgTimerLatestCounter)
	if firstC != 0 && latestC > firstC && irqCount > 1 {
		actualHz = ((irqCount - 1) * kirq.SystemTimerFrequency) / (latestC - firstC)
	}

	// Memory
	khPages := kmem.KernelHeapPageCount()
	khMB := khPages / 256
	pageFaults := kmem.KernelPageFaultCount()

	// Per-SID SVC deltas
	svcDelta := ""
	for i := 0; i < 32; i++ {
		cur := atomic.LoadUint64(&ksyscall.SVCCountBySID[i])
		delta := cur - prevSVCCountBySID[i]
		if delta > 0 {
			svcDelta += fmt.Sprintf(" s%d=%d", i, delta)
		}
		prevSVCCountBySID[i] = cur
	}

	// GC counts
	gcInfo := ""
	for i := 0; i < len(ksyscall.GCCountBySID); i++ {
		gc := atomic.LoadUint64(&ksyscall.GCCountBySID[i])
		if gc > 0 {
			gcInfo += fmt.Sprintf(" s%d=%d", i, gc)
		}
	}

	// Per-SysID deltas (non-zero only)
	sysIDDelta := ""
	sysIDDelegDelta := ""
	for i := 0; i < int(ksyscall.NumSyscallIDs); i++ {
		cur := atomic.LoadUint64(&ksyscall.SysIDCounts[i])
		d := cur - prevSysIDCounts[i]
		if d > 0 {
			sysIDDelta += fmt.Sprintf(" %d=%d", i, d)
		}
		prevSysIDCounts[i] = cur
		curD := atomic.LoadUint64(&ksyscall.SysIDDelegated[i])
		dD := curD - prevSysIDDelegated[i]
		if dD > 0 {
			sysIDDelegDelta += fmt.Sprintf(" %d=%d", i, dD)
		}
		prevSysIDDelegated[i] = curD
	}

	futexPIDMismatch := atomic.LoadUint64(&DbgFutexPIDMismatch)

	// VirtIO block I/O + io_uring wake diagnostics.
	blkIRQs := atomic.LoadUint32(&dbgBlockIRQCount)
	blkDrained := atomic.LoadUint32(&dbgBlockTotalDrained)
	blkCQEW := atomic.LoadUint32(&dbgBlockCQEWritten)
	blkCQEM := atomic.LoadUint32(&dbgBlockCQEMissed)
	blkEmpty := atomic.LoadUint32(&dbgBlockEmptyIRQ)
	blkEmptySnapped := atomic.LoadUint32(&dbgBlockEmptySnapped)
	blkEmptyRawIdx := atomic.LoadUint32(&dbgBlockEmptyRawUsedIdx)
	blkEmptyLastIdx := atomic.LoadUint32(&dbgBlockEmptyLastUsedIdx)
	wakeOK := atomic.LoadUint32(&dbgWakeURWoke)
	wakeLow := atomic.LoadUint32(&dbgWakeURNotEnough)
	wakeNW := atomic.LoadUint32(&dbgWakeURNoWaiter)
	tmoBlkNE := atomic.LoadUint32(&dbgTimeoutBlkNE)

	uartDropped := atomic.LoadUint64(&softIRQDroppedBytes)

	// Optional diagnostic lines — emitted only when they carry information, so a
	// healthy/idle system doesn't repeat empty "svc/delegated:" / "gc cycles:" /
	// "delegate stuck:" / "uart-ring: dropped=0" lines on every status print.
	extra := ""
	if sysIDDelegDelta != "" {
		extra += fmt.Sprintf("  svc/delegated:%s\n", sysIDDelegDelta)
	}
	if gcInfo != "" {
		extra += fmt.Sprintf("  gc cycles:%s\n", gcInfo)
	}
	if delegateInfo != "" {
		extra += fmt.Sprintf("  delegate stuck:%s\n", delegateInfo)
	}
	if uartDropped > 0 {
		extra += fmt.Sprintf("  uart-ring: dropped=%d\n", uartDropped)
	}
	// MAZ-201: delegate reply-gate rejections. Any nonzero value is a caught
	// would-have-been return-value corruption (or leaked retired page); the
	// paired [DLG:*] klog lines carry the per-event detail, but klog is
	// console-only once the soft-IRQ console is active, so the counters must
	// ride the serial-visible [status] line for soak grading.
	staleRejects := ksyscall.DelegateStaleReplyRejects.Load()
	genRejects := ksyscall.DelegateGenerationMismatchRejects.Load()
	retiredDrops := ksyscall.DelegateRetiredPageDrops.Load()
	badReleases := ksyscall.DelegateBadPageReleases.Load()
	if staleRejects+genRejects+retiredDrops+badReleases > 0 {
		extra += fmt.Sprintf("  replygate: stale=%d gen_mismatch=%d retired_drops=%d bad_release=%d\n",
			staleRejects, genRejects, retiredDrops, badReleases)
	}
	// MAZ-203: ring-consumer duplicate-delivery probes. Nonzero means the
	// uring consumer path retired an unexpected ring index (re-delivery of
	// consumed entries) or ran concurrently for one ring; per-event detail
	// is on the paired [URING:*] Criticalf lines.
	headAnomalies := ksyscall.UringHeadAnomalies.Load()
	concurrentRecv := ksyscall.UringConcurrentRecv.Load()
	if headAnomalies+concurrentRecv > 0 {
		extra += fmt.Sprintf("  uringring: head_anomaly=%d concurrent_recv=%d\n",
			headAnomalies, concurrentRecv)
	}
	// MAZ-204: publish→save race diagnostics.
	parkedWakes := atomic.LoadUint64(&parkedWakeApplied)
	readerDead := atomic.LoadUint64(&readerDeadCount)
	malformedReq := ksyscall.DelegateMalformedRequests.Load()
	ownWakes := atomic.LoadUint64(&ownWakeTaken)
	if readerDead+malformedReq+parkedWakes+ownWakes > 0 {
		extra += fmt.Sprintf("  maz204: parked=%d reader_dead=%d malformed_req=%d own=%d\n",
			parkedWakes, readerDead, malformedReq, ownWakes)
	}

	// MAZ-141: priority-wake counters (written from the IRQ-return path).
	// Surfaced here so pwake activity is observable; a fresh ring dump on
	// abnormal shepherd exit lives in pwake_trace_amd64.go. el1h/nog0 are the
	// ARM64-only block reasons (always 0 on amd64, which gates on svc instead).
	if pwChecked := atomic.LoadUint32(&dbgPWakeChecked); pwChecked > 0 {
		extra += fmt.Sprintf("  pwake: checked=%d switched=%d svc=%d noctx=%d el1h=%d nog0=%d\n",
			pwChecked, atomic.LoadUint32(&dbgPWakeSwitched),
			atomic.LoadUint32(&dbgPWakeSVC), atomic.LoadUint32(&dbgPWakeNoCtx),
			atomic.LoadUint32(&dbgPWakeEL1h), atomic.LoadUint32(&dbgPWakeNoG0))
	}

	klog.Criticalf("[status] ",
		"uptime=%ds syscalls=%d timer=%dHz ctx_switches=%d\n"+
			"  threads: running=%d ready=%d futex=%d sleep=%d softirq=%d uring=%d blk_io=%d delegate=%d\n"+
			"  yield: calls=%d switched=%d futex: wait=%d wake=%d pid_mismatch=%d\n"+
			"  memory: kernel_heap=%d_pages(%dMB) page_faults=%d\n"+
			"  blk: irqs=%d drained=%d emptyIRQ=%d cqe=%d missed=%d wakeOK=%d wakeLow=%d wakeNW=%d tmoBlkNE=%d emptySnap=%d/raw=%d/last=%d\n"+
			"  svc/shepherd:%s\n"+
			"  svc/sysid:%s\n"+
			"%s",
		uptimeSec, totalSVC, actualHz, tcs,
		nRunning, nReady, nFutex, nSleep, nSoftIRQ, nMailbox, nIOUring, nDelegate,
		yieldCalls, yieldSwitch, futexWait, futexWake, futexPIDMismatch,
		khPages, khMB, pageFaults,
		blkIRQs, blkDrained, blkEmpty, blkCQEW, blkCQEM, wakeOK, wakeLow, wakeNW, tmoBlkNE, blkEmptySnapped, blkEmptyRawIdx, blkEmptyLastIdx,
		svcDelta,
		sysIDDelta,
		extra,
	)
}

// KernelIdleLoop is the permanent idle loop for kernel thread 0 (m0/g0).
// Called from main() after all setup is complete and shepherd threads are on the
// ready queue. This function never returns.
//
// Thread 0 stays alive as a normal scheduled thread. The timer IRQ preempts it
// and context-switches to shepherd threads on the ready queue. When thread 0 gets
// scheduled back, it resumes here — processing deadlines and waiting for the
// next interrupt.
//
// LOCK DISCIPLINE: save DAIF → mask IRQs → acquire lock → process → release → restore → WFI
var dbgIdleCount uint64
var DbgFutexPIDMismatch uint64 // futex_wake: address matched but PID didn't
var wfiCount uint64
var trapReturnCount uint64
var dbgZeroProgressCount uint64
var dbgZeroProgressT0Count uint64 // zero-progress for TID 0 only (idle loop, expected)
var dbgZPLastTID uint64           // TID of last non-TID0 zero-progress thread
var dbgZPLastPC uint64            // PC of last non-TID0 zero-progress thread
var dbgZPLastPS uint64            // Processor state of last non-TID0 zero-progress thread
var dbgBadPC uint64               // DEBUG: kernel PC saved for userspace thread
// Timer preemption path diagnostics (written by exceptions_{arm64,riscv64}.s)
var dbgTimerEL0 uint64           // timer IRQ interrupted EL0 (userspace)
var dbgTimerSkipEL1h uint64      // skipped: EL1h (exception handler mode)
var dbgTimerSkipSVC uint64       // skipped: svcDepth > 0
var dbgTimerPreemptNotSet uint64 // reached check but NeedsThreadPreempt was 0
var dbgBadPS uint64
var dbgBadTID uint64
var dbgBadPCCount uint64
var dbgLastEL1hELR uint64  // ELR when timer skipped due to EL1h
var dbgLastEL1hSPSR uint64 // SPSR when timer skipped due to EL1h

// prevSVCCountBySID holds the previous epoch's per-SID SVC counts for delta computation.
// dbgDelegate10sLatch is a one-shot latch per TID for the "delegate blocked >10s"
// critical log. Set to 1 when the log fires; cleared when the delegate unblocks so
// a re-block on the same TID can fire again.
var dbgDelegate10sLatch [threadArraySize]uint8

var prevSVCCountBySID [32]uint64
var prevSID0Syscalls [256]uint64
var prevSysIDCounts [ksyscall.NumSyscallIDs]uint64
var prevSysIDDelegated [ksyscall.NumSyscallIDs]uint64
var dbgBoostAttempt uint64    // times boostThread0ForPendingWork was called
var dbgBoostSuccess uint64    // times boost succeeded (thread 0 was Ready)
var dbgBoostFailState uint64  // thread 0 state when boost failed (last value)
var dbgYieldMlocksSkip uint64 // SaveThread0AndYield skipped due to m.locks
var dbgYieldSleepPath uint64  // SaveThread0AndYield took deadline sleep path
var dbgYieldYieldPath uint64  // SaveThread0AndYield took normal yield path
var dbgYieldNoNext uint64     // SaveThread0AndYield found no ready thread

//go:noinline
func KernelIdleLoop() {
	for {
		dbgIdleCount++

		// Relay pending SVC work requests to worker goroutines.
		// Each Relay converts an atomic flag to a channel send.
		runShepherdKW.Relay()
		epollKW.Relay()
		uringConnectKW.Relay()
		cloneExecKW.Relay()

		// Reclaim pages of shepherds that died since the last iteration. Runs here
		// on thread 0's growable stack with no scheduler lock held, so the heavy
		// page-table walk can't deadlock the timer top-half (the bug that the old
		// reclaim-under-schedulerLock path caused). Drains promptly every iteration
		// so the deferred ring stays nearly empty.
		DrainDeferredCleanups()

		// NOTE: runtime.Gosched() was removed here. When Gosched runs Go's
		// internal goroutine scheduler, goroutines doing SVC sched_yield cause
		// OS-level context switches that save thread 0 inside a random goroutine.
		// When thread 0 resumes, it's in that goroutine — not the idle loop —
		// and the dispatch calls above are never reached again.
		// Without Gosched, thread 0 is always saved inside this loop (by timer
		// preemption or YieldToReadyThread). When restored, it resumes here
		// and reaches the dispatch calls on the next iteration.
		// Bottom-half goroutines get CPU time via Go's async preemption or
		// when they're woken by channel sends and scheduled by the runtime.

		// Bridge IRQ flags to bottom-half channels.
		// IRQ handlers set atomic flags; we convert them to channel sends
		// so the channel-based bottom-half goroutines wake up.
		if atomic.SwapUint32(&uartRxPending, 0) == 1 {
			select {
			case uartRxEventChan <- struct{}{}:
			default:
			}
		}
		if atomic.SwapUint32(&DeadlinePending, 0) == 1 {
			select {
			case deadlineEventChan <- struct{}{}:
			default:
			}
		}
		if atomic.SwapUint32(&kmem.PageTrackingPending, 0) == 1 {
			select {
			case pageTrackingEventChan <- struct{}{}:
			default:
			}
		}
		// Flush any pending console ring data to userspace.
		if softIRQConsole != nil {
			softIRQConsole.CheckPendingWake()
		}

		// Time attribute updates are now driven by TopHalfTickTimeUpdate in
		// ProcessDeadlinesTopHalf (timer ISR, 10Hz). The idle loop no longer
		// writes time attributes — doing so here would double-fire dirty
		// propagation and exceed the intended 10Hz cadence.

		// Periodic A/D bit scan. Clears hardware Accessed bits on all mapped
		// userspace pages and propagates Dirty state into PageDescriptors.
		// This is the "clock" algorithm reference-bit sweep — foundation for
		// page replacement.
		//
		// GATED OFF by default (MAZ-171, config ad_scan_enabled): with swap
		// I/O stubs-only the sweep has no consumer, and measurement showed it
		// consuming ~49 points of a host core (96.7% -> 48.0% steady state
		// with the sweep off) while keeping thread 0 perpetually runnable so
		// the machine never idled. Flip the config on when Stage-5 page
		// replacement lands — and make the sweep table-direct first (walk
		// each L3 table once, clear A bits through the PTE pointer in hand)
		// rather than re-enabling this per-VA form.
		//
		// scanTimerCount is incremented in ProcessDeadlinesTopHalf (called
		// from the timer top-half), i.e. once per kernel tick. The sweep
		// interval is expressed in wall-clock terms and derived from the
		// tick rate (MAZ-172 discipline — the old literal 300 silently
		// meant 0.9 s at 330 Hz and 1.8 s at 165 Hz).
		if adScanEnabled {
			const scanIntervalMs = 900
			// Floor 1 (the same guard every derived tick count in
			// kirq.InitPreemptConfig carries): a tick rate below ~2 Hz would
			// truncate to 0 and make the sweep fire on every iteration.
			scanIntervalTicks := kirq.KernelTickRate * scanIntervalMs / 1000
			if scanIntervalTicks < 1 {
				scanIntervalTicks = 1
			}
			currentTick := atomic.LoadUint64(&scanTimerCount)
			if currentTick-scanLastTick >= scanIntervalTicks {
				scanLastTick = currentTick
				proc.Shepherds.ForEach(func(p *proc.Shepherd) bool {
					kmem.ScanAccessedBits(p.PID)
					return true
				})
			}
		}

		// Process deadlines with IRQs disabled (critical section)
		savedDAIF := SaveAndDisableIRQs()
		schedulerLock.Lock()
		ProcessDeadlines()
		processStaticDeadlinesSchedLockHeld()
		hasReady := hasAnyReadyThreads()

		schedulerLock.Unlock()
		RestoreIRQs(savedDAIF)

		if hasReady {
			// A thread is ready — yield to it with a deadline-based sleep.
			// Instead of putting thread 0 at the back of the ready queue
			// (which means waiting behind all shepherd threads for up to
			// N*100ms), we sleep with a deadline set to one preemption
			// interval in the future. The timer ISR wakes thread 0 when
			// the deadline fires, giving precise scheduling independent of
			// how many shepherds are active.
			thread0PendingDeadline = kirq.ReadCounterValue() + kirq.ThreadPreemptTicks
			YieldToReadyThread()
			// Resumed from deadline — loop back to process deadlines and
			// update time attributes.
			continue
		}

		// No ready threads — wait for an interrupt (timer tick, etc.)
		// IRQs MUST be enabled for WFI so the timer interrupt can fire
		//
		// Before sleeping, nudge the linux shepherd to flush any pending write
		// buffers. Fire-and-forget: no response, no blocking. If the ring is
		// full (shepherd busy) KernelWriteToRing drops the message silently.
		if linuxSID := ksyscall.LinuxDelegateSID(); linuxSID >= 0 {
			hintMsg := ipc.EncodeIdleFlushHint()
			KernelWriteToRing(linuxSID, &hintMsg)
		}
		wfiCount++
		EnableIRQs()
		WaitForInterrupt()
	}
}

// SaveThread0AndYield saves thread 0 (the current kernel thread) to the ready
// queue and picks the next ready thread to run. Called from YieldToReadyThread
// assembly after it has saved all registers into thread 0's ThreadContext.
//
// Returns the context pointer of the next thread (for ERET), or 0 if no thread
// is available (caller should just return normally).
//
// The assembly sets thread 0's ELR to its return address and SPSR to EL1t (0x4),
// so when thread 0 is scheduled back via timer preemption, it resumes at the
// instruction after the YieldToReadyThread call.
//
//go:nosplit
//go:noinline
func SaveThread0AndYield() uint64 {
	// VIOLATION DETECTOR: yielding (a context switch) while schedulerLock is held
	// is illegal — it leaves the lock owned by a descheduled thread and re-enables
	// IRQs/preemption inside a scheduler critical section. This is the root cause
	// behind the teardown deadlocks (klog under the lock → console flush → here).
	// Report it loudly (non-yielding raw UART) with the caller's return address so
	// the offending under-lock call site can be identified.
	if schedulerLock.IsLocked() {
		serial.RawUARTPuts("[SCHEDLK-VIOLATION] yield under schedulerLock\r\n")
	}

	// The caller's request: a deadline to sleep until (KernelBlockSleep) and
	// the state to block in. Taken here, before any return: left behind by the
	// m.locks return below, they would be applied to the next plain yield of
	// whichever kernel thread came first. The assembly has masked interrupts.
	deadline := thread0PendingDeadline
	thread0PendingDeadline = 0
	blockState := pendingYieldBlockState
	pendingYieldBlockState = 0

	// Check m.locks — do not yield if the Go runtime is in a critical section
	// (e.g., lock2, mallocgc). Yielding with locks held causes expensive
	// context switches that prevent forward progress during early boot.
	// Without this check, the futex overlay's yield-after-spin triggers
	// full save/restore cycles even though the thread should just retry.
	gmOff := kirq.PreemptGMOffset
	mLocksOff := kirq.PreemptMLocksOffset
	if gmOff != 0 || mLocksOff != 0 { // offsets initialized
		gRaw := GetGRegister()
		if gRaw != 0 {
			mPtr := *(*uintptr)(unsafe.Pointer(uintptr(gRaw) + gmOff))
			if mPtr != 0 {
				locks := *(*int32)(unsafe.Pointer(mPtr + mLocksOff))
				if locks != 0 {
					atomic.AddUint64(&dbgYieldMlocksSkip, 1)
					return 0
				}
			}
		}
	}

	savedDAIF := SaveAndDisableIRQs()
	schedulerLock.Lock()

	t0 := GetCurrentThread()
	if t0 == nil {
		schedulerLock.Unlock()
		RestoreIRQs(savedDAIF)
		return 0
	}

	if deadline != 0 {
		// Sleep mode: add deadline and put thread 0 to sleep.
		// The timer ISR will wake us when the deadline fires.
		atomic.AddUint64(&dbgYieldSleepPath, 1)
		staticDeadlineQueue.Remove(int16(t0.TID))
		staticDeadlineQueue.Insert(int16(t0.TID), deadline)
		pluckFromAllQueues(t0.TID)
		// MAZ-204 handshake, MAZ-279: this thread's context IS saved.
		// YieldToReadyThread stored every register into the ThreadContext
		// before it called this function, with interrupts masked since before
		// the first store so that no preemption overwrites them, and no other
		// save follows: the
		// assembly ERETs to the next thread without going through
		// doContextSwitchImpl, the only other place that stores 1. So this
		// path stores 1 itself. It used to store 0, like the SVC block
		// paths whose save is still to come; the 0 then stayed, and every
		// wake of the yielding thread (the deadline below, the drain of the
		// console ring) was recorded as pending and never applied. Thread 0
		// slept until some thread blocked with nothing else ready, and a
		// thread 0 parked on the console ring was never woken at all.
		//
		// A pending wake still recorded here is stale: it was meant for an
		// earlier block that ended another way. Applied at a later context
		// save it would ready the thread in the middle of an unrelated block.
		//
		// The handshake is not weakened: publishing the block state with
		// the context already saved is what the plain-yield branch below
		// has always done when it marks the thread Ready.
		atomic.StoreUint32(&t0.ContextSaved, 1)
		atomic.StoreUint32(&t0.PendingWakeKind, WakeKindNone)
		if blockState == 0 {
			t0.State = ThreadSleeping
			sleepingQueue.PushNoDuplicate(t0.TID)
		} else {
			// Custom block state (e.g. ThreadBlockedKernelRingPush). The
			// thread lives on the static deadline queue only; the wake
			// path (drain hook or deadline expiry) flips state and pushes
			// it back onto a ready queue.
			t0.State = blockState
			if blockState == ThreadBlockedKernelRingPush {
				atomic.StoreInt32(&kernelRingPushBlockerTID, int32(t0.TID))
				pushBlockerThreadPtr = uintptr(unsafe.Pointer(t0))
				atomic.StoreUint32(&pushBlockerDeadlineExpired, 0)
			}
		}
	} else {
		// Normal yield: thread 0 goes to back of ready queue.
		atomic.AddUint64(&dbgYieldYieldPath, 1)
		t0.State = ThreadReady
		pluckFromAllQueues(t0.TID)
		GetPerCPU().LocalReadyQueue.PushNoDuplicate(t0.TID)
	}

	// Update tick accounting for thread 0
	currentTime := kirq.ReadCounterValue()
	if t0.TicksStartedRunning != 0 {
		t0.TotalTicksRunning += currentTime - t0.TicksStartedRunning
	}
	t0.TicksStartedRunning = 0

	// Find next ready thread (prefer a shepherd, not kernel)
	next := findReadyThreadPreferDifferentShepherdSchedLockHeld(t0.PID)
	if next == nil {
		// No thread available — continue running thread 0.
		// If we were in sleep mode, undo the sleep state: remove from
		// sleepingQueue and cancel the deadline we just added.
		atomic.AddUint64(&dbgYieldNoNext, 1)
		if deadline != 0 {
			sleepingQueue.Pluck(t0.TID)
			staticDeadlineQueue.Remove(int16(t0.TID))
			if blockState == ThreadBlockedKernelRingPush {
				atomic.StoreInt32(&kernelRingPushBlockerTID, 0)
				pushBlockerThreadPtr = 0
			}
		} else {
			// Normal yield: remove from ready queue (we just pushed it).
			GetPerCPU().LocalReadyQueue.Pluck(t0.TID)
		}
		t0.State = ThreadRunning
		t0.TicksStartedRunning = currentTime
		schedulerLock.Unlock()
		RestoreIRQs(savedDAIF)
		return 0
	}

	// Shepherd-level tick accounting: stop old shepherd, start new shepherd
	if next.PID != t0.PID {
		oldShepherd := proc.FindShepherdBySID(t0.PID)
		if oldShepherd != nil && oldShepherd.TicksStartedRunning != 0 {
			oldShepherd.TotalTicksRunning += currentTime - oldShepherd.TicksStartedRunning
			oldShepherd.TicksStartedRunning = 0
		}
		newShepherd := proc.FindShepherdBySID(next.PID)
		if newShepherd != nil {
			newShepherd.TicksStartedRunning = currentTime
		}
	}

	// Switch current thread to the new one (updates both per-CPU and global)
	SetCurrentThreadGlobal(next)
	next.State = ThreadRunning
	next.StartTick = currentTime
	next.ThreadPreemptDeadline = currentTime + kirq.ThreadPreemptTicks
	next.PreemptElapsed = 0
	next.TicksStartedRunning = currentTime

	// Switch TTBR0 if needed for userspace thread
	if next.PageTableL0PA != 0 && next.PageTableL0PA != t0.PageTableL0PA {
		kmem.SwitchTTBR0WithASID(next.PageTableL0PA, uint16(next.PID))
	}

	// Save info for debug output (before unlock to ensure we have valid data)
	debugCPU := GetCPUID()
	debugTID := next.TID
	debugPID := next.PID
	debugStolenFrom := next.StolenFromCPU
	next.StolenFromCPU = -1 // Clear after reading

	schedulerLock.Unlock()
	// Don't restore DAIF — ERET will restore from SPSR
	_ = savedDAIF

	// Debug output after lock release (safe to call non-nosplit functions)
	if debugStolenFrom >= 0 {
		smpDebugPrintSteal(debugCPU, debugTID, uint64(debugStolenFrom))
	}
	smpDebugPrintRun(debugCPU, debugTID, debugPID)

	if badResumeRIP(next) {
		badResumeHalt(next, "yield")
	}

	// Deliver pending signals before ERET to this thread.
	if next.PendingSignals != 0 && next.InSignalHandler == 0 {
		deliverSignalHook(next)
	}

	return uint64(uintptr(unsafe.Pointer(&next.Context)))
}

// recordVforkParent records a (parent-TID, reserved-PID) linkage placeholder.
// BackfillTransientID fills in the transient TID later, once it is allocated.
// Returns true on success, false if the table is full (>16 concurrent vforks).
//
//go:nosplit
func recordVforkParent(parentTID ThreadId, reservedPID proc.ShepherdId) bool {
	return vfork.Record(int16(parentTID), reservedPID)
}

// lookupVforkParent retrieves the parent TID and reserved PID for a transient TID.
// Returns 0, 0 if not found.
//
//go:nosplit
//go:linkname lookupVforkParent mazzy/kmazarin/ksyscall.lookupVforkParent
func lookupVforkParent(transientTID ThreadId) (parentTID ThreadId, reservedPID proc.ShepherdId) {
	p, pid := vfork.Lookup(int16(transientTID))
	return ThreadId(p), pid
}

// clearVforkParent clears a transient TID's linkage entry after wake or abort.
//
//go:nosplit
func clearVforkParent(transientTID ThreadId) {
	vfork.Clear(int16(transientTID))
}

// ReserveChildPID acquires a shepherd PID from the allocator for the child of a vfork.
// Called at clone time (before the child shepherd is created) to reserve the PID.
// Returns the reserved PID, or 0 if allocation fails.
//
// The returned PID will later be adopted by CreateCloneExecThread (clone_exec path)
// or released back to the allocator on failure/abort.
//
//go:nosplit
//go:linkname ReserveChildPID mazzy/kmazarin/ksyscall.ReserveChildPID
func ReserveChildPID() proc.ShepherdId {
	// shepherdIdAllocator is scheduler-lock protected (it's the same allocator
	// createCloneExecThreadImpl uses under the lock). Alloc is a non-atomic cursor
	// scan, so take schedulerLock + mask IRQs to stay race-free against a concurrent
	// shepherd create/teardown (and SMP). Not called with the lock already held —
	// this runs from the SyscallClone SVC path before CloneVforkThread locks.
	savedDAIF := SaveAndDisableIRQs()
	schedulerLock.Lock()
	pid, err := shepherdIdAllocator.Alloc()
	schedulerLock.Unlock()
	RestoreIRQs(savedDAIF)
	if err != nil {
		// PID space exhausted — return 0 (no PID), per this function's
		// documented "returns 0 if allocation fails" contract.
		return 0
	}
	return pid
}

// ReleaseChildPID returns a reserved PID back to the allocator on failure/abort.
//
//go:nosplit
//go:linkname ReleaseChildPID mazzy/kmazarin/ksyscall.ReleaseChildPID
func ReleaseChildPID(pid proc.ShepherdId) {
	savedDAIF := SaveAndDisableIRQs()
	schedulerLock.Lock()
	shepherdIdAllocator.Free(pid)
	schedulerLock.Unlock()
	RestoreIRQs(savedDAIF)
}

// GetVforkReservedPIDForTID retrieves the reserved PID for the given kernel TID.
// Called by SyscallCloneExec using the CallerTID from the params blob (the TID
// of the transient vfork thread that issued execve to the linux dispatcher).
// Returns 0 if tid is not a known transient vfork thread (non-vfork call).
//
//go:nosplit
//go:linkname GetVforkReservedPIDForTID mazzy/kmazarin/ksyscall.GetVforkReservedPIDForTID
func GetVforkReservedPIDForTID(tid int16) proc.ShepherdId {
	_, reservedPID := lookupVforkParent(ThreadId(tid))
	return reservedPID
}

// IsTransientVforkThread reports whether the current thread is a transient vfork
// child (spawned by CloneVforkThread). Uses VforkTransient — not InCloneSetup,
// which is set for ALL clone children. Used by SyscallExitGroup to reap the
// transient without killing the parent shepherd (they share a PID).
//
//go:nosplit
//go:linkname IsTransientVforkThread mazzy/kmazarin/ksyscall.IsTransientVforkThread
func IsTransientVforkThread() bool {
	t := GetCurrentThread()
	if t == nil {
		return false
	}
	return t.VforkTransient == 1
}

// ReapVforkTransient terminates a transient vfork thread from outside its own SVC
// context. Called by the linux dispatcher shepherd after a successful vfork execve
// so the transient thread never returns to userspace and writes errno=0 to the errpipe.
// The transient thread is currently blocked (delegate wait); we mark it Exited and
// release its TID/slot. Returns true if the thread was reaped, false if not found or
// not a transient vfork thread.
//
//go:linkname ReapVforkTransient mazzy/kmazarin/ksyscall.ReapVforkTransient
func ReapVforkTransient(tid int16) bool {
	savedDAIF := SaveAndDisableIRQs()
	schedulerLock.Lock()

	t := threadLookupByTID(int32(tid))
	if t == nil || t.VforkTransient != 1 {
		schedulerLock.Unlock()
		RestoreIRQs(savedDAIF)
		return false
	}

	t.State = ThreadExited
	pluckFromAllQueues(t.TID)
	clearVforkParent(t.TID)
	releaseUserThreadId(t.TID)
	threadList.Release(int(threadToIdx(t)))
	// Do NOT touch shepherd thread count — transient shares parent's PID and
	// CloneVforkThread never incremented the count (mirrors threadExitImpl comment).

	schedulerLock.Unlock()
	RestoreIRQs(savedDAIF)
	return true
}

// CloneThread creates a new thread for Go runtime's clone syscall.
// Uses static allocation - NO heap allocation.
//
// CRITICAL SECTION: Modifies threadList, nextTID, the ready queue. Protected by both
// DAIF and schedulerLock for multi-core safety.
//
//go:nosplit
//go:noinline
func CloneThread(sf *SchedulerFunc, stack, returnAddr, spsr, mp, gp, fn uint64) int16 {
	// Lazy initialization
	if !threadsInitialized {
		InitThreads()
	}

	// BEGIN CRITICAL SECTION - protect thread allocation and state
	var savedDAIF uint64
	if sf != nil {
		savedDAIF = sf.DisableAndSaveDAIF()
	} else {
		savedDAIF = SaveAndDisableIRQs()
	}
	schedulerLock.Lock()

	// First, get the parent thread to determine if this is a kernel or userspace thread
	parent := GetCurrentThread()

	// Determine if this is a kernel thread (parent PID == 0, the kernel shepherd)
	isKernel := parent != nil && parent.PID == 0

	// Acquire thread ID and slot from appropriate allocator
	var tid ThreadId
	var t *Thread
	if isKernel {
		// Kernel threads use reserved slots (TID matches slot index)
		tid = AcquireKernelThreadId() // Sequential kernel IDs (0..ReservedKernelThreads-1)
		t = threadList.ReservedGet(int(tid))
		if t == nil {
			schedulerLock.Unlock()
			if sf != nil {
				sf.EnableAndRestoreDAIF(savedDAIF)
			} else {
				RestoreIRQs(savedDAIF)
			}
			panic("kernel thread slot not available")
		}
		threadList.ReservedSet(int(tid))
	} else {
		// Userspace threads use normal allocation (monotonic IDs).
		// The Go runtime parks idle Ms via futex_wait; they accumulate but
		// are reused when work becomes available. We do NOT reap them because
		// the runtime expects parked M's to stay alive - it doesn't check
		// futex_wake return values and would have inconsistent scheduler state.
		tid = threadIdAllocator.Acquire()
		_, t = threadList.Allocate()
	}

	// Fill in thread context (via pointer)
	t.TID = tid // Unique ID from appropriate allocator
	// CRITICAL: Set state to Running, NOT Ready!
	// This thread will run immediately via SetSyscallSwitchTarget.
	// DoContextSwitch will handle putting the parent (A) on ready queue.
	t.State = ThreadRunning
	t.FutexAddr = 0
	t.MPtr = mp
	t.GPtr = gp
	t.EntryFunc = fn
	var currentTick uint64
	if sf != nil {
		currentTick = sf.CurrentTime(0)
	} else {
		currentTick = ds.CurrentTime(0)
	}
	t.StartTick = currentTick
	t.ThreadPreemptDeadline = currentTick + kirq.ThreadPreemptTicks
	t.PreemptElapsed = 0                // Fresh thread, no elapsed time yet
	t.TotalTicksRunning = 0             // Fresh thread, no accumulated runtime yet
	t.TicksStartedRunning = currentTick // Thread runs immediately (State = Running)

	// CRITICAL: Set InCloneSetup to protect the clone child during setup.
	// The child must read fn/gp/mp from the stack before any preemption.
	// This flag will be cleared on the child's first syscall.
	t.InCloneSetup = 1
	t.VforkTransient = 0 // Clear in case this slot was reused from a vfork transient (MAZ-127)

	// CRITICAL: Inherit page table and shepherd ID from parent thread!
	// Without this, cloned threads have PageTableL0PA=0 and won't
	// get TTBR0 switched when scheduled, causing page faults.
	// PID (shepherd ID) is used as ASID for TLB tagging.
	if parent != nil {
		t.PageTableL0PA = parent.PageTableL0PA
		t.PID = parent.PID

		// Increment shepherd's thread count for userspace threads (PID > 0)
		if parent.PID > 0 {
			if shepherd := proc.FindShepherdBySID(parent.PID); shepherd != nil {
				shepherd.ThreadCount++
			}
		}
	}

	// Capture gsignal stack bounds for signal delivery.
	// Path: m → m.gsignal → gsignal.stack.hi / gsignal.stack.lo
	// Use safe accessors — direct dereference fails on RISC-V (SUM=0).
	if t.MPtr != 0 {
		mPtr := uintptr(t.MPtr)
		gsignalVal, ok := kmem.ReadUserUint64(mPtr + kirq.PreemptMGsignalOffset)
		gsignalPtr := uintptr(gsignalVal)
		if ok && gsignalPtr != 0 {
			stackHiVal, ok1 := kmem.ReadUserUint64(gsignalPtr + kirq.PreemptStackHiOffset)
			stackLoVal, ok2 := kmem.ReadUserUint64(gsignalPtr + kirq.PreemptStackLoOffset)
			if ok1 && ok2 {
				t.SignalSP = stackHiVal // Stack grows down
				t.SignalStackBase = stackLoVal
				t.SignalStackSize = stackHiVal - stackLoVal
			}
		}
	}

	// Set HomeCPU to current CPU for cache locality.
	// Cloned threads will prefer to run on the CPU that created them.
	t.HomeCPU = int8(GetCPUID())
	t.StolenFromCPU = -1

	// DO NOT add to ready queue - this thread runs immediately!
	// The parent thread (A) will be added to ready queue by DoContextSwitch.

	// Set up initial context for cloned thread (B)
	// CRITICAL: Child must "return" from clone syscall into clone.abi0!
	// Go runtime's clone.abi0 code after SVC expects:
	//   - x0 = 0 (child TID)
	//   - ELR = returnAddr (instruction after SVC in clone.abi0)
	//   - SP = new stack (with fn/gp/mp already pushed by parent)
	// clone.abi0 then loads fn/gp/mp from stack and calls the entry function.
	// Setting ELR = fn directly SKIPS this setup code, causing crashes!
	t.Context.SetupForCloneChild(stack, returnAddr, gp, spsr)

	// Signal that doContextSwitchImpl should copy the parent's full register
	// state to this child. SetupForCloneChild only sets X0, X28, SP, ELR, SPSR;
	// the remaining registers (X1-X27, X29, X30) must come from the parent's
	// exception frame, which is saved by SaveContextFromFrame in doContextSwitchImpl.
	t.CloneNeedsParentRegs = 1

	if sf != nil && sf.StateCheck != nil {
		sf.StateCheck("clone-thread-created")
	}

	// END CRITICAL SECTION
	schedulerLock.Unlock()
	if sf != nil {
		sf.EnableAndRestoreDAIF(savedDAIF)
	} else {
		RestoreIRQs(savedDAIF)
	}

	// CRITICAL: Tell the syscall return path to switch to this new thread!
	// After SyscallDispatch returns, assembly will:
	// 1. Call GetSyscallSwitchTarget() - returns B's context pointer
	// 2. Call DoContextSwitch(framePtr, B's context):
	//    - Saves A's context from exception frame (including X0 = this TID)
	//    - Marks A as Ready, adds A to ready queue
	//    - Sets CurrentThread = B
	// 3. Copy B's context to exception frame
	// 4. ERET to B (starts at fn with new stack)
	//
	// This ensures B runs immediately and A gets fair CPU scheduling.
	SetSyscallSwitchTarget(uintptr(unsafe.Pointer(&t.Context)))

	// Return TID - this becomes A's return value when A eventually runs.
	// The exception frame's X0 will be set to this value, then saved to A's
	// context when DoContextSwitch runs.
	return int16(tid)
}

// CloneVforkThread implements kernel-emulated vfork: spawns a transient child-context
// thread and suspends the parent (D1/D2 from MAZ-127 design).
//
// The transient child runs the Go child block (dup3/close/fcntl/chdir/execve);
// the parent is parked in ThreadBlockedKernelWork state awaiting the child's
// execve to wake it with the child PID (or an errno on failure/abort).
//
// Returns the transient thread's TID (for internal bookkeeping), or a negative errno
// on failure (e.g. no free transient slots, table exhausted).
//
//go:linkname CloneVforkThread mazzy/kmazarin/ksyscall.CloneVforkThread
//go:nosplit
//go:noinline
func CloneVforkThread(stack, returnAddr, spsr uint64, parentTID ThreadId, reservedPID proc.ShepherdId) int16 {
	// Lazy initialization
	if !threadsInitialized {
		InitThreads()
	}

	// BEGIN CRITICAL SECTION - protect thread allocation and state
	savedDAIF := SaveAndDisableIRQs()
	schedulerLock.Lock()

	// Get the parent thread (the vfork caller)
	parent := GetCurrentThread()
	if parent == nil {
		schedulerLock.Unlock()
		RestoreIRQs(savedDAIF)
		return -14 // EFAULT - should never happen
	}

	// Record vfork parent linkage BEFORE spawning transient thread.
	// This is critical: if the linkage allocation fails, we abort cleanly
	// before modifying any thread state.
	if !recordVforkParent(parentTID, reservedPID) {
		// Table exhausted — rare, but fail cleanly
		schedulerLock.Unlock()
		RestoreIRQs(savedDAIF)
		return -11 // EAGAIN - too many concurrent vforks
	}

	// Acquire transient thread ID and slot
	transientTID := threadIdAllocator.Acquire()
	if transientTID == 0 {
		vfork.ClearByParent(int16(parentTID))
		schedulerLock.Unlock()
		RestoreIRQs(savedDAIF)
		return -11 // EAGAIN — TID allocator exhausted
	}
	_, t := threadList.Allocate()
	if t == nil {
		threadIdAllocator.Release(transientTID)
		vfork.ClearByParent(int16(parentTID))
		schedulerLock.Unlock()
		RestoreIRQs(savedDAIF)
		return -11 // EAGAIN — thread slot table full
	}

	// Fill in transient context (via pointer)
	t.TID = transientTID
	t.State = ThreadRunning // Will run immediately via SetSyscallSwitchTarget
	t.FutexAddr = 0
	t.MPtr = 0           // Transient has no M (g-less, vfork child discipline)
	t.GPtr = 0           // g-less
	t.EntryFunc = 0      // No entry func; resume at clone return PC
	t.InCloneSetup = 1   // Protect the child during setup syscalls
	t.VforkTransient = 1 // Mark as vfork transient for SyscallExitGroup
	t.PageTableL0PA = parent.PageTableL0PA
	t.PID = parent.PID // Same shepherd (CLONE_VM, shared address space)

	// Inherit CPU locality from parent
	t.HomeCPU = int8(GetCPUID())
	t.StolenFromCPU = -1

	// Set up startup time
	currentTick := ds.CurrentTime(0)
	t.StartTick = currentTick
	t.ThreadPreemptDeadline = currentTick + kirq.ThreadPreemptTicks
	t.PreemptElapsed = 0
	t.TicksStartedRunning = currentTick
	t.TotalTicksRunning = 0

	// DO NOT add transient to ready queue — it runs immediately via SetSyscallSwitchTarget.

	// Set up context: child "returns" from clone with x0=0, same PC as parent
	t.Context.SetupForCloneChild(stack, returnAddr, 0, spsr)
	t.CloneNeedsParentRegs = 1 // Copy parent's full registers to transient

	// NOW update the vfork linkage with the transient TID
	vfork.BackfillTransientID(int16(parentTID), int16(transientTID))

	// Suspend the PARENT: mark it as blocked on the child's execve
	parent.State = ThreadBlockedKernelWork
	atomic.StoreUint32(&parent.ContextSaved, 0) // MAZ-204
	parent.FutexAddr = 0                        // Not a futex; just a kernel-work-blocked marker

	// Set the syscall switch target to the TRANSIENT thread
	SetSyscallSwitchTarget(uintptr(unsafe.Pointer(&t.Context)))

	// END CRITICAL SECTION
	schedulerLock.Unlock()
	RestoreIRQs(savedDAIF)

	// Return transient TID (internal bookkeeping; doesn't become a user-visible value)
	return int16(transientTID)
}

// ThreadExit marks a thread as exited and releases its slot.
// Releases both the unique TID and the slot index for reuse.
//
//go:nosplit
func ThreadExit() uintptr {
	return threadExitImpl(&NormalSchedulerFunc)
}

// threadExitImpl is the internal implementation with sf for testing
//
//go:nosplit
func threadExitImpl(sf *SchedulerFunc) uintptr {
	t := GetCurrentThread()
	if t == nil {
		return 0 // No current thread
	}

	// BEGIN CRITICAL SECTION
	savedDAIF := sf.DisableAndSaveDAIF()
	schedulerLock.Lock()

	// Mark as exited
	t.State = ThreadExited
	// Try to pluck from ready queue (may not be there)
	pluckFromAllQueues(t.TID)

	// Release unique thread ID back to allocator (retiring any in-flight
	// delegate slot first — MAZ-179).
	releaseUserThreadId(t.TID)

	// Release thread slot
	threadList.Release(int(threadToIdx(t)))

	// Decrement shepherd thread count and release shepherd if this was the last thread.
	//
	// MAZ-127: a vfork transient shares the parent shepherd's PID (CLONE_VM) but is
	// NOT a real thread of that shepherd — CloneVforkThread never incremented the
	// parent's ThreadCount. Running the teardown below for a transient would
	// decrement the live parent's count to 0 and release the parent shepherd
	// (freeing its still-mapped pages, then re-entering schedulerLock via
	// CleanupShepherdPages → klog → console-yield → SaveThread0AndYield → deadlock).
	// The transient reaps only its own thread slot/TID (done above); the shared
	// shepherd belongs to the parent, which is still alive and about to be woken.
	exitingPID := t.PID
	if t.PID > 0 && t.VforkTransient != 1 {
		if shepherd := proc.FindShepherdBySID(t.PID); shepherd != nil {
			shepherd.ThreadCount--
			if shepherd.ThreadCount <= 0 {
				// Last thread of this shepherd - release the shepherd
				releaseShepherdSchedLockHeld(exitingPID, false)
			}
		}
	}

	// Find next ready thread, preferring a different shepherd for fairness
	next := findReadyThreadPreferDifferentShepherdSchedLockHeld(exitingPID)
	if next == nil {
		if sf.StateCheck != nil {
			sf.StateCheck("thread-exit-no-next")
		}
		schedulerLock.Unlock()
		sf.EnableAndRestoreDAIF(savedDAIF)
		return 0 // No threads remain
	}

	// DO NOT call SetCurrentThreadGlobal(next) here!
	// CurrentThread still points to the dying thread. This is intentional:
	// the SVC return path will call DoContextSwitch, which:
	// 1. Calls SaveContextFromFrame on the dying thread (harmless — slot released)
	// 2. Calls SetCurrentThreadGlobal(newThread) to complete the transition
	// If we set CurrentThread here, DoContextSwitch would save the dying thread's
	// exception frame into the NEW thread's context (corrupting its registers and SPSR).
	// doContextSwitchImpl handles all scheduling state (State, StartTick, etc.).

	if sf.StateCheck != nil {
		sf.StateCheck("thread-exit-switch")
	}

	schedulerLock.Unlock()
	sf.EnableAndRestoreDAIF(savedDAIF)

	return uintptr(unsafe.Pointer(&next.Context))
}

// threadExitInternal is the ABI0-compatible wrapper around threadExitImpl.
// Called from exception handler assembly via ThreadExitAsm stub.
// Returns uint64 (pointer to next ThreadContext, or 0 if no threads left).
//
//go:nosplit
func threadExitInternal() uint64 {
	return uint64(threadExitImpl(&NormalSchedulerFunc))
}

// DeferredCleanupEntry holds state for deferred shepherd page reclamation.
// ALL shepherd deaths defer page reclamation here now (not just the in-flight
// delegate case): CleanupShepherdPages walks the whole page table freeing every
// leaf + PT page, which is heavy, non-nosplit (it grows the stack), and must NOT
// run under schedulerLock on the non-growable exception stack — doing so risks a
// morestack-in-critical-section that re-opens preemption and deadlocks the timer
// top-half against schedulerLock. Instead the death path records L0PA here (O(1),
// under the lock) and the actual reclamation runs later on thread 0's growable,
// lockless idle-loop stack via CleanupShepherdPages(freeLeaves=true).
//
// NeedsAck distinguishes the two drain triggers:
//   - NeedsAck=true: the dying shepherd had in-flight delegate DMA as CALLER, so
//     its pages cannot be freed until the handler (linux shepherd) ACKs via
//     SysDeathAck → CompleteDeferredCleanup. (The pre-existing two-phase case.)
//   - NeedsAck=false: an ordinary death — drainable immediately by thread 0's
//     idle loop (DrainDeferredCleanups). This is the common path.
type DeferredCleanupEntry struct {
	InUse    bool
	NeedsAck bool
	SID      ShepherdId
	L0PA     uintptr
}

// deferredCleanups holds deferred page cleanup entries. Free slots have
// InUse=false; appendDeferredCleanup scans linearly for a free slot.
var deferredCleanups [proc.MaxLiveShepherds]DeferredCleanupEntry

// deferredRingFullCount counts how many times the deferred-cleanup ring was full
// at a death (forcing the inline last-resort reclaim under schedulerLock). Bumped
// non-yieldingly under the lock; emitted off-lock by DrainDeferredCleanups. Should
// stay 0 in practice — a nonzero value means thread 0's drain is being starved.
var deferredRingFullCount uint32

// appendDeferredCleanup stores entry in the first free slot of deferredCleanups.
// Returns false if the ring is full (all proc.MaxLiveShepherds=256 slots in use),
// so the caller can fall back to synchronous reclamation rather than dropping the
// pages on the floor. A full ring means 256 deaths piled up un-drained — only
// possible if thread 0 never reached its idle loop across that many deaths, which
// the single-CPU serialization of exit_group + per-iteration drain makes
// effectively unreachable.
//
//go:nosplit
func appendDeferredCleanup(entry DeferredCleanupEntry) bool {
	for i := range deferredCleanups {
		if !deferredCleanups[i].InUse {
			deferredCleanups[i] = entry
			return true
		}
	}
	return false
}

// CompleteDeferredCleanup is called from SyscallDeathAck when the linux shepherd
// has drained all in-flight I/O for a dead shepherd. Frees the dead shepherd's
// pages and cleans up any remaining delegate call entries as a safety net.
func CompleteDeferredCleanup(deadSID int16) {
	for i := range deferredCleanups {
		e := &deferredCleanups[i]
		if !e.InUse || int16(e.SID) != deadSID {
			continue
		}
		// Safety net: reclaim any delegate call entries that SyscallReply didn't clear.
		ksyscall.CleanupRemainingDelegateCallsForCaller(deadSID)
		// Free all the dead shepherd's pages. freeLeaves=true causes Phase 2 to
		// walk L3 entries and free leaf pages (Spans is empty in deferred path).
		var emptySpans proc.LockedSpanGroup
		kmem.CleanupShepherdPages(e.SID, &emptySpans, e.L0PA, true)
		e.InUse = false
		return
	}
}

// DrainDeferredCleanups reclaims all NeedsAck=false deferred entries — the
// ordinary-death page reclamation. Called from thread 0's KernelIdleLoop, so the
// heavy CleanupShepherdPages walk runs on thread 0's growable goroutine stack with
// NO scheduler lock held (the timer top-half can take schedulerLock freely). Each
// entry is claimed under a brief schedulerLock (atomic vs appendDeferredCleanup),
// then reclaimed lock-free. NeedsAck=true entries are left for SysDeathAck.
//
// NOT nosplit: it calls CleanupShepherdPages, which grows the stack. Only safe to
// call from a growable-stack context (thread 0's idle loop), never an SVC handler.
func DrainDeferredCleanups() {
	// Emit any deferred-ring-full telemetry recorded under schedulerLock by
	// releaseShepherdSchedLockHeld. Done here (thread 0, no lock held) because
	// logging under schedulerLock would recurse into the console/yield path.
	if n := atomic.SwapUint32(&deferredRingFullCount, 0); n > 0 {
		klog.Errf("[teardown] deferred-cleanup ring was full %d time(s); thread-0 drain is being starved\n", n)
	}
	for {
		// Claim one ready entry under the lock so we don't race appendDeferredCleanup.
		savedDAIF := SaveAndDisableIRQs()
		schedulerLock.Lock()
		var sid ShepherdId
		var l0PA uintptr
		found := false
		for i := range deferredCleanups {
			e := &deferredCleanups[i]
			if e.InUse && !e.NeedsAck {
				sid, l0PA = e.SID, e.L0PA
				e.InUse = false
				found = true
				break
			}
		}
		schedulerLock.Unlock()
		RestoreIRQs(savedDAIF)
		if !found {
			return
		}
		// Reclaim outside the lock (growable stack). Spans is empty: freeLeaves=true
		// walks the page table and frees every leaf + PT page.
		var emptySpans proc.LockedSpanGroup
		kmem.CleanupShepherdPages(sid, &emptySpans, l0PA, true)
	}
}

// FlushAllDeferredCleanups is called when the linux shepherd itself dies.
// Any deferred entries that were waiting for an ACK will never receive one,
// so we clean them up now.
func FlushAllDeferredCleanups() {
	for i := range deferredCleanups {
		e := &deferredCleanups[i]
		if !e.InUse {
			continue
		}
		ksyscall.CleanupRemainingDelegateCallsForCaller(int16(e.SID))
		var emptySpans proc.LockedSpanGroup
		kmem.CleanupShepherdPages(e.SID, &emptySpans, e.L0PA, true)
		e.InUse = false
	}
}

// TerminateShepherd kills all threads belonging to a shepherd and cleans up resources.
// Walks all thread slots, exits every thread with matching PID (except current),
// then exits the current thread last. Calls releaseShepherdSchedLockHeld when
// the last thread exits.
//
// Two-phase cleanup: if the dying shepherd has in-flight delegate calls as CALLER,
// page cleanup is deferred until the linux shepherd ACKs via SysDeathAck.
// Returns pointer to next ready thread's ThreadContext (or 0 if none remain).
//
// NOT nosplit — breaks the nosplit chain from SyscallExitGroup/SyscallMazzyExit
// to allow delegate cleanup functions to run stack checks.
func TerminateShepherd(pid ShepherdId, status int64) uintptr {
	// Clean up delegation resources BEFORE acquiring the scheduler lock.
	// NOT nosplit, which breaks the nosplit chain and avoids exceeding
	// the 792-byte stack limit. Safe because the delegate data structures are
	// protected by IRQ disabling (we're in SVC handler context).
	deferPages := false
	if ksyscall.HasInFlightDelegateCallsAsCaller(int16(pid)) {
		// Two-phase path: only clean up handler-side delegate state.
		// Leave caller-side entries intact so SyscallReply can still
		// reclaim data pages normally.
		terminateShepherdDelegateCleanupHandlerOnly(int16(pid))
		deferPages = true
	} else {
		// Normal path: full delegate cleanup (no in-flight caller calls).
		terminateShepherdDelegateCleanup(int16(pid))
	}
	// Write back MAP_SHARED writable mmap pages before freeing them.
	// Must happen pre-lock: blocks the calling thread while linux shepherd writes.
	// Skip if the linux shepherd itself is dying (no handler available).
	if !isLinuxShepherd(pid) {
		ksyscall.WriteBackSharedMmapOnDeath(int16(pid))
	}
	CleanupBlockCompletionRing(int16(pid))
	CleanupInputCompletionRing(int16(pid))
	CleanupSoftIRQSlotsForShepherd(int16(pid))
	CleanupInputFocusForShepherd(int16(pid))
	CleanupPageSharingForShepherd(int16(pid))
	// CleanupUringIPCForShepherd sends ProtoDeath to peers BEFORE page cleanup.
	CleanupUringIPCForShepherd(int16(pid))
	// Notify global death subscribers (e.g. rachel for window cleanup).
	// Peers were notified above; subscribers get notified after.
	ksyscall.NotifyDeathSubscribers(int16(pid), func(targetSID int16, msg *ipc.UringIPCMsg) {
		KernelWriteToRing(targetSID, msg)
	})
	// Remove the dying shepherd from the subscriber list.
	ksyscall.CleanupDeathSubscriptionsForShepherd(int16(pid))
	// Deliver EventChildExit to the linux shepherd (MAZ-77). The linux shepherd
	// manages wait4 bookkeeping (reaper.AddZombie, parked-waiter wakeup) for ALL
	// shepherds — it reads notifications from its OWN ring (SID=LinuxDelegateSID),
	// not the parent shepherd's ring. The event carries ParentPid so the linux
	// shepherd can route it to the correct wait4 waiter.
	//
	// Boot shepherds (ParentPID == 0) yield ok=false and are skipped.
	// Must run here in the non-nosplit pre-lock window: KernelPublishProcessNotify
	// takes schedulerLock internally, so it cannot run inside terminateShepherdImpl's
	// critical section.
	if child := proc.FindShepherdBySID(pid); child != nil {
		if ev, _, ok := proc.BuildChildExitEvent(child, int32(status)); ok {
			linuxSID := proc.ShepherdId(ksyscall.LinuxDelegateSID())
			if linuxSID >= 0 {
				KernelPublishProcessNotify(linuxSID, ev)
			}
		}
	}
	// Flush deferred cleanups if the linux shepherd itself is dying.
	if isLinuxShepherd(pid) {
		FlushAllDeferredCleanups()
	}
	return terminateShepherdImpl(&NormalSchedulerFunc, pid, status, deferPages)
}

// terminateShepherdDelegateCleanup reclaims delegation resources for a dying shepherd
// and wakes any orphaned caller threads whose handler shepherd is dying.
// NOT nosplit — breaks the nosplit chain in TerminateShepherd.
func terminateShepherdDelegateCleanup(pid int16) {
	orphanCount := ksyscall.CleanupDelegateForDeadShepherd(pid)
	for i := 0; i < orphanCount; i++ {
		tid := ksyscall.DelegateOrphanedCallerTIDs[i]
		cpid := ksyscall.DelegateOrphanedCallerSIDs[i]
		WakeDelegateCallerThread(cpid, int32(tid), -3) // -ESRCH
	}
}

// terminateShepherdDelegateCleanupHandlerOnly runs handler-only delegate cleanup
// (Parts 2+3) and wakes orphaned callers. Used in two-phase death when the dying
// shepherd has in-flight delegate calls as CALLER that must not be reclaimed yet.
func terminateShepherdDelegateCleanupHandlerOnly(pid int16) {
	orphanCount := ksyscall.CleanupDelegateForDeadShepherdHandlerOnly(pid)
	for i := 0; i < orphanCount; i++ {
		tid := ksyscall.DelegateOrphanedCallerTIDs[i]
		cpid := ksyscall.DelegateOrphanedCallerSIDs[i]
		WakeDelegateCallerThread(cpid, int32(tid), -3) // -ESRCH
	}
}

// isLinuxShepherd returns true if the shepherd with the given PID is the linux
// shepherd. Used to flush deferred cleanups when the linux shepherd itself dies.
func isLinuxShepherd(pid ShepherdId) bool {
	if shep := proc.FindShepherdBySID(pid); shep != nil {
		return shep.Filename == "linux"
	}
	return false
}

// terminateShepherdImpl is the internal implementation of TerminateShepherd.
// When deferPages is true, page cleanup is deferred (two-phase death protocol).
//
//go:nosplit
func terminateShepherdImpl(sf *SchedulerFunc, pid ShepherdId, status int64, deferPages bool) uintptr {
	current := GetCurrentThread()

	// BEGIN CRITICAL SECTION
	savedDAIF := sf.DisableAndSaveDAIF()
	schedulerLock.Lock()

	// Count threads killed (for diagnostic output after lock release)
	var killed int

	// Walk all thread slots, kill non-current threads belonging to this shepherd
	for i := 0; i < MaxThreads; i++ {
		if !threadListInUse[i] {
			continue
		}
		t := &threadListData[i]
		if t.PID != pid {
			continue
		}
		if t == current {
			continue // Handle calling thread last
		}

		// Mark as exited
		t.State = ThreadExited

		// Pluck from whatever queue it's in
		pluckFromAllQueues(t.TID)
		blockedQueue.Pluck(t.TID)
		sleepingQueue.Pluck(t.TID)
		clearSoftIRQSlotForTID(t.TID)

		// Release resources
		releaseUserThreadId(t.TID)
		threadList.Release(i)
		killed++
	}

	// Now handle calling thread (same as threadExitImpl)
	if current != nil && current.PID == pid {
		current.State = ThreadExited
		pluckFromAllQueues(current.TID)
		releaseUserThreadId(current.TID)
		threadList.Release(int(threadToIdx(current)))
		killed++
	}

	// Find the shepherd and release it
	if shep, ok := proc.Shepherds.Get(pid); ok {
		// Force ThreadCount to 0 and release
		shep.ThreadCount = 0
		releaseShepherdSchedLockHeld(pid, deferPages)
	}

	// Find next ready thread
	next := findReadyThreadPreferDifferentShepherdSchedLockHeld(pid)
	if next == nil {
		schedulerLock.Unlock()
		sf.EnableAndRestoreDAIF(savedDAIF)
		return 0
	}

	// DO NOT call SetCurrentThreadGlobal(next) here!
	// CurrentThread still points to the dying thread. This is intentional:
	// the SVC return path will call DoContextSwitch, which:
	// 1. Calls SaveContextFromFrame on the dying thread (harmless — slot released)
	// 2. Sees oldThread.PageTableL0PA != newThread.PageTableL0PA → switches TTBR0
	// 3. Calls SetCurrentThreadGlobal(newThread) to complete the transition
	// If we set CurrentThread here, DoContextSwitch would save the dying shepherd's
	// exception frame into the NEW thread's context (corrupting it) and skip the
	// TTBR0 switch (old == new).

	schedulerLock.Unlock()
	sf.EnableAndRestoreDAIF(savedDAIF)

	return uintptr(unsafe.Pointer(&next.Context))
}

// terminateShepherdInternal is the ABI0-compatible wrapper for TerminateShepherd.
// Called from assembly via TerminateShepherdAsm tail-call stub.
//
//go:nosplit
func terminateShepherdInternal(pid uint64, status int64) uint64 {
	return uint64(TerminateShepherd(ShepherdId(pid), status))
}

// releaseShepherdSchedLockHeld releases a shepherd when its last thread exits.
// MUST be called with schedulerLock held.
// Performs TLB shootdown for the ASID before releasing the shepherd ID,
// enabling aggressive ASID reuse to expose bugs.
//
// When deferPages is true (two-phase death protocol), page cleanup is deferred:
// L0PA and Spans are saved into a DeferredCleanupEntry and CleanupShepherdPages
// is skipped. The linux shepherd will ACK via SysDeathAck to trigger cleanup.
//
//go:nosplit
func releaseShepherdSchedLockHeld(pid ShepherdId, deferPages bool) {
	shepherd, ok := proc.Shepherds.Get(pid)
	if !ok {
		return // Invalid or already released
	}

	// CRITICAL: TLB shootdown before releasing the ASID.
	// When this ASID is reused by a new shepherd, we must ensure no stale
	// TLB entries remain that could cause incorrect address translations.
	// TLBI ASIDE1IS broadcasts to all CPUs in the inner shareable domain.
	kmem.TlbiASIDE1IS(uint16(pid))

	// Clean up DMA clumps: mark dead, free pages if no I/O in flight.
	// Clumps with InFlight > 0 will be freed by the completion handler.
	ksyscall.CleanupShepherdDMAClumps(shepherd)

	// Read l0PA BEFORE Release zeros the shepherd struct.
	// CleanupShepherdPages needs these to walk the page tables.
	l0PA := shepherd.PageTableL0PA

	// Defer ALL page reclamation off this schedulerLock critical section (see
	// DeferredCleanupEntry). We are holding schedulerLock on the non-growable
	// exception stack; CleanupShepherdPages is heavy + non-nosplit and must not run
	// here. Record L0PA (O(1)); the reclamation runs later, lockless, on thread 0:
	//   - NeedsAck=true  (in-flight delegate DMA): drained by SysDeathAck.
	//   - NeedsAck=false (ordinary death):         drained by thread 0's idle loop.
	if !appendDeferredCleanup(DeferredCleanupEntry{
		InUse:    true,
		NeedsAck: deferPages,
		SID:      pid,
		L0PA:     l0PA,
	}) {
		// Ring full (pathological — 256 un-drained deaths, only possible if thread 0
		// never reached its idle loop across that many deaths). Reclaim inline as a
		// last resort rather than drop the pages. Do NOT log here: klog.Criticalf
		// would run the console/yield path under schedulerLock — the exact recursion
		// this deferral change exists to avoid. Bump a non-yielding atomic counter;
		// DrainDeferredCleanups emits it off-lock.
		atomic.AddUint32(&deferredRingFullCount, 1)
		// Use the live &shepherd.Spans pointer (NOT a stack-local LockedSpanGroup —
		// that struct is ~24KB and would blow this nosplit function's 792-byte stack
		// budget). freeLeaves=true reclaims everything via the page-table walk anyway.
		kmem.CleanupShepherdPages(pid, &shepherd.Spans, l0PA, true)
	}

	// A shepherd that dies with the test-only map failure injection armed
	// must not leave it for the next shepherd that is given this PID.
	mapfail.Disarm(int16(pid))

	// Release the shepherd slot (clears the struct and frees the PID for storage).
	proc.Shepherds.Release(pid)

	// Return the shepherd PID to the allocator. The monotonic PIDAllocator
	// (MAZ-150) does NOT reissue it immediately — the cursor only revisits it
	// after wrapping the range, so a death notification for this PID can't be
	// mistaken for a freshly-created shepherd that reused the same ID.
	shepherdIdAllocator.Free(pid)
}

// CreateUserspaceThread allocates a new thread for a userspace process (like a shepherd).
// entryPoint: the PC to start executing at (ELR_EL1)
// stackPtr: the user stack pointer (SP_EL0)
// pageTableL0PA: physical address of the process's L0 page table
// shepherdId: the shepherd (process) ID, used as ASID for TLB tagging
// Returns the TID (thread ID) of the new thread.
//
//go:nosplit
func CreateUserspaceThread(entryPoint, stackPtr uint64, pageTableL0PA uintptr) int16 {
	return createUserspaceThreadImpl(&NormalSchedulerFunc, entryPoint, stackPtr, pageTableL0PA)
}

// GetShepherdByPID finds a shepherd by its PID.
// Returns nil if not found.
//
//go:nosplit
func GetShepherdByPID(pid ShepherdId) *Shepherd {
	return proc.FindShepherdBySID(pid)
}

// CreateCloneExecThread creates the child thread for a clone_exec, populating
// its race-sensitive startup state (parent identity + buffered intent + chdir
// target) UNDER schedulerLock, BEFORE the child is enqueued to the ready queue.
//
// MAZ-112: CreateUserspaceThread enqueues the child (State=ThreadReady) before
// returning, so the child is schedulable immediately. The clone_exec worker
// (DoCloneExecWork) previously populated ParentPID / StartupIntent / StartupCwd
// AFTER the create call, via a lock-free scan — leaving a window where a
// consumer racing the child's first instruction could observe them unset
// (MAZ-113 is the future reader). Folding the population into the locked
// critical section here closes that window. Returns the child TID and PID so
// the caller needn't re-find the new shepherd by its L0 page-table address.
//
// The non-race-sensitive fields (SymbolTable / HighestVA / Filename, the uring
// IPC trio, Spans) stay in DoCloneExecWork, OUTSIDE the lock — AllocUringIPCRing
// is not nosplit, allocates pages, and takes the buddy lock, so it must never
// run under schedulerLock.
//
//go:nosplit
func CreateCloneExecThread(entryPoint, stackPtr uint64, pageTableL0PA uintptr, parentPID ShepherdId, reservedPID ShepherdId, intent []proc.CloneExecIntentOp, cwd []byte, stdioRedirectMask uint8) (tid int16, pid ShepherdId) {
	return createCloneExecThreadImpl(&NormalSchedulerFunc, entryPoint, stackPtr, pageTableL0PA, parentPID, reservedPID, intent, cwd, stdioRedirectMask)
}

// createCloneExecThreadImpl is the shared internal implementation behind both
// CreateUserspaceThread (empty startup state) and CreateCloneExecThread. The sf
// parameter lets the boot self-test inject a SchedulerFunc whose StateCheck
// reads back the populated fields at "create-userspace-thread-complete".
//
// SetStartupState is called after Shepherds.Allocate and before
// enqueueReadySchedLockHeld, so the race-sensitive fields are visible the
// moment the child becomes schedulable. SetStartupState is nosplit and copies
// only into fixed arrays — no heap allocation in the lock-held region. For the
// boot-launched path (parentPID=0, nil intent/cwd) it is a no-op on the freshly
// zeroed slot.
//
// reservedPID (MAZ-127) is the child PID reserved at vfork clone time (0 = none).
// If non-zero, adopt the reserved PID instead of allocating a fresh one.
//
//go:nosplit
func createCloneExecThreadImpl(sf *SchedulerFunc, entryPoint, stackPtr uint64, pageTableL0PA uintptr, parentPID ShepherdId, reservedPID ShepherdId, intent []proc.CloneExecIntentOp, cwd []byte, stdioRedirectMask uint8) (tid int16, pid ShepherdId) {
	// BEGIN CRITICAL SECTION - protect all scheduling data structures:
	// shepherdIdAllocator, proc.Shepherds, threadList, the ready queue
	savedDAIF := sf.DisableAndSaveDAIF()
	schedulerLock.Lock()

	// Allocate or adopt shepherd ID. If a PID is reserved (vfork child, MAZ-127),
	// use it; otherwise allocate a fresh one (boot or non-vfork path).
	var shepherdId ShepherdId
	if reservedPID != 0 {
		// Adopt the reserved PID (it was pre-allocated at clone time)
		shepherdId = reservedPID
	} else {
		// Allocate a fresh PID (boot or non-vfork execve).
		var err error
		shepherdId, err = shepherdIdAllocator.Alloc()
		if err != nil {
			panic("createCloneExecThreadImpl: shepherd PID space exhausted")
		}
	}

	// Allocate shepherd entry inside the critical section.
	// shepherdIdAllocator yields PIDs in [MinPID, MaxPID]; ShepherdStorage
	// accepts exactly that range, so Allocate cannot return OutOfRange here.
	p, err := proc.Shepherds.Allocate(shepherdId)
	if err != nil {
		panic("createCloneExecThreadImpl: shepherd storage allocation failed")
	}
	p.PID = shepherdId
	p.PageTableL0PA = pageTableL0PA
	p.ThreadCount = 1 // This shepherd starts with one thread

	// MAZ-112: populate the race-sensitive startup state as a unit, BEFORE the
	// child is enqueued and becomes schedulable. The stdio redirect mask
	// (MAZ-149) rides along — SyscallWrite reads it on the child's very first
	// write, so it must be visible before enqueue.
	p.SetStartupState(parentPID, intent, cwd, stdioRedirectMask)

	// Allocate thread slot from static list (panics if exhausted)
	_, t := threadList.Allocate()

	// Acquire unique thread ID from allocator
	newTID := threadIdAllocator.Acquire()

	// Fill in thread state
	t.TID = newTID        // Unique ID from allocator
	t.PID = shepherdId    // Shepherd (process) ID for ASID
	t.State = ThreadReady // Not running yet - deadlines set when scheduled
	t.PageTableL0PA = pageTableL0PA
	t.StartTick = 0             // Set when scheduled
	t.ThreadPreemptDeadline = 0 // Set when scheduled
	t.PreemptElapsed = 0
	t.TotalTicksRunning = 0   // Fresh thread, no accumulated runtime yet
	t.TicksStartedRunning = 0 // Not running yet (will be set when scheduled)
	t.FutexAddr = 0
	t.MPtr = 0
	t.GPtr = 0
	t.EntryFunc = 0
	t.InCloneSetup = 0         // Clear in case slot was reused from a clone child
	t.VforkTransient = 0       // Clear in case slot was reused from a vfork transient (MAZ-127)
	t.CloneNeedsParentRegs = 0 // Clear in case slot was reused from a clone child

	// Set up initial context for userspace execution
	t.Context.SetupForUserspace(entryPoint, stackPtr)

	// Set HomeCPU to current CPU for cache locality
	t.HomeCPU = int8(GetCPUID())
	t.StolenFromCPU = -1

	// Add to ready queue (Pluck first just in case TID was reused)
	pluckFromAllQueues(newTID)
	enqueueReadySchedLockHeld(t)

	if sf.StateCheck != nil {
		sf.StateCheck("create-userspace-thread-complete")
	}

	// END CRITICAL SECTION
	schedulerLock.Unlock()
	sf.EnableAndRestoreDAIF(savedDAIF)

	return int16(newTID), shepherdId
}

// createUserspaceThreadImpl is the internal implementation with sf for testing.
// A boot-launched shepherd carries no clone_exec startup state, so this
// delegates to createCloneExecThreadImpl with an empty parent / intent / cwd /
// redirect mask — SetStartupState(0, nil, nil, 0) is a no-op on the freshly
// zeroed Shepherd slot, so the resulting thread is identical to the
// pre-MAZ-112 path (boot shepherds keep console stdio).
//
//go:nosplit
func createUserspaceThreadImpl(sf *SchedulerFunc, entryPoint, stackPtr uint64, pageTableL0PA uintptr) int16 {
	tid, _ := createCloneExecThreadImpl(sf, entryPoint, stackPtr, pageTableL0PA, 0, 0, nil, nil, 0)
	return tid
}

// threadToIdx converts a Thread pointer to its index in the threads array.
// Returns -1 if the pointer is nil or not in the array.
//
//go:nosplit
func threadToIdx(t *Thread) int32 {
	if t == nil {
		return -1
	}
	// Use threadList.Data slice which may point to test data or global threadListData
	if len(threadList.Data) == 0 {
		return -1
	}
	base := uintptr(unsafe.Pointer(&threadList.Data[0]))
	ptr := uintptr(unsafe.Pointer(t))
	if ptr < base {
		return -1
	}
	offset := ptr - base
	idx := int32(offset / unsafe.Sizeof(threadList.Data[0]))
	if idx < 0 || idx >= int32(len(threadList.Data)) {
		return -1
	}
	return idx
}

// enqueueReadySchedLockHeld pushes a thread onto the ready queue.
// Uses per-CPU queues: thread goes to its HomeCPU's local queue.
// All threads go to the BACK (FIFO round-robin). Kernel threads no longer
// get HEAD priority — this caused starvation where sysmon (PID=0) waking
// from sleep deadlines always went to HEAD, blocking userspace threads at
// TAIL from ever being scheduled. The boostThread0ForPendingWork mechanism
// in checkThreadPreemptionImpl handles the urgent case where thread 0
// must run to dispatch LoadMaz/RunMaz/RunShepherd work.
// REQUIRES: schedulerLock held.
//
//go:nosplit
func enqueueReadySchedLockHeld(t *Thread) {
	enqueueReadyToHomeCPU(t)
}

// enqueueReadyPrioritySchedLockHeld enqueues a thread at the HEAD of its
// HomeCPU's ready queue, giving it scheduling priority over other ready threads.
// Used for mailbox-woken threads so they run before sysmon retakes their P.
// REQUIRES: schedulerLock held.
//
//go:nosplit
func enqueueReadyPrioritySchedLockHeld(t *Thread) {
	targetCPU := t.HomeCPU
	cpuCount := int8(GetCPUCount())
	if targetCPU < 0 || targetCPU >= cpuCount {
		targetCPU = int8(GetCPUID())
	}
	perCPU := GetPerCPUByID(uint64(targetCPU))
	perCPU.LocalReadyQueue.PushHeadNoDuplicate(t.TID)
}

// enqueueReadyToHomeCPU adds thread to its HomeCPU's local queue (TAIL).
// Falls back to current CPU if HomeCPU is invalid.
// REQUIRES: schedulerLock held (protects all per-CPU queues).
//
//go:nosplit
func enqueueReadyToHomeCPU(t *Thread) {
	targetCPU := t.HomeCPU
	cpuCount := int8(GetCPUCount())

	// Fall back to current CPU if HomeCPU is invalid
	if targetCPU < 0 || targetCPU >= cpuCount {
		targetCPU = int8(GetCPUID())
	}

	perCPU := GetPerCPUByID(uint64(targetCPU))
	perCPU.LocalReadyQueue.PushNoDuplicate(t.TID)
}

// enqueueReadyToCurrentCPU adds thread to current CPU's local queue (TAIL).
// Used when no HomeCPU affinity is desired (e.g., newly created threads).
// REQUIRES: schedulerLock held.
//
//go:nosplit
func enqueueReadyToCurrentCPU(t *Thread) {
	cpuID := GetCPUID()
	t.HomeCPU = int8(cpuID) // Set affinity to current CPU

	perCPU := GetPerCPU()
	perCPU.LocalReadyQueue.PushNoDuplicate(t.TID)
}

// enqueueReadyByTIDSchedLockHeld is like enqueueReadySchedLockHeld but looks up the
// thread by TID first. Used when only the TID is available.
// REQUIRES: schedulerLock held.
//
//go:nosplit
func enqueueReadyByTIDSchedLockHeld(tid ThreadId) {
	t := threadLookupByTID(int32(tid))
	if t != nil {
		enqueueReadyToHomeCPU(t)
	}
}

// pluckFromAllQueues removes a thread from any per-CPU ready queue.
// Searches all CPU queues since the thread could be on any of them.
// REQUIRES: schedulerLock held (protects all per-CPU queues).
//
//go:nosplit
func pluckFromAllQueues(tid ThreadId) {
	cpuCount := GetCPUCount()
	for i := uint64(0); i < cpuCount; i++ {
		perCPU := GetPerCPUByID(i)
		perCPU.LocalReadyQueue.Pluck(tid)
	}
}

// hasAnyReadyThreads checks if any per-CPU queue has ready threads.
// Used by idle loop to check if work is available.
// REQUIRES: schedulerLock held (protects all per-CPU queues).
//
//go:nosplit
func hasAnyReadyThreads() bool {
	cpuCount := GetCPUCount()
	for i := uint64(0); i < cpuCount; i++ {
		perCPU := GetPerCPUByID(i)
		if !perCPU.LocalReadyQueue.IsEmpty() {
			return true
		}
	}
	return false
}

// ============================================================================
// Work Stealing Functions
// ============================================================================

// findReadyThreadWithStealing checks local queue first, then steals from others.
// This is the main entry point for finding a ready thread with SMP support.
// REQUIRES: schedulerLock held (protects all per-CPU queues).
//
//go:nosplit
func findReadyThreadWithStealing() *Thread {
	myPerCPU := GetPerCPU()

	// Priority pass: scan for mailbox-woken threads (head of queue first)
	q := &myPerCPU.LocalReadyQueue
	idx := q.Head()
	for seen := 0; seen < len(q.Data); seen++ {
		if q.InUse[idx] {
			tid := q.Data[idx]
			t := threadLookupByTID(int32(tid))
			if t != nil && t.State == ThreadReady && t.PriorityWoken {
				q.PluckAt(idx)
				t.PriorityWoken = false
				return t
			}
		}
		idx = (idx + 1) % len(q.Data)
	}

	// Normal path: pop from head
	for !myPerCPU.LocalReadyQueue.IsEmpty() {
		tid := myPerCPU.LocalReadyQueue.Pop()

		t := threadLookupByTID(int32(tid))
		if t != nil && t.State == ThreadReady {
			t.PriorityWoken = false
			return t
		}
	}

	// Local queue empty - try work stealing from other CPUs
	return stealWorkFromOtherCPUs()
}

// stealWorkFromOtherCPUs tries to steal a thread from another CPU's queue.
// Round-robins through other CPUs, stealing from the back (oldest thread).
// Updates stolen thread's HomeCPU to the current CPU.
// REQUIRES: schedulerLock held (protects all per-CPU queues).
//
//go:nosplit
func stealWorkFromOtherCPUs() *Thread {
	myID := GetCPUID()
	cpuCount := GetCPUCount()

	// Round-robin through other CPUs
	for i := uint64(1); i < cpuCount; i++ {
		targetCPU := (myID + i) % cpuCount
		victim := GetPerCPUByID(targetCPU)

		// Only steal if victim has more than 1 thread (leave them at least one)
		if victim.LocalReadyQueue.Size() > 1 {
			// Steal from BACK (oldest = likely cache-cold anyway)
			tid := victim.LocalReadyQueue.PopBack()

			t := threadLookupByTID(int32(tid))
			if t != nil && t.State == ThreadReady {
				// Update HomeCPU to current CPU (new affinity)
				t.HomeCPU = int8(myID)
				t.PriorityWoken = false
				// Mark that this thread was stolen (for debug output after lock release)
				t.StolenFromCPU = int8(targetCPU)
				return t
			}
			// Thread became invalid - continue trying other CPUs
		}
	}

	return nil
}

// findNextThreadForBlockSchedLockHeld finds the next ready thread for a blocking
// SVC operation. Must be called with schedulerLock held and IRQs disabled.
//
// This is the single implementation of the "find next thread" fallback chain
// used by all blocking SVC paths (mailbox, delegate, io_uring, softIRQ, and,
// through waitForNextOrOwnWakeSchedLockHeld, futex wait and sleep).
// Having one copy eliminates the bug class where individual callers forget to
// wake sleeping thread 0, causing WFI death loops inside SVC handlers. The
// futex and sleep paths used to carry their own copies, without step 4
// (MAZ-279).
//
// Search order:
//  1. Pluck current thread from ready queues (safety: prevent finding self)
//  2. A ready thread, by readyThreadForSchedLockHeld's preference
//  3. Process static deadlines (nanosleep/futex) to wake sleeping threads,
//     then step 2 again
//  4. Wake sleeping thread 0 as last resort — thread 0 normally sleeps with
//     a deadline of one preemption interval in the idle loop; without this
//     step callers fall through to WFI loops where svcDepth>0 blocks timer
//     preemption
//
// A caller that has ALREADY marked current blocked and armed its deadline
// (futex wait, sleep) can have its own wake recorded by step 3: the deadline
// expires, wakeOrPark finds ContextSaved == 0 and parks the wake. Such a
// caller must go through waitForNextOrOwnWakeSchedLockHeld, which takes that
// wake back when this function returns nil.
//
// Returns nil if no thread is available (caller should undo and return 0).
//
//go:nosplit
func findNextThreadForBlockSchedLockHeld(current *Thread) *Thread {
	pluckFromAllQueues(current.TID)

	next := readyThreadForSchedLockHeld(current)
	if next == nil {
		processStaticDeadlinesSchedLockHeld()
		next = readyThreadForSchedLockHeld(current)
	}
	if next == nil && current.TID != 0 {
		t0 := threadLookupByTID(0)
		if t0 != nil && t0.State == ThreadSleeping {
			// Through the handshake like any other wake. Thread 0's yield
			// leaves ContextSaved at 1, so this readies it at once.
			pluckFromAllQueues(t0.TID)
			wakeOrPark(t0, WakeKindNoMutate) // MAZ-204
			next = findReadyThreadSchedLockHeld()
		} else if t0 != nil && t0.State == ThreadReady {
			pluckFromAllQueues(t0.TID)
			next = t0
		}
	}
	return next
}

// readyThreadForSchedLockHeld pops the ready thread that should run when
// current gives up the CPU. A userspace caller (PID > 0) prefers a userspace
// thread and falls back to any thread, kernel thread 0 included; a kernel
// caller prefers a thread of another shepherd. PID > 0 is the test, not
// PageTableL0PA != 0: on AMD64 kernel threads have a page table too.
//
//go:nosplit
func readyThreadForSchedLockHeld(current *Thread) *Thread {
	if current.PID > 0 {
		if next := findReadyUserspaceThreadSchedLockHeld(-1); next != nil {
			return next
		}
		return findReadyThreadSchedLockHeld()
	}
	return findReadyThreadPreferDifferentShepherdSchedLockHeld(current.PID)
}

// findReadyThreadSchedLockHeld finds the next READY thread using per-CPU queues with work stealing.
// Checks local queue first, then steals from other CPUs.
// Returns thread pointer, or nil if none found.
// Internal function - use ThreadFindReady for external API.
//
//go:nosplit
func findReadyThreadSchedLockHeld() *Thread {
	return findReadyThreadWithStealing()
}

// findReadyThreadPreferDifferentShepherdSchedLockHeld finds next ready thread, preferring a different shepherd.
// Used for timer preemption to promote fairness across shepherds.
// Falls back to any ready thread if only same-shepherd threads available.
// Uses per-CPU queues with work stealing.
// REQUIRES: schedulerLock held (protects all per-CPU queues).
//
//go:nosplit
func findReadyThreadPreferDifferentShepherdSchedLockHeld(currentPID ShepherdId) *Thread {
	myPerCPU := GetPerCPU()
	myID := GetCPUID()
	cpuCount := GetCPUCount()

	// Priority pass: mailbox-woken threads get highest priority (any shepherd)
	q := &myPerCPU.LocalReadyQueue
	idx := q.Head()
	for seen := 0; seen < len(q.Data); seen++ {
		if q.InUse[idx] {
			tid := q.Data[idx]
			t := threadLookupByTID(int32(tid))
			if t != nil && t.State == ThreadReady && t.PriorityWoken {
				q.PluckAt(idx)
				t.PriorityWoken = false
				return t
			}
		}
		idx = (idx + 1) % len(q.Data)
	}

	// First pass: look for a different shepherd in local queue
	idx = q.Head()
	for seen := 0; seen < len(q.Data); seen++ {
		if q.InUse[idx] {
			tid := q.Data[idx]
			t := threadLookupByTID(int32(tid))
			if t != nil && t.State == ThreadReady && t.PID != currentPID {
				q.PluckAt(idx)
				t.PriorityWoken = false
				return t
			}
		}
		idx = (idx + 1) % len(q.Data)
	}

	// Second pass: look for a different shepherd on other CPUs (steal)
	for i := uint64(1); i < cpuCount; i++ {
		targetCPU := (myID + i) % cpuCount
		victim := GetPerCPUByID(targetCPU)

		vq := &victim.LocalReadyQueue
		vidx := vq.Head()
		for vseen := 0; vseen < len(vq.Data); vseen++ {
			if vq.InUse[vidx] {
				tid := vq.Data[vidx]
				t := threadLookupByTID(int32(tid))
				if t != nil && t.State == ThreadReady && t.PID != currentPID {
					vq.PluckAt(vidx)
					t.HomeCPU = int8(myID) // Update affinity
					t.PriorityWoken = false
					return t
				}
			}
			vidx = (vidx + 1) % len(vq.Data)
		}
	}

	// Fallback: any ready thread from local queue
	for !myPerCPU.LocalReadyQueue.IsEmpty() {
		tid := myPerCPU.LocalReadyQueue.Pop()

		t := threadLookupByTID(int32(tid))
		if t != nil && t.State == ThreadReady {
			t.PriorityWoken = false
			return t
		}
	}

	// Final fallback: steal anything
	return stealWorkFromOtherCPUs()
}

// findReadyUserspaceThreadSchedLockHeld is like findReadyThreadPreferDifferentShepherdSchedLockHeld
// but only returns actual userspace threads (PID > 0).
// This is used by context-switch paths where the current thread is userspace,
// preferring to stay in userspace to avoid cross-privilege ERET issues on ARM64.
// Callers fall back to findReadyThreadSchedLockHeld when this returns nil,
// which naturally gives kernel thread 0 CPU time when no userspace threads are ready.
//
// NOTE: Filters by PID > 0 (not PageTableL0PA != 0). On AMD64, kernel threads
// have non-zero PageTableL0PA because there's no TTBR0/TTBR1 split.
//
//go:nosplit
func findReadyUserspaceThreadSchedLockHeld(currentPID ShepherdId) *Thread {
	myPerCPU := GetPerCPU()

	// Priority pass: mailbox-woken userspace threads get highest priority
	q := &myPerCPU.LocalReadyQueue
	idx := q.Head()
	for seen := 0; seen < len(q.Data); seen++ {
		if q.InUse[idx] {
			tid := q.Data[idx]
			t := threadLookupByTID(int32(tid))
			if t != nil && t.State == ThreadReady && t.PID > 0 && t.PriorityWoken {
				q.PluckAt(idx)
				t.PriorityWoken = false
				return t
			}
		}
		idx = (idx + 1) % len(q.Data)
	}

	// Scan local queue for a userspace thread from a different shepherd.
	// Filter by PID > 0 (not just PageTableL0PA != 0) because on AMD64,
	// kernel threads also have non-zero PageTableL0PA (single CR3, no
	// TTBR0/TTBR1 split). Without the PID check, kernel threads at the
	// head of the queue are mistakenly returned, starving userspace shepherds.
	idx = q.Head()
	for seen := 0; seen < len(q.Data); seen++ {
		if q.InUse[idx] {
			tid := q.Data[idx]
			t := threadLookupByTID(int32(tid))
			if t != nil && t.State == ThreadReady && t.PID > 0 && t.PID != currentPID {
				q.PluckAt(idx)
				t.PriorityWoken = false
				return t
			}
		}
		idx = (idx + 1) % len(q.Data)
	}

	// Fallback: any userspace thread from local queue (even same shepherd)
	idx = q.Head()
	for seen := 0; seen < len(q.Data); seen++ {
		if q.InUse[idx] {
			tid := q.Data[idx]
			t := threadLookupByTID(int32(tid))
			if t != nil && t.State == ThreadReady && t.PID > 0 {
				q.PluckAt(idx)
				t.PriorityWoken = false
				return t
			}
		}
		idx = (idx + 1) % len(q.Data)
	}

	return nil
}

// ThreadFindReady finds the next READY thread to yield to.
// Returns CONTEXT POINTER of ready thread, or 0 (nil) if none found.
//
// When the current thread is userspace, only userspace threads are considered.
// The old approach popped a kernel thread from HEAD, rejected it, and re-enqueued
// it — creating a livelock where userspace threads at TAIL were never reached.
// Now we use findReadyUserspaceThreadSchedLockHeld which scans without popping,
// skipping kernel threads in place.
//
// NOTE: Returns context pointer (not index) so 0 unambiguously means "no switch".
// Thread index 0 is valid and would return a non-zero context pointer.
//
//go:nosplit
func ThreadFindReady() uintptr {
	savedDAIF := SaveAndDisableIRQs()
	schedulerLock.Lock()

	current := GetCurrentThread()
	var t *Thread
	if current != nil && current.PID > 0 {
		// Userspace caller: only find userspace threads.
		// -1 means no shepherd preference (accept any userspace thread).
		t = findReadyUserspaceThreadSchedLockHeld(-1)
	} else {
		// Kernel caller: any thread type is fine.
		t = findReadyThreadSchedLockHeld()
	}

	schedulerLock.Unlock()
	RestoreIRQs(savedDAIF)

	if t == nil {
		return 0
	}
	return uintptr(unsafe.Pointer(&t.Context))
}

// ThreadBlockFutex marks current thread as blocked on futex and finds next thread.
// deadline is the absolute counter value at which a timed wait gives up, or 0
// for an untimed one.
//
// Returns (context pointer of the next thread, true) when the thread blocked
// and the caller must switch; (0, true) when the thread blocked and was woken
// again before any other thread became ready (the caller returns to its own
// system call: the wait is over); (0, false) when the futex value had changed
// (the caller returns EAGAIN).
//
// NOTE: Returns context pointer (not index) so 0 unambiguously means "no switch".
// Thread index 0 is valid and would return a non-zero context pointer.
//
// CRITICAL: The expectedVal parameter is used to re-check the futex value under
// the scheduler lock. This prevents the classic futex missed-wakeup race where:
//  1. Thread A checks value, sees it matches expected
//  2. Thread B wakes the futex (but A isn't blocked yet)
//  3. Thread A marks itself blocked (will never be woken)
//
// By re-checking under the lock, we ensure the check and block are atomic.
//
//go:nosplit
func ThreadBlockFutex(futexAddr uint64, expectedVal uint32, deadline uint64) (uintptr, bool) {
	return threadBlockFutexImpl(&NormalSchedulerFunc, futexAddr, expectedVal, deadline)
}

// waitForNextOrOwnWakeSchedLockHeld is the common tail of the two block paths
// that may have to idle inside the caller's own system call: futex wait and
// sleep. The caller has marked t blocked (ThreadBlockedFutex or
// ThreadSleeping, on its queue, ContextSaved = 0) and armed its deadline, all
// under this same hold of schedulerLock.
//
// It returns the thread to switch to. When none is ready it waits for an
// interrupt and looks again: this is the single-CPU idle loop, the equivalent
// of Linux's idle task, run inline in the blocked caller. (Spinning on EAGAIN
// instead keeps QEMU's IO thread from delivering the timer interrupt, so
// deadline wakes would never fire.)
//
// It returns nil when t ITSELF was woken first. While t is the running thread
// its context is not saved, so a wake of t (its own deadline expiring in the
// scan findNextThreadForBlockSchedLockHeld does, or in the timer interrupt
// that ended the wait; a signal) cannot make it Ready: wakeOrPark records it
// in PendingWakeKind for the context save to apply. If t never switches away
// there is no context save, and nothing else would ever apply that wake: t
// would wait in this loop until some OTHER thread happened to become ready,
// which on a quiet machine is never. So the loop takes the wake itself and
// hands the CPU back to t, which returns to its own system call.
//
// Must be called with schedulerLock held; returns with it held.
//
//go:nosplit
func waitForNextOrOwnWakeSchedLockHeld(sf *SchedulerFunc, t *Thread, savedDAIF uint64) (*Thread, uint64) {
	for {
		if next := findNextThreadForBlockSchedLockHeld(t); next != nil {
			// A wake of t recorded meanwhile is applied by the context
			// save of the switch to next (doContextSwitchImpl).
			return next, savedDAIF
		}
		if takeOwnWakeSchedLockHeld(t) {
			return nil, savedDAIF
		}
		schedulerLock.Unlock()
		sf.EnableAndRestoreDAIF(savedDAIF)
		EnableIRQs()
		WaitForInterrupt()
		savedDAIF = sf.DisableAndSaveDAIF()
		schedulerLock.Lock()
	}
}

// takeOwnWakeSchedLockHeld undoes the block of the RUNNING thread t when a
// wake was recorded for it before it switched away (see
// waitForNextOrOwnWakeSchedLockHeld). It reports whether there was one; then
// t is Running again, on no wait queue and with no deadline.
//
// Only futex wait and sleep come here, and every wake of those two states is
// WakeKindNoMutate (deadline, futex wake, signal): there is no context change
// to carry out, which is as well, since t's context is live, not saved.
//
// ContextSaved goes back to 1, the value it had before the block path cleared
// it: the block path's promise that a save would follow was not kept, so the
// clear is withdrawn. Nothing reads it while t runs; the next block clears it
// again.
//
//go:nosplit
func takeOwnWakeSchedLockHeld(t *Thread) bool {
	if atomic.LoadUint32(&t.PendingWakeKind) == WakeKindNone {
		return false
	}
	atomic.StoreUint32(&t.PendingWakeKind, WakeKindNone)
	atomic.StoreUint32(&t.ContextSaved, 1)
	atomic.AddUint64(&ownWakeTaken, 1)
	t.FutexAddr = 0
	blockedQueue.Pluck(t.TID)
	sleepingQueue.Pluck(t.TID)
	staticDeadlineQueue.Remove(int16(t.TID))
	pluckFromAllQueues(t.TID)
	t.State = ThreadRunning
	return true
}

// threadBlockFutexImpl is the internal implementation with sf for testing
//
//go:nosplit
func threadBlockFutexImpl(sf *SchedulerFunc, futexAddr uint64, expectedVal uint32, deadline uint64) (uintptr, bool) {
	t := GetCurrentThread()
	if t == nil {
		return 0, false
	}

	// BEGIN CRITICAL SECTION - protect thread state modification
	savedDAIF := sf.DisableAndSaveDAIF()
	schedulerLock.Lock()

	// Re-check the futex value under the lock to prevent missed wakeup race.
	// If the value changed since the caller checked, a wake may have occurred.
	// Use safe accessor — direct dereference fails on RISC-V (SUM=0).
	currentVal, ok := kmem.ReadUserUint32(uintptr(futexAddr))
	if !ok {
		schedulerLock.Unlock()
		sf.EnableAndRestoreDAIF(savedDAIF)
		return 0, false
	}
	if currentVal != expectedVal {
		// Value changed - a wake likely happened, don't block
		if sf.StateCheck != nil {
			sf.StateCheck("futex-block-value-changed")
		}
		schedulerLock.Unlock()
		sf.EnableAndRestoreDAIF(savedDAIF)
		return 0, false
	}

	// Block unconditionally — match Linux futex_wait behavior.
	// The thread blocks and the scheduler picks the next ready thread
	// regardless of PID. Timer preemption ensures the lock holder
	// (which was preempted into the ready queue) eventually runs,
	// releases the lock, and calls futex_wake to wake us.
	//
	// Order matters (MAZ-279): the thread is marked blocked and its deadline
	// armed BEFORE the next thread is looked for, because that search scans
	// the deadline queue. An entry that expires while its thread is still
	// Running is thrown away, and the wait would then have no timeout.
	t.State = ThreadBlockedFutex
	t.FutexAddr = futexAddr
	atomic.StoreUint32(&t.ContextSaved, 0) // MAZ-204
	blockedQueue.PushNoDuplicate(t.TID)
	// Remove first, with or without a new deadline: a thread woken by
	// futex_wake before an earlier timed wait expired still has that entry,
	// and it would end this wait early.
	staticDeadlineQueue.Remove(int16(t.TID))
	if deadline != 0 {
		staticDeadlineQueue.Insert(int16(t.TID), deadline)
	}

	next, savedDAIF := waitForNextOrOwnWakeSchedLockHeld(sf, t, savedDAIF)

	if sf.StateCheck != nil {
		sf.StateCheck("futex-block-complete")
	}

	// END CRITICAL SECTION
	schedulerLock.Unlock()
	sf.EnableAndRestoreDAIF(savedDAIF)

	if next == nil {
		// Woken before any other thread became ready: the wait is over.
		return 0, true
	}
	// Return context pointer for context switch to the next thread
	return uintptr(unsafe.Pointer(&next.Context)), true
}

// ThreadWakeFutex wakes threads blocked on the given futex address
// Returns number of threads woken
// Signature matches ksyscall linkname declaration (int32 args for ABI compatibility)
//
//go:nosplit
func ThreadWakeFutex(futexAddr uint64, maxWake int32) int32 {
	return threadWakeFutexImpl(&NormalSchedulerFunc, futexAddr, int16(maxWake))
}

// ThreadWakeFutexWithSwitch wakes futex waiters and returns a context switch
// target for the first woken thread. This matches Linux behavior: futex_wake
// triggers immediate scheduling of the woken thread, preempting the waker.
// Returns (woken count, context pointer). Context pointer is 0 if no thread
// was woken or the woken thread shouldn't be switched to.
//
//go:nosplit
func ThreadWakeFutexWithSwitch(futexAddr uint64, maxWake int32) (int32, uintptr) {
	sf := &NormalSchedulerFunc
	savedDAIF := sf.DisableAndSaveDAIF()
	schedulerLock.Lock()

	callerSID := ShepherdId(-1)
	if caller := GetCurrentThread(); caller != nil {
		callerSID = caller.PID
	}

	woken := int32(0)
	var firstWoken *Thread
	queueSize := blockedQueue.Size()

	for i := 0; i < queueSize && woken < int32(maxWake); i++ {
		tid := blockedQueue.Pop()
		t := threadLookupByTID(int32(tid))
		if t == nil {
			continue
		}
		if t.FutexAddr == futexAddr && t.PID == callerSID {
			t.FutexAddr = 0
			pluckFromAllQueues(tid)
			// The switch target is the first thread made Ready; one whose
			// wake was parked has no saved context to switch to.
			if wakeOrPark(t, WakeKindNoMutate) && firstWoken == nil { // MAZ-204
				firstWoken = t
			}
			woken++
		} else {
			if t.FutexAddr == futexAddr && t.PID != callerSID {
				atomic.AddUint64(&DbgFutexPIDMismatch, 1)
			}
			blockedQueue.PushNoDuplicate(tid)
		}
	}

	schedulerLock.Unlock()
	sf.EnableAndRestoreDAIF(savedDAIF)

	if firstWoken != nil {
		return woken, uintptr(unsafe.Pointer(&firstWoken.Context))
	}
	return woken, 0
}

// threadWakeFutexImpl is the internal implementation with sf for testing
//
//go:nosplit
func threadWakeFutexImpl(sf *SchedulerFunc, futexAddr uint64, maxWake int16) int32 {
	// BEGIN CRITICAL SECTION - protect thread state modifications
	savedDAIF := sf.DisableAndSaveDAIF()
	schedulerLock.Lock()

	// Get caller's PID to scope futex matching — each shepherd has its own
	// address space, so the same VA in different shepherds is a different futex.
	callerSID := ShepherdId(-1)
	if caller := GetCurrentThread(); caller != nil {
		callerSID = caller.PID
	}

	woken := int32(0)
	queueSize := blockedQueue.Size()

	// Scan blocked queue
	for i := 0; i < queueSize && woken < int32(maxWake); i++ {
		tid := blockedQueue.Pop()
		t := threadLookupByTID(int32(tid)) // FindByIdAll to include kernel threads

		if t == nil {
			// Invalid TID in queue - skip it
			klog.Errf("ThreadWakeFutex: invalid TID %d in blockedQueue\n", tid)
			continue
		}

		if t.FutexAddr == futexAddr && t.PID == callerSID {
			t.FutexAddr = 0
			pluckFromAllQueues(tid)
			wakeOrPark(t, WakeKindNoMutate) // MAZ-204
			woken++
		} else {
			if t.FutexAddr == futexAddr && t.PID != callerSID {
				atomic.AddUint64(&DbgFutexPIDMismatch, 1)
			}
			blockedQueue.PushNoDuplicate(tid)
		}
	}

	if sf.StateCheck != nil {
		sf.StateCheck("futex-wake-complete")
	}

	// END CRITICAL SECTION
	schedulerLock.Unlock()
	sf.EnableAndRestoreDAIF(savedDAIF)

	return woken
}

// ThreadBlockSleep marks current thread as sleeping and context-switches
// to the next ready thread. deadline is the absolute counter value at which
// the sleep ends, or 0 for a sleep that only an explicit wake ends (an
// untimed epoll wait).
//
// The deadline is armed HERE, under the same hold of schedulerLock that marks
// the thread sleeping, and not by the caller beforehand (MAZ-279). Armed
// beforehand, a short sleep's entry had expired by the time this function
// scanned the deadline queue for a thread to run: the entry was popped while
// the caller was still Running, fell into processStaticDeadlinesSchedLockHeld's
// "unexpected state, dropped" branch, and the caller then slept with no
// deadline, for good. A timer interrupt between the two calls did the same.
// The Go runtime's sysmon sleeps 20 µs at a time; without it a thread blocked
// in a system call keeps its P and the program stops.
//
// Returns the context pointer of the next thread to run, or 0 when the sleep
// ended before any other thread became ready: the caller then returns to its
// own system call without a switch.
//
//go:nosplit
func ThreadBlockSleep(sf *SchedulerFunc, deadline uint64) uintptr {
	t := GetCurrentThread()
	if t == nil {
		return 0
	}

	// BEGIN CRITICAL SECTION - protect thread state modification
	savedDAIF := sf.DisableAndSaveDAIF()
	schedulerLock.Lock()

	// Mark sleeping and arm the deadline first, then look for the next
	// thread: see the function comment for why the order matters.
	t.State = ThreadSleeping
	atomic.StoreUint32(&t.ContextSaved, 0) // MAZ-204
	sleepingQueue.PushNoDuplicate(t.TID)
	// Remove any entry an earlier wait left (see threadBlockFutexImpl).
	staticDeadlineQueue.Remove(int16(t.TID))
	if deadline != 0 {
		staticDeadlineQueue.Insert(int16(t.TID), deadline)
	}

	// The SVC return path handles EL0→EL1 transitions correctly via
	// DoContextSwitch + SPSR in the target ThreadContext, so the next thread
	// may be kernel thread 0.
	next, savedDAIF := waitForNextOrOwnWakeSchedLockHeld(sf, t, savedDAIF)

	if sf.StateCheck != nil {
		sf.StateCheck("sleep-block-complete")
	}

	// END CRITICAL SECTION
	schedulerLock.Unlock()
	sf.EnableAndRestoreDAIF(savedDAIF)

	if next == nil {
		// The sleep is already over; no switch.
		return 0
	}
	// Return context pointer (not index) - allows switching to thread 0
	return uintptr(unsafe.Pointer(&next.Context))
}

// ThreadWakeSleeper moves a thread from sleeping to ready by TID
//
// NOTE: The only live caller is ksyscall's WakeNetpollThread (via the
// wakeNetpollThreadForKsyscall linkname shim), reached from syscall context
// with no scheduler protection held — the DAIF mask + schedulerLock acquired
// below are required, not defensive. (Deadline wakes do not come here:
// processStaticDeadlinesSchedLockHeld wakes the thread itself.)
//
//go:nosplit
func ThreadWakeSleeper(sf *SchedulerFunc, tidParam uintptr) {
	tid := int16(tidParam)

	// BEGIN CRITICAL SECTION - protect thread state modification
	savedDAIF := sf.DisableAndSaveDAIF()
	schedulerLock.Lock()

	// Find thread by TID - use FindByIdAll to include kernel threads
	t := threadLookupByTID(int32(tid))
	if t == nil {
		schedulerLock.Unlock()
		sf.EnableAndRestoreDAIF(savedDAIF)
		return
	}

	if t.State == ThreadSleeping {
		// Pluck first to prevent duplicates
		pluckFromAllQueues(ThreadId(tid))
		wakeOrPark(t, WakeKindNoMutate) // MAZ-204
	}

	if sf.StateCheck != nil {
		sf.StateCheck("wake-sleeper-complete")
	}

	// END CRITICAL SECTION
	schedulerLock.Unlock()
	sf.EnableAndRestoreDAIF(savedDAIF)
}

// ThreadIncrementTick increments the global tick counter
// Called from timer interrupt
//
//go:nosplit
func ThreadIncrementTick() {
	globalTickCounter++
}

// GetCurrentThreadTID returns the TID of the current thread.
// Returns -1 if no thread is running.
//
//go:nosplit
func GetCurrentThreadTID() ThreadId {
	t := GetCurrentThread()
	if t == nil {
		return -1
	}
	return t.TID
}

// GetGlobalTickCounter returns the global tick counter
//
//go:nosplit
func GetGlobalTickCounter() uint64 {
	return globalTickCounter
}

// checkThreadPreemptionInternal is the wrapper called from assembly.
// Takes only framePtr and uses NormalSchedulerFunc internally.
//
//go:nosplit
//go:noinline
//go:nosplit
func checkThreadPreemptionInternal(framePtr uint64) uint64 {
	return checkThreadPreemptionImpl(&NormalSchedulerFunc, framePtr)
}

// checkThreadPreemptionImpl checks if the current thread should be preempted
// and performs the context switch if needed.
// tryPickupWorkIdleCPU is called when an idle CPU (no CurrentThread) receives a timer interrupt.
// It checks if there's work available on the local queue (or steals from other CPUs) and
// starts running the first available thread.
// Returns: context pointer to switch to, or 0 if no work available.
//
// CRITICAL for SMP: Secondary CPUs start idle and enter WFI. When timer interrupts wake them,
// they need this function to pick up work that may have been enqueued to their local queues.
//
//go:nosplit
func tryPickupWorkIdleCPU(sf *SchedulerFunc) uint64 {
	savedDAIF := sf.DisableAndSaveDAIF()
	schedulerLock.Lock()

	// Try to find work (local queue first, then steal)
	next := findReadyThreadWithStealing()
	if next == nil {
		schedulerLock.Unlock()
		sf.EnableAndRestoreDAIF(savedDAIF)
		return 0 // No work, return to idle (WFI)
	}

	// Found work! Set up this thread to run on this CPU
	pluckFromAllQueues(next.TID)
	next.State = ThreadRunning
	next.HomeCPU = int8(GetCPUID()) // Bind to this CPU

	currentTime := sf.CurrentTime(0)
	next.StartTick = currentTime
	next.ThreadPreemptDeadline = currentTime + kirq.ThreadPreemptTicks
	next.TicksStartedRunning = currentTime

	// Start shepherd clock if needed
	if shepherd := proc.FindShepherdBySID(next.PID); shepherd != nil && shepherd.TicksStartedRunning == 0 {
		shepherd.TicksStartedRunning = currentTime
	}

	// Set as current thread (updates both per-CPU and global)
	SetCurrentThreadGlobal(next)

	// Memory barrier to ensure visibility to other CPUs
	asm.Dsb()

	schedulerLock.Unlock()
	sf.EnableAndRestoreDAIF(savedDAIF)

	if badResumeRIP(next) {
		badResumeHalt(next, "pickup")
	}

	// NOTE: Signal delivery moved to caller (checkThreadPreemptionImpl)
	// to reduce nosplit stack depth. tryPickupWorkIdleCPU adds 80 bytes
	// to the chain which pushes BuildSignalFrame's page walks over limit.

	return uint64(uintptr(unsafe.Pointer(&next.Context)))
}

// Thread0HasPendingWork returns true if the current thread is thread 0
// AND there is pending kernel dispatch work (RunShepherd/UringConnect).
// Used by SyscallSchedYield to skip OS-level thread switches so that
// Go's internal goroutine scheduler can reach the dispatcher goroutine.
//
//go:nosplit
func Thread0HasPendingWork() bool {
	t := GetCurrentThread()
	if t == nil || t.TID != 0 {
		return false
	}
	return hasPendingKernelWork()
}

// boostThread0ForPendingWork forces a context switch to thread 0 when
// kernel dispatch work is pending. Returns thread 0's context pointer
// on success, or 0 if thread 0 is not in the ready queue.
//
//go:nosplit
func boostThread0ForPendingWork(sf *SchedulerFunc, oldThread *Thread, framePtr uint64) uint64 {
	atomic.AddUint64(&dbgBoostAttempt, 1)
	savedDAIF := sf.DisableAndSaveDAIF()
	schedulerLock.Lock()
	thread0 := threadLookupByTID(0)
	if thread0 != nil && thread0.State == ThreadReady {
		if oldThread.State != ThreadRunning {
			schedulerLock.Unlock()
			sf.EnableAndRestoreDAIF(savedDAIF)
			return 0
		}
		atomic.AddUint64(&dbgBoostSuccess, 1)
		// Save preempted thread's context and enqueue it
		SaveContextFromFrame(uintptr(framePtr))
		oldThread.State = ThreadReady
		pluckFromAllQueues(oldThread.TID)
		enqueueReadySchedLockHeld(oldThread)
		oldThread.PreemptElapsed = 0

		currentTime := sf.CurrentTime(0)

		// Stop old thread's runtime clock
		if oldThread.TicksStartedRunning != 0 {
			oldThread.TotalTicksRunning += currentTime - oldThread.TicksStartedRunning
		}
		oldThread.TicksStartedRunning = 0

		// Pluck thread 0 and make it the active thread
		pluckFromAllQueues(thread0.TID)
		SetCurrentThreadGlobal(thread0)
		thread0.State = ThreadRunning
		thread0.StartTick = currentTime
		thread0.ThreadPreemptDeadline = currentTime + kirq.ThreadPreemptTicks
		thread0.PreemptElapsed = 0
		thread0.TicksStartedRunning = currentTime

		// Switch page table if needed (userspace → kernel)
		if thread0.PageTableL0PA != 0 && thread0.PageTableL0PA != oldThread.PageTableL0PA {
			kmem.SwitchTTBR0WithASID(thread0.PageTableL0PA, uint16(thread0.PID))
		}

		schedulerLock.Unlock()
		// Don't restore DAIF — ERET will restore from the saved context
		return uint64(uintptr(unsafe.Pointer(&thread0.Context)))
	}
	if thread0 != nil {
		atomic.StoreUint64(&dbgBoostFailState, uint64(thread0.State))
	}
	schedulerLock.Unlock()
	sf.EnableAndRestoreDAIF(savedDAIF)
	return 0
}

// CRITICAL: This is called from IRQ context after EOIR, with g switched to kmazarin's g0.
// The exception frame contains the interrupted thread's complete state.
//
//go:nosplit
//go:noinline
func checkThreadPreemptionImpl(sf *SchedulerFunc, framePtr uint64) uint64 {
	oldThread := GetCurrentThread()
	if oldThread == nil {
		// Idle CPU (no current thread) - check if there's work to pick up
		// This is critical for SMP: secondary CPUs start idle and need to
		// pick up work from their local queues when timer interrupts wake them.
		ctxPtr := tryPickupWorkHook(sf)
		if ctxPtr != 0 {
			// Deliver pending signals at this stack depth (shallower than inside
			// tryPickupWorkIdleCPU) to stay within nosplit stack budget.
			next := GetCurrentThread()
			if next != nil && next.PendingSignals != 0 && next.InSignalHandler == 0 {
				deliverSignalHook(next)
			}
		}
		return ctxPtr
	}

	// MAZ-143 fix C: never checkpoint thread 0 caught inside runtime.morestack's
	// g→g0 / SP-switch transient (kernel-mode, TLS-g==g0, SP on a non-g0 stack).
	// Faithfully saving and later restoring that (g,SP) resumes into
	// `morestack on g0`. Skip the switch (return 0 = no preemption); the timer /
	// device IRQ retries next tick, by which time the thread has cleared the
	// 1-instruction window. Placed AFTER the idle-CPU (oldThread==nil) check: that
	// path picks up a NEW thread and never checkpoints the current one, so the
	// guard is irrelevant there and must not suppress its work pickup. amd64-only
	// check; arm64 is immune (stub returns false).
	if gspUnsafeKernelResume(uintptr(framePtr)) {
		return 0
	}

	// MAZ-147 (SKIP): never INVOLUNTARILY preempt g0 while it holds m.locks. The
	// timer-preempt funnel has no m.locks checkpoint, so switching g0 out here leaks
	// the count onto the borrowed m0 — the CONFIRMED dominant leak (PREEMPT-G0-LEAK
	// ×6/9 boots, varied rips; design §8c) behind `schedule: holding locks`. Mirror
	// stock Go's "m.locks ⇒ non-preemptible": leave g0 running; it finishes its short
	// critical section (then preemptible) or reaches lock2 backoff → usleep (the
	// VOLUNTARY yield, checkpointed by R1's save/restore). lock2 active-spin is
	// bounded → no livelock. Placed before the lock AND before boostThread0ForPendingWork
	// so this single early-return skips the WHOLE preemption attempt (the normal scheduler
	// below and the boost) when g0 holds m.locks. (boostThread0ForPendingWork only fires
	// when thread0 is Ready — i.e. NOT the running thread — so it cannot itself switch a
	// running g0 out; the early return covers the preempt path here.) Both arches
	// (arm64 ported, design §10). Reads the LIVE interrupted g from the frame (oldThread.Context
	// isn't refreshed until SaveContextFromFrame below). Mirrors the gspUnsafeKernelResume
	// skip above. (Option A is rejected ONLY for the mandatory-yield usleep path — C1;
	// it is correct here, where preemption is involuntary.)
	if g0PreemptHoldsMLocks(uintptr(framePtr)) {
		return 0
	}

	// Boost thread 0 when kernel work is pending. The userspace-preferring
	// scheduler never picks thread 0 while any userspace thread is ready,
	// so pending LoadMaz/RunMaz/RunShepherd requests can stall indefinitely.
	// When a pending flag is set and we're preempting a non-thread-0 thread,
	// force a switch to thread 0 so it can dispatch the work.
	if oldThread.TID != 0 && hasPendingKernelWork() {
		if ctxPtr := boostThread0ForPendingWork(sf, oldThread, framePtr); ctxPtr != 0 {
			return ctxPtr
		}
	}

	// BEGIN CRITICAL SECTION - protect thread state modifications
	savedDAIF := sf.DisableAndSaveDAIF()
	schedulerLock.Lock()

	// Check if the thread made progress since last preemption/schedule.
	// Compare exception frame PC (where timer interrupted) with saved context PC
	// (where thread was scheduled to resume). Same PC = zero progress.
	frame := (*[40]uint64)(unsafe.Pointer(uintptr(framePtr)))
	if frame[excFramePCIndex] == oldThread.Context.GetPC() {
		if oldThread.TID == 0 {
			atomic.AddUint64(&dbgZeroProgressT0Count, 1)
		} else {
			atomic.AddUint64(&dbgZeroProgressCount, 1)
			// Store last zero-progress details for periodic diagnostic dump
			atomic.StoreUint64(&dbgZPLastTID, uint64(uint16(oldThread.TID)))
			atomic.StoreUint64(&dbgZPLastPC, frame[excFramePCIndex])
			atomic.StoreUint64(&dbgZPLastPS, frame[excFramePSIndex])
		}
	}

	// Save current thread's context from exception frame
	SaveContextFromFrame(uintptr(framePtr))

	// DEBUG: detect kernel-address PC saved for a userspace thread.
	// This would mean preemption happened while the thread was inside
	// a syscall handler, which svcDepth should have prevented.
	// Store in globals (zero nosplit overhead) — printed by EVT periodic dump.
	if oldThread.PID > 0 && frame[excFramePCIndex] >= 0xFFFFFFFF00000000 {
		atomic.StoreUint64(&dbgBadPC, frame[excFramePCIndex])
		atomic.StoreUint64(&dbgBadPS, frame[excFramePSIndex])
		atomic.StoreUint64(&dbgBadTID, uint64(uint16(oldThread.TID)))
		atomic.AddUint64(&dbgBadPCCount, 1)
	}

	// MAZ-204: only preempt a Running thread. The timer can fire while the
	// current thread is already Blocked/Sleeping — clobbering its state to
	// Ready corrupts the scheduler (thread lands on both blocked and ready
	// queues).
	if oldThread.State != ThreadRunning {
		schedulerLock.Unlock()
		sf.EnableAndRestoreDAIF(savedDAIF)
		return 0
	}

	oldThread.State = ThreadReady

	// All threads — including thread 0 — go to TAIL of the ready queue.
	// Thread 0 participates in normal round-robin scheduling. Its idle
	// loop calls YieldToReadyThread() after doing housekeeping work, so
	// it voluntarily donates most of its quantum to other threads.
	pluckFromAllQueues(oldThread.TID)
	GetPerCPU().LocalReadyQueue.PushNoDuplicate(oldThread.TID) // TAIL

	// Reset preemption tracking for the preempted thread
	oldThread.PreemptElapsed = 0

	// Update runtime accounting for preempted thread
	currentTime := sf.CurrentTime(0)
	if oldThread.TicksStartedRunning != 0 {
		oldThread.TotalTicksRunning += currentTime - oldThread.TicksStartedRunning
	}
	oldThread.TicksStartedRunning = 0 // Mark as not running

	// Pick next ready thread — no special-casing for thread 0.
	// All threads are treated equally in the ready queue.
	next := findReadyThreadSchedLockHeld()

	if next == nil {
		// No ready thread — continue current
		oldThread.State = ThreadRunning
		oldThread.StartTick = currentTime
		oldThread.ThreadPreemptDeadline = currentTime + kirq.ThreadPreemptTicks
		oldThread.TicksStartedRunning = currentTime
		atomic.AddUint64(&dbgPreemptNoNextCount, 1)
		if sf.StateCheck != nil {
			sf.StateCheck("preempt-no-next")
		}
		schedulerLock.Unlock()
		sf.EnableAndRestoreDAIF(savedDAIF)
		return 0
	}

	atomic.AddUint64(&dbgPreemptSwitchCount, 1)
	// Shepherd-level tick accounting — only on inter-shepherd switches.
	// On intra-shepherd switches the shepherd's clock keeps running across
	// the thread change; accumulating here would re-add the same interval
	// every time, since we wouldn't clear TicksStartedRunning either.
	if next.PID != oldThread.PID {
		// Stop old shepherd's clock.
		if oldShepherd := proc.FindShepherdBySID(oldThread.PID); oldShepherd != nil && oldShepherd.TicksStartedRunning != 0 {
			oldShepherd.TotalTicksRunning += currentTime - oldShepherd.TicksStartedRunning
			oldShepherd.TicksStartedRunning = 0
		}
		// Start new shepherd's clock.
		if newShepherd := proc.FindShepherdBySID(next.PID); newShepherd != nil {
			newShepherd.TicksStartedRunning = currentTime
		}
	}

	// Switch to new thread (updates both per-CPU and global)
	SetCurrentThreadGlobal(next)
	next.State = ThreadRunning
	next.StartTick = currentTime
	next.ThreadPreemptDeadline = currentTime + kirq.ThreadPreemptTicks
	next.PreemptElapsed = 0                // Fresh time slice
	next.TicksStartedRunning = currentTime // Mark when started running for accounting

	// CRITICAL: Switch TTBR0 if switching to a userspace thread with different page table
	// Without this, userspace threads run with wrong page table and crash!
	// Use the thread's PID as the ASID for TLB tagging - this allows TLB entries
	// from different processes to coexist without requiring flushes on every switch.
	if next.PageTableL0PA != 0 && next.PageTableL0PA != oldThread.PageTableL0PA {
		kmem.SwitchTTBR0WithASID(next.PageTableL0PA, uint16(next.PID))
	}

	// Note: No debug output in preemption path - too deep in nosplit call chain.
	// Debug output happens in other scheduler paths (futex wake, thread exit).
	next.StolenFromCPU = -1 // Clear stolen flag (no debug print possible here)

	if sf.StateCheck != nil {
		sf.StateCheck("preempt-switch-complete")
	}

	// END CRITICAL SECTION
	schedulerLock.Unlock()
	// CRITICAL: Do NOT restore DAIF here!
	// CurrentThread now points to the NEW thread. If we enable interrupts
	// and a timer IRQ fires, SaveContextFromFrame would save the KERNEL's
	// exception frame into the NEW thread's context, corrupting it.
	// The assembly will restore interrupt state via ERET with new SPSR.
	_ = savedDAIF // Keep compiler happy

	if badResumeRIP(next) {
		badResumeHalt(next, "preempt")
	}

	// Deliver pending signals before ERET to this thread.
	if next.PendingSignals != 0 && next.InSignalHandler == 0 {
		deliverSignalHook(next)
	}

	return uint64(uintptr(unsafe.Pointer(&next.Context)))
}

// Exception frame offsets (must match exceptions.s)

// SaveContextFromFrame is defined in save_context_<arch>.go (per-architecture).
// doContextSwitchABI0 is defined in save_context_<arch>.go (per-architecture).

// doContextSwitchImpl performs a context switch from current thread to target
//
// CRITICAL SECTION: This function modifies CurrentThread and thread state.
// Protected by both DAIF and schedulerLock.
//
//go:nosplit
//go:noinline
func doContextSwitchImpl(sf *SchedulerFunc, framePtr uintptr, targetIdx int32) *ThreadContext {
	// BEGIN CRITICAL SECTION - protect thread state modifications
	// MAZ-204: acquire the lock BEFORE saving context. The old order
	// (save → lock) left a window where a wake could mutate the context
	// between publish and save, then have the save clobber the mutation.
	savedDAIF := sf.DisableAndSaveDAIF()
	schedulerLock.Lock()

	// Save current thread's context (now under lock)
	SaveContextFromFrame(framePtr)

	// MAZ-204: mark context as saved and apply any parked wake.
	oldThread := GetCurrentThread()
	if oldThread != nil {
		atomic.StoreUint32(&oldThread.ContextSaved, 1)
		if kind := atomic.LoadUint32(&oldThread.PendingWakeKind); kind != WakeKindNone {
			applyParkedWake(oldThread, kind)
		}
	}

	newThread := threadList.Get(int(targetIdx)) // Get() for reserved slots

	// Clone child register inheritance: copy parent's full register state to the
	// clone child, preserving only the clone-specific overrides (X0=0, X28=new g,
	// SP=new stack, SPSR with IRQs enabled). Without this, the child starts with
	// all registers zeroed except those 5 fields, causing crashes when clone.abi0
	// child code uses inherited callee-saved registers (e.g., X20 for memclr).
	if newThread != nil && newThread.CloneNeedsParentRegs != 0 && oldThread != nil {
		// Save the clone-specific overrides that SetupForCloneChild already set
		childRetVal := newThread.Context.GetReturnValue()    // 0 (child TID)
		childSP := newThread.Context.GetSP()                 // new stack
		childGReg := newThread.Context.GetGRegister()        // new g pointer
		childPState := newThread.Context.GetProcessorState() // parent state with IRQs enabled
		// Copy ALL registers from parent (just saved by SaveContextFromFrame)
		newThread.Context = oldThread.Context
		// Restore clone-specific overrides
		newThread.Context.SetReturnValue(childRetVal)
		// child_stack == 0 is the Linux clone/vfork convention for "share the
		// parent's stack" (MAZ-127: process-flavor clone via Go's rawVforkSyscall
		// passes stack=0). In that case keep the parent's inherited SP — overriding
		// it with 0 leaves the transient running on SP=0, so its first stack access
		// faults (observed: SIGSEGV at addr=0x28). A real thread-flavor clone passes
		// a non-zero child stack, which still overrides as before.
		if childSP != 0 {
			newThread.Context.SetSP(childSP)
		}
		// Only override g register if it was explicitly provided (non-zero).
		// For the kernel overlay (INT $0x80), gp is passed as a syscall arg.
		// For userspace SYSCALL (x86_64), gp is NOT in the syscall args — the
		// Go runtime loads R14=gp before SYSCALL, and it survives in the parent's
		// saved register state. Keeping the parent's R14 gives the child the
		// correct goroutine pointer.
		if childGReg != 0 {
			newThread.Context.SetGRegister(childGReg)
		}
		newThread.Context.SetProcessorState(childPState)

		// CLONE_SETTLS (AMD64): set the child's FS_BASE from the parent's saved
		// clone TLS value. On Linux, clone with CLONE_SETTLS sets the child's
		// FS_BASE before it runs, so the child writes its g pointer to its OWN
		// TLS area (FS:-8), not the parent's. Without this, the child corrupts
		// the parent's g pointer in TLS, leading to GC crashes (#GP).
		if oldThread.SyscallCloneTLS != 0 {
			newThread.Context.SetCloneTLS(oldThread.SyscallCloneTLS)
			oldThread.SyscallCloneTLS = 0 // consumed
		}

		newThread.CloneNeedsParentRegs = 0
	}

	// Update both per-CPU and global CurrentThread
	SetCurrentThreadGlobal(newThread)

	// Get current time for preemption tracking
	currentTime := sf.CurrentTime(0)

	// Target thread is now running (it was already popped from ready queue
	// by the caller, so no need to remove it here)

	// Save preemption tracking state for old thread before switching.
	// Runtime tick accounting is updated unconditionally (regardless of state)
	// because the caller may have already changed the state (e.g., futex sets
	// ThreadBlockedFutex before calling context switch). If we only update when
	// ThreadRunning, blocked threads keep a stale TicksStartedRunning and the
	// print function adds phantom time.
	oldPID := ShepherdId(-1)
	if oldThread != nil {
		oldPID = oldThread.PID

		// Always accumulate ticks and clear TicksStartedRunning
		if oldThread.TicksStartedRunning != 0 {
			oldThread.TotalTicksRunning += currentTime - oldThread.TicksStartedRunning
		}
		oldThread.TicksStartedRunning = 0 // Mark as not running

		if oldThread.State == ThreadRunning {
			// Save elapsed time so we can restore it when this thread resumes
			oldThread.PreemptElapsed = currentTime - oldThread.StartTick

			oldThread.State = ThreadReady
			// Pluck first in case oldThread is already in queue
			pluckFromAllQueues(oldThread.TID)
			enqueueReadySchedLockHeld(oldThread)
		}

		// Shepherd-level tick accounting: stop old shepherd's clock if switching to a different shepherd
		if newThread != nil && newThread.PID != oldPID {
			if oldShepherd := proc.FindShepherdBySID(oldThread.PID); oldShepherd != nil && oldShepherd.TicksStartedRunning != 0 {
				oldShepherd.TotalTicksRunning += currentTime - oldShepherd.TicksStartedRunning
				oldShepherd.TicksStartedRunning = 0
			}
		}
	}

	// New thread becomes running
	if newThread == nil {
		schedulerLock.Unlock()
		sf.EnableAndRestoreDAIF(savedDAIF)
		return nil
	}

	// MAZ-147 Option B (save half): g0 is now DEFINITELY being switched away to a
	// real newThread (past the nil-guard — placing this earlier could zero
	// g0.m.locks while g0 keeps running on a no-switch return, losing the count),
	// still under schedulerLock + IRQs-off. If the outgoing context is g0 holding
	// m.locks, stash+zero it so the borrowed m0 presents 0 to foreign code. The
	// matching re-arm is at the resume chokepoint (amd64 load_context_and_iretq;
	// arm64 the CTX_RESTORE_TO_FRAME sites via mlockRearmFromFrame) — g0 is woken
	// by the PREEMPTION funnel, not this one (see design doc §8 / §10, OPEN #1).
	// No-op for any non-g0 outgoing context.
	mlockCheckpointSave(oldThread)

	// (SVC switch breadcrumbs removed for performance)
	newThread.State = ThreadRunning
	// Restore StartTick from saved elapsed time so preemption tracking
	// continues from where it left off.
	newThread.StartTick = currentTime - newThread.PreemptElapsed
	// Calculate remaining time for deadline (threshold - elapsed = remaining)
	// If elapsed >= threshold, deadline will be at or before currentTime (immediate preemption)
	if newThread.PreemptElapsed < kirq.ThreadPreemptTicks {
		newThread.ThreadPreemptDeadline = currentTime + (kirq.ThreadPreemptTicks - newThread.PreemptElapsed)
	} else {
		newThread.ThreadPreemptDeadline = currentTime // Preempt immediately on next tick
	}

	// Mark when this thread started running for runtime accounting
	newThread.TicksStartedRunning = currentTime

	// Start new shepherd's clock if switching to a different shepherd
	if newThread.PID != oldPID {
		if newShepherd := proc.FindShepherdBySID(newThread.PID); newShepherd != nil {
			newShepherd.TicksStartedRunning = currentTime
		}
	}

	// Switch TTBR0 if the new thread has a different page table
	// This is needed when switching between different userspace processes (shepherds)
	// Use the thread's PID as the ASID for TLB tagging.
	oldPageTable := uintptr(0)
	if oldThread != nil {
		oldPageTable = oldThread.PageTableL0PA
	}
	// Switch TTBR0 if page table is different
	if newThread.PageTableL0PA != 0 && newThread.PageTableL0PA != oldPageTable {
		kmem.SwitchTTBR0WithASID(newThread.PageTableL0PA, uint16(newThread.PID))
	}

	if sf.StateCheck != nil {
		sf.StateCheck("context-switch-complete")
	}

	// END CRITICAL SECTION
	schedulerLock.Unlock()
	// CRITICAL: Do NOT restore DAIF here!
	// CurrentThread now points to the NEW thread. If we enable interrupts
	// and a timer IRQ fires, SaveContextFromFrame would save the KERNEL's
	// exception frame into the NEW thread's context, corrupting it.
	// The assembly will restore interrupt state via ERET with new SPSR.
	_ = savedDAIF // Keep compiler happy

	if badResumeRIP(newThread) {
		badResumeHalt(newThread, "ctxswitch")
	}

	return &newThread.Context
}

// readyThreadWithKind applies kind's context mutation (if any) to t, then
// marks it Ready and enqueues it: at the head of its ready queue when head is
// set, at the tail otherwise.
// The caller must hold schedulerLock and know t.ContextSaved != 0 — t's
// context is only valid to mutate once doContextSwitchImpl has saved it.
//
//go:nosplit
func readyThreadWithKind(t *Thread, kind uint32, head bool) {
	switch kind {
	case WakeKindRewind:
		t.Context.RewindToSyscall()
		t.Context.RestoreSyscallArg0(t.SoftIRQSlotArg)
		t.Context.RestoreSyscallNum(t.SoftIRQSyscallNum)
	case WakeKindRetVal:
		t.Context.SetReturnValue(uint64(t.PendingWakeRetVal))
	}
	t.State = ThreadReady
	if head {
		enqueueReadyPrioritySchedLockHeld(t)
	} else {
		enqueueReadySchedLockHeld(t)
	}
}

// applyParkedWake applies a wake that arrived before the context was saved.
// Called under schedulerLock from doContextSwitchImpl after SaveContextFromFrame.
// The thread's context is now valid, so we can safely apply the mutation and
// ready the thread. It goes to the tail of the queue whichever kind of wake
// parked it; a priority wake has left PriorityWoken set, which the scheduler's
// priority pass honours wherever the thread is queued.
//
//go:nosplit
func applyParkedWake(t *Thread, kind uint32) {
	atomic.AddUint64(&parkedWakeApplied, 1)
	if owner := proc.FindShepherdBySID(t.PID); owner != nil {
		atomic.AddUint64(&owner.ParkedWakesApplied, 1)
	}
	atomic.StoreUint32(&t.PendingWakeKind, WakeKindNone)
	readyThreadWithKind(t, kind, false)
}

// wakeOrPark is the publish→save race fix's core primitive: if t's context
// has not yet been saved (t is mid context-switch on another CPU, or is the
// running thread that has marked itself blocked and not switched away yet),
// the wake is recorded as a pending kind for doContextSwitchImpl/applyParkedWake
// to apply once the context is valid. Otherwise it's safe to apply the wake
// immediately. Caller must hold schedulerLock. kind is WakeKindNoMutate,
// WakeKindRewind, or WakeKindRetVal (with t.PendingWakeRetVal already set).
//
// It reports whether t is Ready now (false: the wake is parked).
//
// This function and its variants below are the ONLY code that may decide
// between applying and parking a wake (MAZ-279). The decision used to be
// written out by hand at seven wake sites, and two more readied a thread
// without it; kmazarin/proc's TestWakeHandshakeHasOneImplementation keeps it
// in one place.
//
//go:nosplit
func wakeOrPark(t *Thread, kind uint32) bool {
	return wakeOrParkAt(t, kind, false)
}

// wakeOrParkHead is wakeOrPark for a thread that should run before the ones
// already queued: it goes to the head of its ready queue.
//
//go:nosplit
func wakeOrParkHead(t *Thread, kind uint32) bool {
	return wakeOrParkAt(t, kind, true)
}

// wakeOrParkAt makes the decision for wakeOrPark and its variants, which are
// the names to call.
//
//go:nosplit
func wakeOrParkAt(t *Thread, kind uint32, head bool) bool {
	if atomic.LoadUint32(&t.ContextSaved) == 0 {
		atomic.StoreUint32(&t.PendingWakeKind, kind)
		return false
	}
	readyThreadWithKind(t, kind, head)
	return true
}

// wakeOrParkPriority is wakeOrParkHead for a thread woken from a blocking IPC
// state (uring recv or send, io_uring): it also sets PriorityWoken, which the
// scheduler's priority pass looks for (see the field's comment).
//
//go:nosplit
func wakeOrParkPriority(t *Thread, kind uint32) bool {
	t.PriorityWoken = true
	return wakeOrParkHead(t, kind)
}

// GetThreadContext returns a pointer to a thread's context by index
//
//go:nosplit
func GetThreadContext(idx uintptr) *ThreadContext {
	if idx >= MaxThreads {
		return nil
	}
	t := threadList.Get(int(idx))
	if t == nil {
		return nil
	}
	return &t.Context
}

// GetThread returns a pointer to a thread entry by index
//
//go:nosplit
func GetThread(idx uintptr) *Thread {
	if idx >= MaxThreads {
		return nil
	}
	return threadList.Get(int(idx))
}

// printTickDistributionNoSplit is a no-op retained for call-site compatibility.
//
//go:nosplit
func printTickDistributionNoSplit(now uint64) {
}

// PrintTickDistribution is a no-op retained for call-site compatibility.
func PrintTickDistribution() {
}

// PrintThreadStateSummary is a no-op retained for call-site compatibility.
func PrintThreadStateSummary() {
}
