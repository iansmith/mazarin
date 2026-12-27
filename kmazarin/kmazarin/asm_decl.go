package main

// Assembly function declarations — architecture-neutral.
// Each function has a per-architecture assembly implementation.
// ARM64-specific declarations are in asm_decl_arm64.go.

//go:nosplit
func GetExceptionVectorBase() uintptr

// ExceptionVectorTable has NO Go declaration — it's a pure assembly symbol
// used only by diplomat's ELF symbol lookup. Without a Go declaration,
// the linker emits "main.ExceptionVectorTable" (no .abi0 suffix).

//go:nosplit
func SetVBAR(addr uintptr)

//go:nosplit
func ReadVBAR() uintptr

// EnableIRQs is deliberately unpaired — see the note at its asm definition.
// To mask, use ksync.SaveAndDisableIRQs via the irq.go wrappers.
//
//go:nosplit
func EnableIRQs()

// SaveAndDisableIRQs / RestoreIRQs are Go wrappers over the single canonical
// ksync implementation — see irq.go (MAZ-167).

// readELR_EL1 returns ELR_EL1 (the interrupted PC). Valid only when called early
// in an exception/IRQ handler. Used by the [SCHEDLK-VIOLATION] detector to print
// the PC of whoever held schedulerLock with IRQs enabled.
//
//go:nosplit
func readELR_EL1() uint64

// inHandlerContextASM reports whether the caller is running on the shared
// exception stack (handler context). ARM64: returns SPSel (nonzero = EL1h).
// amd64: always 0 — its handler chains are resumable by design (MAZ-136
// global IST/RSP0 rotation cursors), so parking from handler context is
// legal there. Used by pushStringFull to refuse to park from handler
// context (MAZ-193).
//
//go:nosplit
func inHandlerContextASM() uint64

//go:nosplit
func GetGRegister() uint64

//go:nosplit
func GetPC() uint64

// HandlePageFaultAsm is the ABI0 entry point for the page fault handler.
// Called from exception handler assembly.
// Takes faultAddr as argument, returns bool (1=handled, 0=not handled).
//
//go:nosplit
func HandlePageFaultAsm(faultAddr uint64) uint64

// HandleUserPageFaultAsm is the ABI0 entry point for userspace page fault handler.
// Called from exception handler for page faults from userspace.
// Handles demand paging for mmap'd regions.
// Takes faultAddr and isPermFault, returns bool (1=handled, 0=not handled).
//
//go:nosplit
func HandleUserPageFaultAsm(faultAddr, isPermFault uint64) uint64

// GetSyscallSwitchTarget returns the context switch target set by syscall handlers.
// The value is a pointer to the target ThreadContext; 0 means no switch.
// Called from assembly after DispatchSyscall returns.
//
//go:nosplit
func GetSyscallSwitchTarget() int64

// SignalAtSyscallExit is signalAtSyscallExit for the assembly.
//
//go:nosplit
func SignalAtSyscallExit(framePtr uint64) uint64

// DoContextSwitch saves current context from frame, returns new context to load.
// framePtr = exception frame pointer
// targetIdx is the target ThreadContext pointer, not an index: the assembly
// passes all 8 bytes, whatever the declared type.
// Returns the new thread's ThreadContext pointer, or 0 if no thread owns the target.
//
//go:nosplit
func DoContextSwitch(framePtr uint64, targetIdx int32) uint64

// SetSyscallELR stores the return address for the current syscall.
// Called by assembly before DispatchSyscall so clone can get the proper return address.
//
//go:nosplit
func SetSyscallELR(elr uint64)

// SetSyscallSPSR stores the processor state for the current syscall.
// Called by assembly before DispatchSyscall so clone can get the proper processor state.
//
//go:nosplit
func SetSyscallSPSR(spsr uint64)

// SetSyscallCloneRegs saves R12/R13/R9 from the exception frame for clone.
// On AMD64, the standard Go runtime's clone keeps mp(R13)/gp(R9)/fn(R12) in
// registers instead of storing them on the child stack.
//
//go:nosplit
func SetSyscallCloneRegs(r12, r13, r9 uint64)

// CheckThreadPreemption checks if the current thread should be preempted.
// If preemption is needed, saves current thread context, switches to next ready thread.
// framePtr = exception frame pointer containing saved registers
// Returns pointer to new ThreadContext if switch happened, 0 otherwise.
// Called from timer IRQ handler after NeedsThreadPreempt is set.
//
//go:nosplit
func CheckThreadPreemption(framePtr uint64) uint64

// CheckKernelGoroutinePreempt checks if the Go runtime has requested async
// preemption of the current kernel goroutine (via m.signalPending, set by
// preemptM). If the interrupted code is at an async-safe point, injects
// asyncPreempt into the exception frame so the goroutine will be preempted
// when ERET/IRET restores the modified frame.
//
// framePtr = exception frame pointer containing saved registers
// Returns 1 if asyncPreempt was injected, 0 otherwise.
// Called from timer IRQ handler when interrupted code is kernel mode with svcDepth==0.
//
// NOT nosplit: calls runtime.isAsyncSafePoint which walks pclntab.
// Safe because exception stack address > g0.stackguard0, so stack check passes.
func CheckKernelGoroutinePreempt(framePtr uint64) uint64

// HandleUnhandledExceptionAsm is the ABI0 entry point for handling unhandled
// userspace exceptions (data abort, instruction abort, illegal instruction, etc.).
// Maps hardware exception to signal, delivers to handler or kills shepherd.
// Args: excInfo (ESR/vector), faultAddr (FAR/CR2), faultPC (ELR/RIP)
// Returns a ThreadContext pointer: the current thread's, set up to enter its
// signal handler; or 1 after a kill, when the caller must switch to the syscall
// switch target. 0 means there is no current thread or no thread left.
// NOT nosplit: exception stack is above g0.stackguard0, stack check passes.
func HandleUnhandledExceptionAsm(excInfo, faultAddr, faultPC uint64) uint64

// YieldToReadyThread saves the current thread's registers into its
// ThreadContext, puts the thread on the ready queue, and switches to the next
// ready thread. The saved thread later resumes at the instruction after the call.
// If no other thread is available, returns without yielding.
//
//go:nosplit
func YieldToReadyThread()

// sigreturnTrampoline issues the rt_sigreturn syscall.
// Called when sigtramp returns (via LR/return address on stack).
// This function must never return.
//
//go:nosplit
func sigreturnTrampoline()

// getSigreturnTrampolineAddr returns the address of sigreturnTrampoline.
//
//go:nosplit
func getSigreturnTrampolineAddr() uintptr
