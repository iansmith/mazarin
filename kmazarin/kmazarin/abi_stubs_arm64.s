// abi_stubs_arm64.s - ABI0 entry points for functions called from assembly
//
// When assembly in this package calls main·functionName, Go expects ABI0 entry
// points. These stubs provide ABI0 wrappers that read arguments from the stack
// and call the ABIInternal implementations with arguments in registers.

#include "textflag.h"
#include "frame_dsl_arm64.h"

// SyscallDispatch is called from exceptions_arm64.s
// Go signature: func SyscallDispatch(syscallNum, arg0, arg1, arg2, arg3, arg4, arg5 uint64) int64
// ABI0: 7 args (56 bytes) + 1 return (8 bytes) = 64 bytes
//
// Tail-call to the internal function. The .abi0 wrapper will read args from
// our caller's stack (which is exactly where they were placed by exceptions_arm64.s).
// This avoids adding to the nosplit stack chain.
TEXT ·SyscallDispatch(SB), NOSPLIT, $0-64
	JMP	·syscallDispatchInternal(SB)

// IRQDispatch is called from exceptions_arm64.s
// Go signature: func IRQDispatch(irqNum uint64, framePtr uintptr, elr, spEl0 uint64) (newELR, newSP, newLR uint64, doPreempt bool)
// ABI0: 4 args (32 bytes) + 4 returns (32 bytes) = 64 bytes
//
// Tail-call to internal function. The internal's .abi0 wrapper reads from our stack.
TEXT ·IRQDispatch(SB), NOSPLIT, $0-64
	JMP	·irqDispatchInternal(SB)

// TimerIRQHandler is called from exceptions_arm64.s for timer IRQs
// Go signature: func TimerIRQHandler(irqNum uint64, framePtr uintptr, elr, spEl0 uint64) (newELR, newSP, newLR uint64, doPreempt bool)
// ABI0: 4 args (32 bytes) + 4 returns (32 bytes) = 64 bytes
TEXT ·TimerIRQHandler(SB), NOSPLIT, $0-64
	JMP	·timerIRQHandlerInternal(SB)

// HandlePageFaultAsm is called from data_abort in exceptions_arm64.s
// Go signature: func HandlePageFaultAsm(faultAddr uint64) uint64
// ABI0: 1 arg (8 bytes) + 1 return (8 bytes) = 16 bytes
// Returns 1 if handled, 0 if not.
//
// ARM64 does not need NOSPLIT here: SP_EL1 (exception stack, 16KB) is above
// g0.stackguard0, so the stack check passes. NOSPLIT would exceed the 792-byte
// nosplit chain limit due to ExceptionVectorTable's 352-byte frame.
TEXT ·HandlePageFaultAsm(SB), $0-16
	JMP	·handlePageFaultInternal(SB)

// HandleUserPageFaultAsm is called from el0_sync_handler for data aborts from EL0
// Go signature: func HandleUserPageFaultAsm(faultAddr, isPermFault uint64) uint64
// ABI0: 2 args (16 bytes) + 1 return (8 bytes) = 24 bytes
// Returns 1 if handled, 0 if not.
TEXT ·HandleUserPageFaultAsm(SB), $0-24
	JMP	·handleUserPageFaultInternal(SB)

// GetSyscallSwitchTarget returns context switch target set by syscall handlers
// Go signature: func GetSyscallSwitchTarget() uint64
// ABI0: 0 args + 1 return (8 bytes) = 8 bytes
// Returns thread node pointer as uint64, 0 = no switch needed
//
// CRITICAL: Cannot use JMP tail-call for functions with return values!
// The .abi0 wrapper writes returns relative to its entry SP, but our caller
// reads from a different offset. Must use CALL and copy return value.
TEXT ·GetSyscallSwitchTarget(SB), NOSPLIT, $16-8
	// Frame: 16 bytes local (for internal's return) + 8 bytes for our return
	// Call internal - it will write return to 8(SP) relative to its entry
	CALL	·getSyscallSwitchTargetInternal(SB)
	// Internal wrote return to 8(SP) where SP is our frame
	// Load it and store to our return slot
	MOVD	8(RSP), R0
	MOVD	R0, ret+0(FP)
	RET

// DoContextSwitch saves current context and returns new context pointer
// Go signature: func DoContextSwitch(framePtr uint64, targetPtr uint64) uint64
// ABI0: 2 args (16 bytes) + 1 return (8 bytes) = 24 bytes
// targetPtr is thread node pointer (not index)
//
// CRITICAL: Cannot use JMP tail-call for functions with return values!
TEXT ·DoContextSwitch(SB), NOSPLIT, $32-24
	// Load args from our caller's frame
	MOVD	framePtr+0(FP), R0
	MOVD	targetPtr+8(FP), R1
	// Store to our local frame for internal call
	MOVD	R0, 8(RSP)
	MOVD	R1, 16(RSP)
	// Call internal
	CALL	·doContextSwitchABI0(SB)
	// Load return from internal's return slot and store to ours
	MOVD	24(RSP), R0
	MOVD	R0, ret+16(FP)
	RET

// SetSyscallELR stores the ELR for current syscall
// Go signature: func SetSyscallELR(elr uint64)
// ABI0: 1 arg (8 bytes) + 0 return = 8 bytes
TEXT ·SetSyscallELR(SB), NOSPLIT, $0-8
	JMP	·setSyscallELRInternal(SB)

// SetSyscallSPSR stores the SPSR for current syscall
// Go signature: func SetSyscallSPSR(spsr uint64)
// ABI0: 1 arg (8 bytes) + 0 return = 8 bytes
TEXT ·SetSyscallSPSR(SB), NOSPLIT, $0-8
	JMP	·setSyscallSPSRInternal(SB)

// SetSyscallCloneRegs is a no-op on ARM64 (clone stores on child stack).
TEXT ·SetSyscallCloneRegs(SB), NOSPLIT, $0-24
	RET

// CheckThreadPreemption checks if thread preemption is needed and performs switch
// Go signature: func CheckThreadPreemption(framePtr uint64) uint64
// ABI0: 1 arg (8 bytes) + 1 return (8 bytes) = 16 bytes
// Returns pointer to new ThreadContext if switch happened, 0 otherwise
TEXT ·CheckThreadPreemption(SB), NOSPLIT, $0-16
	JMP	·checkThreadPreemptionInternal(SB)

// CheckKernelGoroutinePreempt checks kernel goroutine async preemption.
// Go signature: func CheckKernelGoroutinePreempt(framePtr uint64) uint64
// ABI0: 1 arg (8 bytes) + 1 return (8 bytes) = 16 bytes
// NOT NOSPLIT: calls isAsyncSafePoint (exception stack > g0.stackguard0).
TEXT ·CheckKernelGoroutinePreempt(SB), $0-16
	JMP	·checkKernelGoroutinePreemptInternal(SB)

// ThreadExitAsm tail-call stub
// Called from exception handler to kill faulting user thread.
// Returns pointer to next ThreadContext (0 if no threads left).
TEXT ·ThreadExitAsm(SB), NOSPLIT, $0-8
	JMP	·threadExitInternal(SB)

// TerminateShepherdAsm tail-call stub
// Go signature: func TerminateShepherdAsm(pid uint64, status int64) uint64
// ABI0: 2 args (16 bytes) + 1 return (8 bytes) = 24 bytes
TEXT ·TerminateShepherdAsm(SB), NOSPLIT, $0-24
	JMP	·terminateShepherdInternal(SB)

// HandleUnhandledExceptionAsm tail-call stub
// Go signature: func HandleUnhandledExceptionAsm(excInfo, faultAddr, faultPC uint64) uint64
// ABI0: 3 args (24 bytes) + 1 return (8 bytes) = 32 bytes
// NOT NOSPLIT: Same as HandlePageFaultAsm — exception stack is above g0.stackguard0.
TEXT ·HandleUnhandledExceptionAsm(SB), $0-32
	JMP	·handleUnhandledExceptionInternal(SB)

// ============================================================================
// YieldToReadyThread - Save thread 0 context and ERET to next ready thread
// ============================================================================
// Saves ALL registers of the current thread (thread 0) into its ThreadContext,
// puts it on the ready queue, then ERETs to the next ready thread.
// When thread 0 is scheduled back via timer preemption, execution resumes
// at the instruction after the call to YieldToReadyThread.
//
// If no other thread is ready, returns without yielding.
//
// ThreadContext fields are named through go_asm.h (ThreadContext_X and so
// on); the two WORD-encoded stores below (X18, X28) rely on X being the first
// field. The FP/SIMD state moves through FP_SAVE and FP_RESTORE
// (frame_dsl_arm64.h), as at every other site (MAZ-226). The caller is Go
// code that made an ordinary call, so it expects no vector register to
// survive, but it does expect its FPCR back, and the context loaded on the
// way out may belong to a thread that was preempted in the middle of FP work.
//
// Both halves are frameaudit regions. kmazarin/proc's
// TestFrameauditCoversFPStateAtEverySite audits this file.
//
TEXT ·YieldToReadyThread(SB), NOSPLIT|NOFRAME, $0-0
	// Check CurrentThread using R0 (caller-saved) to preserve R20 (callee-saved).
	// This matters when called directly (JMP from kmazarinYieldImpl) rather than
	// via SVC exception handler — we must preserve callee-saved regs for the
	// no-switch return path (yield_restore_return).
	MOVD	·CurrentThread(SB), R0
	CBZ	R0, yield_no_thread

	// Compute context pointer: R0 = &Thread.Context
	MOVD	·ThreadContextOffset(SB), R1
	ADD	R1, R0

	// Interrupts off from before the first store until the ERET (which takes
	// them from the new thread's SPSR) or the no-switch return below. A timer
	// interrupt that preempts this thread stores the registers it finds in
	// this same ThreadContext. Taken after the save and before
	// SaveThread0AndYield masks interrupts itself, it replaced the caller's
	// resume point with one inside SaveThread0AndYield: the thread then woke
	// with its deadline already used up and yielded again on every resume,
	// until nothing else was ready (MAZ-279). R2 is caller-saved and holds the
	// caller's DAIF until it goes into the saved SPSR.
	MRS	DAIF, R2
	MSR	$2, DAIFSet

	// FRAME-SAVE-BEGIN yield-to-ready
	// Save original R20 BEFORE clobbering it
	MOVD	R20, ThreadContext_X+160(R0)  // ThreadContext offset 160 = X20

	// Now use R20 as context pointer
	MOVD	R0, R20

	// Save callee-saved registers and key registers into ThreadContext.
	// R0 and R1 are already clobbered (context ptr, offset) — they're caller-saved
	// so wrong values don't affect the return path. The ERET path loads from the
	// NEW thread's context, so stale R0/R1 in THIS thread's context is harmless.

	// Save X0-X27 (offsets 0-216)
	STP	(R0, R1), ThreadContext_X+0(R20)
	STP	(R2, R3), ThreadContext_X+16(R20)
	STP	(R4, R5), ThreadContext_X+32(R20)
	STP	(R6, R7), ThreadContext_X+48(R20)
	STP	(R8, R9), ThreadContext_X+64(R20)
	STP	(R10, R11), ThreadContext_X+80(R20)
	STP	(R12, R13), ThreadContext_X+96(R20)
	STP	(R14, R15), ThreadContext_X+112(R20)
	STP	(R16, R17), ThreadContext_X+128(R20)
	// X18 (platform register) - can't use R18 in Go asm, encode directly
	WORD	$0xF9004A92  // STR X18, [X20, #144]  (offset 18*8=144)
	// X19 - save individually
	MOVD	R19, ThreadContext_X+152(R20)
	// X20 - already saved at offset 160 above (original value, before clobbering)
	// X21-X27
	MOVD	R21, ThreadContext_X+168(R20)
	STP	(R22, R23), ThreadContext_X+176(R20)
	STP	(R24, R25), ThreadContext_X+192(R20)
	STP	(R26, R27), ThreadContext_X+208(R20)

	// Save X28 (g register) - can't use R28 in Go asm, use MRS/encode
	// x28 is the g pointer; we need to read it
	WORD	$0xF900729C  // STR X28, [X20, #224]  (offset 28*8=224)

	// Save X29 (FP) and X30 (LR)
	STP	(R29, R30), ThreadContext_X+232(R20)

	// [MAZ-193] Capture the REAL processor state. This block previously
	// assumed the caller always runs at EL1t and hardcoded both values:
	//   MOVD RSP, R0        // "current SP = SP_EL0 since we're in EL1t"
	//   MOVD $0x4, R0       // "EL1t mode, all exceptions unmasked"
	// Both are false when the caller yields from HANDLER context (EL1h) —
	// which pushStringFull does on console backpressure (xfertest's
	// [constest] stage forces exactly this). The hardcode then wrote an
	// exception-stack address into the thread's SP and mislabelled the
	// mode as EL1t with all exceptions unmasked; the later ERET resumed
	// handler code at EL1t/DAIF=0 on an SP_EL0 alias of the exception
	// stack (fatal signature: E:00 EL=1), and force-unmasked DAIF on
	// every legitimate thread-0 yield-resume (MAZ-192).
	//
	// SPSel selects which SP is live: 0 = SP_EL0 (EL1t), 1 = SP_EL1 (EL1h).
	MRS	SPSel, R1
	CBZ	R1, yield_sp_el0_is_rsp
	// EL1h: RSP is SP_EL1 (the shared exception stack), NOT this thread's
	// stack. Save SP_EL0 instead — but NOTE: for an EL0-originated
	// exception (the common case) SP_EL0 still holds the USERSPACE SP at
	// this point (exception entry saves/restores it in the trap frame but
	// never repoints it), so even this "truthful" save does NOT produce a
	// resumable context — SP_EL1 is one shared stack and is never restored
	// per-thread. EL1h callers must not park: pushStringFull refuses at
	// the call site (drops instead); a self-enforcing guard here is
	// MAZ-196. This branch exists so a future violation saves honest
	// state for the post-mortem rather than a mislabelled EL1t context.
	MRS	SP_EL0, R0
	B	yield_sp_saved
yield_sp_el0_is_rsp:
	MOVD	RSP, R0
yield_sp_saved:
	MOVD	R0, ThreadContext_SP(R20)

	// Save ELR = LR (return address — where to resume when scheduled back)
	MOVD	R30, ThreadContext_ELR(R20)

	// SPSR = the caller's DAIF (bits 9:6 — identical layout in DAIF and
	// SPSR_EL1), read into R2 before interrupts were masked, OR the real mode
	// M[3:0]: 4 = EL1t, 5 = EL1h. R1 still holds SPSel.
	ADD	$4, R1, R1
	ORR	R1, R2, R0
	MOVD	R0, ThreadContext_SPSR(R20)

	// V0-V31, FPSR, FPCR. R0 is free again.
	FP_SAVE(R20, ThreadContext_FPSR, ThreadContext_FPCR, ThreadContext_V, R0)
	// FRAME-SAVE-END

	// Save LR in R19 before CALL clobbers it (R30).
	// Original R19 is already saved to ThreadContext at offset 152 above.
	MOVD	R30, R19

	// Call SaveThread0AndYield() which returns context pointer in R0
	// func SaveThread0AndYield() uint64
	SUB	$16, RSP
	CALL	·SaveThread0AndYield(SB)
	MOVD	8(RSP), R20  // R20 = context pointer (first return value)
	ADD	$16, RSP

	// Restore LR from R19 (CALL clobbered R30)
	MOVD	R19, R30

	// Check if we got a thread to switch to
	CBZ	R20, yield_restore_return

	// ========================================================
	// ERET to new thread. Restore convention: ELR/SPSR/SP_EL0 from the
	// ThreadContext first, then all GPRs — X28 (g) first via R0 as temp,
	// R0/R1 reloaded after, and the context base register (R20) last.
	// ========================================================

	// FRAME-RESTORE-BEGIN yield-to-ready
	// V0-V31, FPSR, FPCR of the thread being resumed. Nothing is called
	// between here and the ERET.
	FP_RESTORE(R20, ThreadContext_FPSR, ThreadContext_FPCR, ThreadContext_V, R0)

	// Load ELR_EL1
	MOVD	ThreadContext_ELR(R20), R0
	MSR	R0, ELR_EL1

	// Load SPSR_EL1
	MOVD	ThreadContext_SPSR(R20), R0
	MSR	R0, SPSR_EL1

	// MAZ-197 pre-ERET resume guard: reject a poisoned (ELR,SPSR) pair
	// immediately before this ERET — the last instant it is still data.
	// Re-read the values just written to hardware via MRS into R0/R1
	// (R0 is a rolling temp here anyway, about to be reassigned below).
	// R2/R3/R4 are free (not yet reloaded by the GPR restore below); R20
	// (the new thread's context pointer) MUST stay untouched — it is used
	// all the way through the GPR restore below.
	//
	// Deliberately branch-free except the final conditional branch: see
	// exceptions_arm64.s's sync_return guard for why (a merge label
	// between here and the ERET would clip the disassembly-based
	// structural test's backward-scan window and hide these checks from
	// it). This site's own halt (yield_bad_resume_halt, below) mirrors
	// exceptions_arm64.s's maz197_bad_resume_halt but can't reuse it
	// directly — local labels don't cross .s files in Go asm.
	MRS	ELR_EL1, R0
	MRS	SPSR_EL1, R1
	AND	$0x1F, R1, R4              // R4 = SPSR mode bits (M[4:0])
	CMP	$5, R4                     // NE iff mode != EL1h
	MOVD	·vectorBlobHi(SB), R3
	CCMP	NE, R3, $0, $4             // if mode!=EL1h: NE' iff blobHi!=0 (published); else force NE=false
	MOVD	·vectorBlobLo(SB), R2
	CCMP	NE, R0, R2, $0             // if mode-bad && published: HS iff ELR>=blobLo; else force HS=false
	CCMP	HS, R0, R3, $2             // if ...&&ELR>=blobLo: LO iff ELR<blobHi; else force LO=false
	BLO	yield_bad_resume_halt      // all four hold: poisoned pair
	// Not taken: falls straight through to the SPSel switch — no label.

	// Switch to EL1h mode to safely set SP_EL0
	MOVD	$1, R0
	MSR	R0, SPSel  // SPSel=1 means use SP_EL1

	// Load SP_EL0
	MOVD	ThreadContext_SP(R20), R0
	MSR	R0, SP_EL0

	// I-cache and TLB invalidation
	WORD	$0xD508751F  // IC IALLU
	DSB	$15
	WORD	$0xD508871F  // TLBI VMALLE1
	DSB	$15
	ISB	$15

	// Load all GPRs from new thread's ThreadContext
	// X28 (g register) first using R0 as temp
	MOVD	ThreadContext_X+224(R20), R0
	WORD	$0xAA0003FC  // MOV X28, X0

	// Load other GPRs
	LDP	ThreadContext_X+16(R20), (R2, R3)
	LDP	ThreadContext_X+32(R20), (R4, R5)
	LDP	ThreadContext_X+48(R20), (R6, R7)
	LDP	ThreadContext_X+64(R20), (R8, R9)
	LDP	ThreadContext_X+80(R20), (R10, R11)
	LDP	ThreadContext_X+96(R20), (R12, R13)
	LDP	ThreadContext_X+112(R20), (R14, R15)
	LDP	ThreadContext_X+128(R20), (R16, R17)
	MOVD	ThreadContext_X+152(R20), R19
	MOVD	ThreadContext_X+168(R20), R21
	LDP	ThreadContext_X+176(R20), (R22, R23)
	LDP	ThreadContext_X+192(R20), (R24, R25)
	LDP	ThreadContext_X+208(R20), (R26, R27)
	LDP	ThreadContext_X+232(R20), (R29, R30)

	// Reload R0, R1 (corrupted by X28 load)
	LDP	ThreadContext_X+0(R20), (R0, R1)

	// Load R20 LAST
	MOVD	ThreadContext_X+160(R20), R20
	// FRAME-RESTORE-END

	// Barriers and ERET
	DSB	$15
	ISB	$15
	ERET
	DSB	$15
	ISB	$15

// yield_bad_resume_halt — MAZ-197: a poisoned (ELR,SPSR) pair was about to
// be ERET'd here (PC inside the exception-vector handler blob, paired with
// an SPSR mode that is not EL1h). Mirrors exceptions_arm64.s's
// maz197_bad_resume_halt; kept separate because local labels don't cross
// .s files in Go asm, and this is the only guarded ERET in this file.
// Never returns; the thread is dead, so every register is free.
// In: R0 = ELR_EL1, R1 = SPSR_EL1.
yield_bad_resume_halt:
	MOVD	$0xFFFFFFFF09000000, R12  // UART_BASE (see exceptions_arm64.s)
	MOVD	$'\r', R13; MOVB	R13, (R12)
	MOVD	$'\n', R13; MOVB	R13, (R12)
	MOVD	$'[', R13; MOVB	R13, (R12)
	MOVD	$'M', R13; MOVB	R13, (R12)
	MOVD	$'A', R13; MOVB	R13, (R12)
	MOVD	$'Z', R13; MOVB	R13, (R12)
	MOVD	$'1', R13; MOVB	R13, (R12)
	MOVD	$'9', R13; MOVB	R13, (R12)
	MOVD	$'7', R13; MOVB	R13, (R12)
	MOVD	$']', R13; MOVB	R13, (R12)
	MOVD	$' ', R13; MOVB	R13, (R12)
	MOVD	$'B', R13; MOVB	R13, (R12)
	MOVD	$'A', R13; MOVB	R13, (R12)
	MOVD	$'D', R13; MOVB	R13, (R12)
	MOVD	$' ', R13; MOVB	R13, (R12)
	MOVD	$'R', R13; MOVB	R13, (R12)
	MOVD	$'E', R13; MOVB	R13, (R12)
	MOVD	$'S', R13; MOVB	R13, (R12)
	MOVD	$'U', R13; MOVB	R13, (R12)
	MOVD	$'M', R13; MOVB	R13, (R12)
	MOVD	$'E', R13; MOVB	R13, (R12)
	MOVD	$' ', R13; MOVB	R13, (R12)
	MOVD	$'E', R13; MOVB	R13, (R12)
	MOVD	$'L', R13; MOVB	R13, (R12)
	MOVD	$'R', R13; MOVB	R13, (R12)
	MOVD	$'=', R13; MOVB	R13, (R12)
	MOVD	R0, R14
	MOVD	$60, R15
yield_halt_elr_hex:
	LSR	R15, R14, R13
	AND	$0xF, R13
	CMP	$10, R13
	BLO	yield_halt_elr_digit
	ADD	$('A'-10), R13
	B	yield_halt_elr_emit
yield_halt_elr_digit:
	ADD	$'0', R13
yield_halt_elr_emit:
	MOVB	R13, (R12)
	SUBS	$4, R15
	BPL	yield_halt_elr_hex
	MOVD	$' ', R13; MOVB	R13, (R12)
	MOVD	$'S', R13; MOVB	R13, (R12)
	MOVD	$'P', R13; MOVB	R13, (R12)
	MOVD	$'S', R13; MOVB	R13, (R12)
	MOVD	$'R', R13; MOVB	R13, (R12)
	MOVD	$'=', R13; MOVB	R13, (R12)
	MOVD	R1, R14
	MOVD	$60, R15
yield_halt_spsr_hex:
	LSR	R15, R14, R13
	AND	$0xF, R13
	CMP	$10, R13
	BLO	yield_halt_spsr_digit
	ADD	$('A'-10), R13
	B	yield_halt_spsr_emit
yield_halt_spsr_digit:
	ADD	$'0', R13
yield_halt_spsr_emit:
	MOVB	R13, (R12)
	SUBS	$4, R15
	BPL	yield_halt_spsr_hex
	MOVD	$' ', R13; MOVB	R13, (R12)
	MOVD	$'S', R13; MOVB	R13, (R12)
	MOVD	$'I', R13; MOVB	R13, (R12)
	MOVD	$'T', R13; MOVB	R13, (R12)
	MOVD	$'E', R13; MOVB	R13, (R12)
	MOVD	$'=', R13; MOVB	R13, (R12)
	MOVD	$'5', R13; MOVB	R13, (R12)
	MOVD	$'\r', R13; MOVB	R13, (R12)
	MOVD	$'\n', R13; MOVB	R13, (R12)
yield_bad_resume_loop:
	B	yield_bad_resume_loop

yield_restore_return:
	// No thread to switch to — return normally.
	// Thread 0's context was saved but SaveThread0AndYield undid the queue change.
	// R30 (LR) was already restored from R19 above.
	// R19 is clobbered (was used to temp-save LR) — restore from ThreadContext.
	// R20 is clobbered (has return value 0) — restore from ThreadContext.
	MOVD	·CurrentThread(SB), R0
	MOVD	·ThreadContextOffset(SB), R1
	ADD	R1, R0
	MOVD	ThreadContext_X+152(R0), R19  // restore original R19
	MOVD	ThreadContext_X+160(R0), R20  // restore original R20
	// The caller's interrupt state last: once interrupts are on, a
	// preemption may overwrite the ThreadContext read above.
	MOVD	ThreadContext_SPSR(R0), R0
	AND	$0x3C0, R0
	MSR	R0, DAIF
	RET

yield_no_thread:
	// CurrentThread is nil — nothing to do
	RET

// readELR_EL1 returns ELR_EL1 — the interrupted PC. When called early in an
// exception/IRQ handler (before ELR is clobbered or ERET runs), this is the PC
// of the code that was running when the exception was taken. Used by the
// [SCHEDLK-VIOLATION] detector to identify who held schedulerLock with IRQs
// enabled when the timer fired.
//
// func readELR_EL1() uint64
TEXT ·readELR_EL1(SB), NOSPLIT|NOFRAME, $0-8
	MRS	ELR_EL1, R0
	MOVD	R0, ret+0(FP)
	RET

// inHandlerContextASM returns SPSel: nonzero = running on SP_EL1, the
// shared exception stack (EL1h handler context). pushStringFull uses it
// to refuse to park from handler context (MAZ-193) — a suspended
// mid-handler continuation lives on the shared exception stack, which is
// never restored per-thread, so it cannot be legally resumed.
//
// func inHandlerContextASM() uint64
TEXT ·inHandlerContextASM(SB), NOSPLIT|NOFRAME, $0-8
	MRS	SPSel, R0
	MOVD	R0, ret+0(FP)
	RET

// ============================================================================
// FP/SIMD state self-test helpers (MAZ-226; context_marshal_arm64.go)
// ============================================================================
// The fpStateArea offsets come from go_asm.h, like the ThreadContext ones.

// func fpStateRoundTrip(src, dst *fpStateArea)
// Loads the FP/SIMD state from src with FP_RESTORE and stores it to dst with
// FP_SAVE: the two macros every save and restore site uses. Puts the caller's
// FPCR and FPSR back. The vector registers are the caller's to lose.
TEXT ·fpStateRoundTrip(SB), NOSPLIT, $0-16
	MOVD	src+0(FP), R0
	MOVD	dst+8(FP), R1
	MRS	FPCR, R2
	MRS	FPSR, R3
	FP_RESTORE(R0, fpStateArea_FPSR, fpStateArea_FPCR, fpStateArea_V, R4)
	FP_SAVE(R1, fpStateArea_FPSR, fpStateArea_FPCR, fpStateArea_V, R4)
	MSR	R2, FPCR
	MSR	R3, FPSR
	RET

// func fpStateLoadAndPeek(src *fpStateArea, out *[6]uint64)
// Loads the state from src with FP_RESTORE, then reads six of the registers
// with instructions that are not part of the macros: V0 low, V1 high, V30
// low, V31 high, FPSR, FPCR. A round trip cannot tell whether both macros
// agree on a wrong slot for a register; this can, for the registers it reads.
TEXT ·fpStateLoadAndPeek(SB), NOSPLIT, $0-16
	MOVD	src+0(FP), R0
	MOVD	out+8(FP), R1
	MRS	FPCR, R2
	MRS	FPSR, R3
	FP_RESTORE(R0, fpStateArea_FPSR, fpStateArea_FPCR, fpStateArea_V, R4)
	VMOV	V0.D[0], R4
	MOVD	R4, 0(R1)
	VMOV	V1.D[1], R4
	MOVD	R4, 8(R1)
	VMOV	V30.D[0], R4
	MOVD	R4, 16(R1)
	VMOV	V31.D[1], R4
	MOVD	R4, 24(R1)
	MRS	FPSR, R4
	MOVD	R4, 32(R1)
	MRS	FPCR, R4
	MOVD	R4, 40(R1)
	MSR	R2, FPCR
	MSR	R3, FPSR
	RET
