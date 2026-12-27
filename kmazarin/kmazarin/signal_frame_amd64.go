//go:build amd64

package main

import (
	"mazzy/kmazarin/kmem"
	"mazzy/kmazarin/usermode"
)

// x86_64 signal frame layout constants.
// These match the Linux kernel's ucontext/sigcontext structs for x86_64.
const (
	amd64UcontextSize    = 936 // sizeof(ucontext_t)
	amd64SiginfoSize     = 128 // sizeof(siginfo_t)
	amd64SignalFrameSize = amd64UcontextSize + amd64SiginfoSize + 16 // +16 alignment

	// Offsets within ucontext_t
	amd64UcFlags   = 0  // uc_flags (uint64)
	amd64UcLink    = 8  // uc_link (uint64)
	amd64UcStack   = 16 // uc_stack (ss_sp=16, ss_flags=24, ss_size=32)
	amd64UcSigctx  = 40 // uc_mcontext / sigcontext starts here
	amd64UcSigmask = 296 // uc_sigmask (128 bytes)

	// Offsets within sigcontext (relative to amd64UcSigctx)
	scR8     = 0
	scR9     = 8
	scR10    = 16
	scR11    = 24
	scR12    = 32
	scR13    = 40
	scR14    = 48
	scR15    = 56
	scRDI    = 64
	scRSI    = 72
	scRBP    = 80
	scRBX    = 88
	scRDX    = 96
	scRAX    = 104
	scRCX    = 112
	scRSP    = 120
	scRIP    = 128
	scEFLAGS = 136
	scCS     = 144 // uint16
	scGS     = 146 // uint16
	scFS     = 148 // uint16
	// pad at 150
	scERR    = 152
	scTRAPNO = 160
	scOLDMASK = 168
	scCR2     = 176
	scFPSTATE = 184 // pointer to fpstate
)

// BuildSignalFrame builds a signal frame on the thread's gsignal stack
// and modifies the ThreadContext to enter sigtramp.
//
// Fault info (faultAddr, siCode) is read from thread.SignalFaultAddr and
// thread.SignalSiCode. Callers must set these before calling BuildSignalFrame.
// For software signals (tgkill, etc.) they should be left as 0.
//
// The signal frame is in userspace memory, so all writes go through the kernel
// linear map (VA→PA walk + KernelVAOffset) since direct userspace access is
// blocked by SMAP on x86_64.
//
// It returns false when the program gave the kernel a signal stack or a handler
// that cannot be used. The caller must then end the program; the thread's
// Context is unchanged.
//
//go:nosplit
func BuildSignalFrame(thread *Thread, signum int, action *SignalAction) bool {
	signalSP := thread.SignalSP
	l0PA := thread.PageTableL0PA

	// Allocate space on signal stack (grows downward)
	frameSP := signalSP - uint64(amd64SignalFrameSize)
	frameSP &= ^uint64(0xF) // 16-byte align
	// The return address goes below the frame.
	retAddrSP := frameSP - 8
	if !signalStackHolds(thread, retAddrSP) || !usermode.PC(action.Handler) {
		return false
	}

	// NOTE: Signal stack pages must already be backed by physical memory.
	// The sigaltstack runtime overlay pre-touches the top 2 pages to trigger
	// demand paging in userspace before the kernel needs to write the frame.

	// Pointers to siginfo and ucontext within the frame
	siginfoAddr := frameSP
	uctxAddr := frameSP + uint64(amd64SiginfoSize)

	// Zero the entire frame, and the return address, through kernel mapping.
	// This fails if a page of it is not there. The writes below are to the
	// same pages, so they cannot fail.
	if !kmem.ZeroUserMemoryWithL0(uintptr(retAddrSP), uintptr(amd64SignalFrameSize)+8, l0PA) {
		return false
	}

	// --- Populate siginfo ---
	siPtr := uintptr(siginfoAddr)
	kmem.WriteUserInt32WithL0(siPtr, int32(signum), l0PA)   // si_signo
	kmem.WriteUserInt32WithL0(siPtr+4, 0, l0PA)             // si_errno
	kmem.WriteUserInt32WithL0(siPtr+8, thread.SignalSiCode, l0PA)        // si_code (e.g., SEGV_MAPERR)
	// si_addr at offset 16 (after 4 bytes padding for alignment)
	kmem.WriteUserUint64WithL0(siPtr+16, thread.SignalFaultAddr, l0PA) // si_addr (fault address)

	// --- Populate ucontext ---
	ucPtr := uintptr(uctxAddr)

	// Save registers from ThreadContext into sigcontext
	scBase := ucPtr + amd64UcSigctx
	kmem.WriteUserUint64WithL0(scBase+scR8, thread.Context.R8, l0PA)
	kmem.WriteUserUint64WithL0(scBase+scR9, thread.Context.R9, l0PA)
	kmem.WriteUserUint64WithL0(scBase+scR10, thread.Context.R10, l0PA)
	kmem.WriteUserUint64WithL0(scBase+scR11, thread.Context.R11, l0PA)
	kmem.WriteUserUint64WithL0(scBase+scR12, thread.Context.R12, l0PA)
	kmem.WriteUserUint64WithL0(scBase+scR13, thread.Context.R13, l0PA)
	kmem.WriteUserUint64WithL0(scBase+scR14, thread.Context.R14, l0PA)
	kmem.WriteUserUint64WithL0(scBase+scR15, thread.Context.R15, l0PA)
	kmem.WriteUserUint64WithL0(scBase+scRDI, thread.Context.RDI, l0PA)
	kmem.WriteUserUint64WithL0(scBase+scRSI, thread.Context.RSI, l0PA)
	kmem.WriteUserUint64WithL0(scBase+scRBP, thread.Context.RBP, l0PA)
	kmem.WriteUserUint64WithL0(scBase+scRBX, thread.Context.RBX, l0PA)
	kmem.WriteUserUint64WithL0(scBase+scRDX, thread.Context.RDX, l0PA)
	kmem.WriteUserUint64WithL0(scBase+scRAX, thread.Context.RAX, l0PA)
	kmem.WriteUserUint64WithL0(scBase+scRCX, thread.Context.RCX, l0PA)
	kmem.WriteUserUint64WithL0(scBase+scRSP, thread.Context.RSP, l0PA)
	kmem.WriteUserUint64WithL0(scBase+scRIP, thread.Context.RIP, l0PA)
	kmem.WriteUserUint64WithL0(scBase+scEFLAGS, thread.Context.RFLAGS, l0PA)
	kmem.WriteUserUint16WithL0(scBase+scCS, uint16(thread.Context.CS), l0PA)
	kmem.WriteUserUint64WithL0(scBase+scCR2, thread.SignalFaultAddr, l0PA) // CR2 (fault address)

	// uc_stack: record the signal stack info
	kmem.WriteUserUint64WithL0(ucPtr+amd64UcStack, thread.SignalStackBase, l0PA)      // ss_sp
	kmem.WriteUserInt32WithL0(ucPtr+amd64UcStack+8, _SS_ONSTACK, l0PA)                // ss_flags
	kmem.WriteUserUint64WithL0(ucPtr+amd64UcStack+16, thread.SignalStackSize, l0PA)   // ss_size

	// Store ucontext address for rt_sigreturn to find later
	thread.SignalUctxAddr = uctxAddr

	// --- Modify ThreadContext to enter sigtramp ---
	// System V calling convention: RDI=sig, RSI=siginfo, RDX=ucontext
	thread.Context.RDI = uint64(signum)
	thread.Context.RSI = siginfoAddr
	thread.Context.RDX = uctxAddr

	// Push restorer address on signal stack as return address
	// (sigtramp will RET to this address, which calls rt_sigreturn)
	// Only use action.Restorer if SA_RESTORER flag is set in the action flags.
	// Without this check, garbage in the sa_restorer field (e.g., signal mask bits)
	// gets used as the return address, causing crashes.
	restorerAddr := uint64(sigreturnTrampolinePC)
	if action.Flags&_SA_RESTORER != 0 && action.Restorer != 0 {
		restorerAddr = action.Restorer
	}
	// Place return address below the frame (x86_64 CALL convention)
	kmem.WriteUserUint64WithL0(uintptr(retAddrSP), restorerAddr, l0PA)

	thread.Context.RSP = retAddrSP
	thread.Context.RIP = action.Handler

	thread.Context.RFLAGS = usermode.HandlerRFLAGS(thread.Context.RFLAGS)

	// RBP = 0 for clean frame
	thread.Context.RBP = 0
	// R14 (g), FSBase remain as-is — sigtrampgo reads g from TLS
	return true
}

// RestoreFromSignalFrame copies the registers in the signal frame back into the
// thread's Context. The program can have changed them, so what it may not have
// is left out: the code goes on in user mode with interrupts on.
//
// FSBase is not in the frame. It is a register that a handler can change for
// good, with arch_prctl, so the system call exit puts the live one in Context.
//
// It returns false when the program cannot go on: the frame cannot be read, or
// its PC is not a user address. Context is then a mix of old and new.
func RestoreFromSignalFrame(t *Thread) bool {
	ucPtr := uintptr(t.SignalUctxAddr)
	if ucPtr == 0 {
		return false
	}

	l0PA := t.PageTableL0PA
	ok := true
	reg := func(off uintptr) uint64 {
		v, read := kmem.ReadUserUint64WithL0(ucPtr+amd64UcSigctx+off, l0PA)
		ok = ok && read
		return v
	}
	t.Context.R8 = reg(scR8)
	t.Context.R9 = reg(scR9)
	t.Context.R10 = reg(scR10)
	t.Context.R11 = reg(scR11)
	t.Context.R12 = reg(scR12)
	t.Context.R13 = reg(scR13)
	t.Context.R14 = reg(scR14)
	t.Context.R15 = reg(scR15)
	t.Context.RDI = reg(scRDI)
	t.Context.RSI = reg(scRSI)
	t.Context.RBP = reg(scRBP)
	t.Context.RBX = reg(scRBX)
	t.Context.RDX = reg(scRDX)
	t.Context.RAX = reg(scRAX)
	t.Context.RCX = reg(scRCX)
	t.Context.RSP = reg(scRSP)
	t.Context.RIP = reg(scRIP)
	t.Context.RFLAGS = usermode.RFLAGS(reg(scEFLAGS))
	t.Context.CS = userCS
	t.Context.SS = userSS

	t.SignalUctxAddr = 0 // Consumed
	return ok && usermode.PC(t.Context.RIP)
}
