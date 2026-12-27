//go:build amd64

package main

import (
	"unsafe"
)

// Per-exception-frame save-state extension (MAZ-139 DoD #1/#2). On every
// exception entry, common_exception_entry anchors the GPR frame base in BP and
// reserves excFrameExtSize bytes just below it before dispatching. The region
// holds THIS nesting level's PRIVATE save-state, so a nested exception writes
// its own copy at its own stack address and can never clobber an outer level's
// — the defect this ticket fixes for state that used to live in single globals.
//
// Layout, as offsets from the lowered SP (= BP - excFrameExtSize), low to high:
//
//	[excFrameTLSGOff]   interrupted kernel g, from FS_BASE-8 (0 for user mode)
//	[excFrameVecOff]    currentVector       — interrupt/exception vector (DoD #2)
//	[excFrameCanaryOff] D2 nested-clobber canary
//	[excFrameFSBaseOff] interrupted kernel FS_BASE (0 for user mode)
//	[excFrameXMMOff]    XMM snapshot (256 B) — X0..X15 (DoD #1); lands at framePtr-256
//
// excFrameExtSize is 16-byte aligned (288 = 18×16). The 256→288 growth is one
// slice of the per-level IST (2 KiB) / RSP0 (8 KiB) stride budget; the
// ISTOVF/RSPOVF tripwires bound nesting depth. Exported to assembly via
// go_asm.h as $const_excFrame* — these Go consts are the ONLY definition.
const (
	excFrameExtSize   = 288 // bytes reserved below the GPR frame base (BP)
	excFrameTLSGOff   = 0   // interrupted kernel g (from the lowered SP)
	excFrameVecOff    = 8   // currentVector slot (DoD #2 SLICE 2)
	excFrameCanaryOff = 16  // D2 canary slot
	excFrameFSBaseOff = 24  // interrupted kernel FS_BASE
	excFrameXMMOff    = 32  // XMM snapshot base; = framePtr-256
)

// excFrameCanaryMagic tags the D2 canary. common_exception_entry stamps the
// canary slot with (lowered SP) XOR this magic — per-level distinct (each level's
// SP differs) AND recognizable (an unwritten/garbage slot won't match). At
// exception_return the verify recomputes SP^magic and compares; a mismatch means
// the per-frame slot was reached by another nesting level (the fix is NOT live /
// a regression) and fires the ALARM. Exported to asm via go_asm.h.
const excFrameCanaryMagic = 0xD2CA11A7 // "D2 canary"; fits a 32-bit XORQ immediate

// interruptedRIP is the x86 software equivalent of ARM64's ELR_EL1 register.
// common_exception_entry stashes the interrupted RIP (exception frame offset
// 128) here on EVERY exception entry, so readELR_EL1() can return it from any
// handler. Like ELR_EL1 it holds the most-recent exception's PC and is valid
// only until the next exception clobbers it. Global (single-CPU);
// per-CPU-ize when x86 goes SMP.
//
// MAZ-139 DoD#2: intentionally NOT moved into the per-exception-frame extension
// (unlike the kernel TLS-g and the vector). This IS the software model of
// ELR_EL1, which on real hardware is a single register a nested exception
// overwrites — so "most-recent, clobbered by nesting" is the faithful semantics,
// not a bug to fix. Its sole reader, readELR_EL1, is a NOSPLIT|NOFRAME asm stub
// with no framePtr, called from scheduler context (threads.go's [SCHEDLK-VIOLATION]
// diagnostic), so a per-frame slot is unreachable from it anyway. The read is
// documented "valid only when called early"; under nesting it reports the
// innermost level's PC, acceptable for that best-effort debug print. Frame-storing
// it would diverge amd64 from the ARM64 ELR_EL1 behavior it mirrors.
var interruptedRIP uint64

// currentVector holds the interrupt/exception vector number for the in-flight
// entry. The ISR stubs write it (·currentVector(SB)) before jumping to
// common_exception_entry, which reads it once at dispatch and (MAZ-139 DoD#2)
// stashes it into THIS level's per-frame slot. Go-owned (the svcDepth pattern,
// no asm GLOBL) so vectorFromFrame is unit-testable; per-CPU-ize for SMP.
var currentVector uint64

// vectorFromFrame returns the interrupt/exception vector for the exception level
// whose GPR frame base is framePtr. The unhandled-fault path sources its vector
// here (via HandleUnhandledExceptionAsm) instead of the global currentVector: a
// nested exception clobbers the global between an outer entry and the outer's
// functional read, but each level's per-frame slot is private. MAZ-139 DoD#2.
//
//go:nosplit
func vectorFromFrame(framePtr uintptr) uint64 {
	return *(*uint64)(unsafe.Pointer(framePtr - excFrameExtSize + excFrameVecOff))
}

// SaveContextFromFrame saves the current thread's context from an x86_64 exception frame.
//
// Frame layout (pushed by exception handler):
//
//	[0]=RAX [1]=RBX [2]=RCX [3]=RDX [4]=RSI [5]=RDI [6]=RBP
//	[7]=R8 [8]=R9 [9]=R10 [10]=R11 [11]=R12 [12]=R13 [13]=R14 [14]=R15
//	[15]=error_code [16]=RIP [17]=CS [18]=RFLAGS [19]=RSP [20]=SS
//
// frameaudit:save — must populate every ThreadContext field.
//
//go:nosplit
//go:noinline
func SaveContextFromFrame(framePtr uintptr) {
	t := GetCurrentThread()
	if t == nil {
		return
	}
	if framePtr == 0 {
		return
	}
	frame := (*[21]uint64)(unsafe.Pointer(framePtr))

	t.Context.RAX = frame[0]
	t.Context.RBX = frame[1]
	t.Context.RCX = frame[2]
	t.Context.RDX = frame[3]
	t.Context.RSI = frame[4]
	t.Context.RDI = frame[5]
	t.Context.RBP = frame[6]
	t.Context.R8 = frame[7]
	t.Context.R9 = frame[8]
	t.Context.R10 = frame[9]
	t.Context.R11 = frame[10]
	t.Context.R12 = frame[11]
	t.Context.R13 = frame[12]
	t.Context.R14 = frame[13]
	t.Context.R15 = frame[14]
	// frame[15] = error code, not saved to ThreadContext
	t.Context.RIP = frame[16]
	t.Context.CS = frame[17]
	t.Context.RFLAGS = frame[18]
	t.Context.RSP = frame[19]
	t.Context.SS = frame[20]
	// For user-mode exceptions, savedExcFSBase holds the user's FS_BASE
	// (saved by common_exception_entry before switching to kernel TLS).
	// For kernel-mode exceptions (CS=0x08), it saved FS_BASE and the g there in
	// this exception level's extension of the frame. Take both as they were: g
	// can differ from R14 for a moment, and the thread sorts that out itself
	// when it continues (MAZ-287).
	if frame[17] == kernelCS {
		ext := framePtr - excFrameExtSize
		t.Context.FSBase = *(*uint64)(unsafe.Pointer(ext + excFrameFSBaseOff))
		t.Context.TLSG = *(*uint64)(unsafe.Pointer(ext + excFrameTLSGOff))
	} else {
		t.Context.FSBase = savedExcFSBase
		// MAZ-135: capture the SECOND g home — the live user TLS-g at
		// [user-FS_BASE - 8]. Entry only switched FS_BASE + wrote the KERNEL TLS,
		// so the USER TLS slot still holds the interrupted thread's g (= curg even
		// when R14 is the stale g0 of systemstack's exit window). Restore this one,
		// not frame R14. Ring-0 read of the user TLS page is safe (SMAP effectively
		// off; the page is mapped — the thread was using g via it).
		if savedExcFSBase != 0 {
			t.Context.TLSG = *(*uint64)(unsafe.Pointer(uintptr(savedExcFSBase - 8)))
		} else {
			t.Context.TLSG = frame[13]
		}
	}
	// Copy XMM state from THIS exception level's per-frame slot to per-thread
	// context. MAZ-139 DoD#1: common_exception_entry no longer saves XMM to the
	// single global xmmSaveArea (which an inner nested exception would clobber);
	// it now saves the interrupted XMM into the per-exception-frame extension —
	// the 256-byte region at framePtr-256 (= excFrameExtSize-excFrameXMMOff below
	// the GPR frame; the scalar save-state for DoD#2 sits below it). Read it from
	// there so a thread suspended mid-handler is rescheduled (via
	// load_context_and_iretq) with its OWN XMM, not whatever the innermost
	// exception happened to leave behind.
	copy(t.Context.XMM[:], (*[256]byte)(unsafe.Pointer(framePtr-256))[:])
	// MAZ-136: no IST or RSP0 state is saved per context — TSS.IST1 AND
	// TSS.RSP0 are global nesting cursors; the abandoning handler's level
	// on each is retired by load_context_and_iretq itself (IST ROTATION and
	// RSP0 ROTATION banners, exceptions_amd64.s).
}

// doContextSwitchABI0 is the ABI0 entry point for context switching.
// Called from assembly via DoContextSwitch stub with 2 arguments.
// targetPtr is a pointer to ThreadContext (returned by getSyscallSwitchTargetInternal).
//
//go:nosplit
//go:noinline
func doContextSwitchABI0(framePtr uint64, targetPtr uint64) uint64 {
	targetCtx := (*ThreadContext)(unsafe.Pointer(uintptr(targetPtr)))

	targetIdx := int32(-1)
	for i := int32(0); i < MaxThreads; i++ {
		if &threadList.Data[i].Context == targetCtx {
			targetIdx = i
			break
		}
	}

	if targetIdx < 0 {
		return 0
	}

	ctx := doContextSwitchImpl(&NormalSchedulerFunc, uintptr(framePtr), targetIdx)
	return uint64(uintptr(unsafe.Pointer(ctx)))
}
