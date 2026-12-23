//go:build arm64

package main

import (
	"mazzy/kmazarin/klog"
	"mazzy/kmazarin/kmem"
)

// ARM64 signal frame layout constants.
// These match the Go runtime's ucontext/sigcontext structs in defs_linux_arm64.go.
const (
	arm64UcontextSize   = 4560 // sizeof(ucontext)
	arm64SiginfoSize    = 128  // sizeof(siginfo)
	arm64SignalFrameSize = arm64UcontextSize + arm64SiginfoSize + 16 // +16 for alignment

	// Offsets within ucontext_t
	ucFlags        = 0   // uc_flags
	ucLink         = 8   // uc_link
	ucStack        = 16  // uc_stack.ss_sp
	ucStackFlags   = 24  // uc_stack.ss_flags
	ucStackSize    = 32  // uc_stack.ss_size
	ucSigmask      = 40  // uc_sigmask
	ucMcontext     = 176 // uc_mcontext (sigcontext starts here)

	// Offsets within sigcontext (relative to uc_mcontext)
	scFaultAddr = 0   // fault_address
	scRegs      = 8   // regs[0] (X0)
	scSP        = 256 // sp (0x100 from sigcontext start)
	scPC        = 264 // pc (0x108)
	scPstate    = 272 // pstate (0x110)

	// Absolute offsets within ucontext (ucMcontext + sc*)
	ucMcontextRegs   = ucMcontext + scRegs   // 184 = regs[0]
	ucMcontextSP     = ucMcontext + scSP     // 432 = sp
	ucMcontextPC     = ucMcontext + scPC     // 440 = pc
	ucMcontextPstate = ucMcontext + scPstate // 448 = pstate

	// sigcontext.__reserved: 4096 bytes of records, each starting with a
	// {magic uint32, size uint32} header, ended by a header of zeros. It is
	// 16-byte aligned, so it starts 288 bytes into sigcontext.
	scReserved         = 288
	ucReserved         = ucMcontext + scReserved // 464
	ucReservedSize     = 4096
	sigRecordHeaderLen = 8

	// The fpsimd_context record, as Linux lays it out (asm/sigcontext.h):
	// header, fpsr uint32, fpcr uint32, then V0-V31 as 32 x 128 bits.
	fpsimdMagic      = 0x46508001
	fpsimdSize       = 528
	fpsimdFPSROffset = 8
	fpsimdFPCROffset = 12
	fpsimdVOffset    = 16
)

// BuildSignalFrame builds a signal frame on the thread's gsignal stack
// and modifies the ThreadContext to enter sigtramp.
//
// faultAddr: the faulting address (for hardware faults; 0 for software signals)
// siCode: the si_code value for siginfo (e.g., SEGV_MAPERR; 0 for software signals)
//
// The signal frame is in userspace memory, so all writes go through the kernel
// linear map (VA→PA walk + KernelVAOffset) since direct userspace access is
// blocked by PAN (ARM64) / SUM (RISC-V) / SMAP (x86_64).
//
//go:nosplit
func BuildSignalFrame(thread *Thread, signum int, action *SignalAction) {
	// Determine signal stack to use
	signalSP := thread.SignalSP
	if signalSP == 0 {
		klog.Errf("[signal] ERROR: no signal stack for TID=%d\n", thread.TID)
		return
	}

	l0PA := thread.PageTableL0PA

	// Allocate space on signal stack (grows downward)
	frameSP := signalSP - uint64(arm64SignalFrameSize)
	frameSP &= ^uint64(0xF) // 16-byte align

	// NOTE: Signal stack pages must already be backed by physical memory.
	// The sigaltstack runtime overlay pre-touches the top 2 pages to trigger
	// demand paging in userspace before the kernel needs to write the frame.

	// Pointers to siginfo and ucontext within the frame
	siginfoAddr := frameSP
	uctxAddr := frameSP + uint64(arm64SiginfoSize)

	// Zero the entire frame through kernel mapping
	kmem.ZeroUserMemoryWithL0(uintptr(frameSP), uintptr(arm64SignalFrameSize), l0PA)

	// --- Populate siginfo ---
	siPtr := uintptr(siginfoAddr)
	kmem.WriteUserInt32WithL0(siPtr, int32(signum), l0PA)   // si_signo
	kmem.WriteUserInt32WithL0(siPtr+4, 0, l0PA)             // si_errno
	kmem.WriteUserInt32WithL0(siPtr+8, thread.SignalSiCode, l0PA)        // si_code (e.g., SEGV_MAPERR)
	// si_addr at offset 16 (after 4 bytes padding for alignment)
	kmem.WriteUserUint64WithL0(siPtr+16, thread.SignalFaultAddr, l0PA) // si_addr (fault address)

	// --- Populate ucontext ---
	ucPtr := uintptr(uctxAddr)

	// Write fault_address into sigcontext (offset 0 from uc_mcontext)
	kmem.WriteUserUint64WithL0(ucPtr+ucMcontext+scFaultAddr, thread.SignalFaultAddr, l0PA)

	// Save all general-purpose registers from ThreadContext into ucontext
	for i := 0; i < 31; i++ {
		kmem.WriteUserUint64WithL0(ucPtr+ucMcontextRegs+uintptr(i)*8, thread.Context.X[i], l0PA)
	}
	kmem.WriteUserUint64WithL0(ucPtr+ucMcontextSP, thread.Context.SP, l0PA)
	kmem.WriteUserUint64WithL0(ucPtr+ucMcontextPC, thread.Context.ELR, l0PA)
	kmem.WriteUserUint64WithL0(ucPtr+ucMcontextPstate, thread.Context.SPSR, l0PA)

	// The FP/SIMD state goes in an fpsimd_context record, the first record
	// of __reserved, where a Linux program looks for it. The frame was
	// zeroed above, so the record after it is already the terminator.
	// The handler starts with the interrupted code's FP/SIMD registers, as
	// on Linux; rt_sigreturn puts back what is in this record (MAZ-226).
	fpPtr := ucPtr + ucReserved
	kmem.WriteUserUint32WithL0(fpPtr, fpsimdMagic, l0PA)
	kmem.WriteUserUint32WithL0(fpPtr+4, fpsimdSize, l0PA)
	kmem.WriteUserUint32WithL0(fpPtr+fpsimdFPSROffset, uint32(thread.Context.FPSR), l0PA)
	kmem.WriteUserUint32WithL0(fpPtr+fpsimdFPCROffset, uint32(thread.Context.FPCR), l0PA)
	for i := range thread.Context.V {
		kmem.WriteUserUint64WithL0(fpPtr+fpsimdVOffset+uintptr(i)*8, thread.Context.V[i], l0PA)
	}

	// uc_stack: record the signal stack info
	kmem.WriteUserUint64WithL0(ucPtr+ucStack, thread.SignalStackBase, l0PA)      // ss_sp
	kmem.WriteUserInt32WithL0(ucPtr+ucStackFlags, _SS_ONSTACK, l0PA)             // ss_flags
	kmem.WriteUserUint64WithL0(ucPtr+ucStackSize, thread.SignalStackSize, l0PA)  // ss_size

	// Store ucontext address for rt_sigreturn to find later
	thread.SignalUctxAddr = uctxAddr

	// --- Modify ThreadContext to enter sigtramp ---
	// R0 = signal number
	thread.Context.X[0] = uint64(signum)
	// R1 = pointer to siginfo
	thread.Context.X[1] = siginfoAddr
	// R2 = pointer to ucontext
	thread.Context.X[2] = uctxAddr
	// SP = signal stack (below the frame we just built)
	thread.Context.SP = frameSP
	// PC = sigtramp address (registered as sa_handler during initsig)
	thread.Context.ELR = action.Handler
	// LR = sigreturn trampoline
	// Only use action.Restorer if SA_RESTORER flag is set in the action flags.
	// Without this check, garbage in the sa_restorer field (e.g., signal mask bits)
	// gets used as the return address, causing crashes.
	if action.Flags&_SA_RESTORER != 0 && action.Restorer != 0 {
		thread.Context.X[30] = action.Restorer
	} else {
		thread.Context.X[30] = uint64(sigreturnTrampolinePC)
	}
	// R28 (g register) remains as-is — sigtrampgo reads g from ucontext.regs[28]
	// R29 (FP) = 0 for clean frame
	thread.Context.X[29] = 0
	// SPSR remains unchanged (same EL, same interrupt state)
}

// RestoreFromSignalFrame reads the ucontext from the signal frame and
// copies register values back into the thread's Context.
//
//go:nosplit
func RestoreFromSignalFrame(t *Thread) {
	ucPtr := uintptr(t.SignalUctxAddr)
	if ucPtr == 0 {
		return
	}

	l0PA := t.PageTableL0PA

	// Restore GPRs from ucontext.uc_mcontext.regs[0..30]
	for i := 0; i < 31; i++ {
		val, ok := kmem.ReadUserUint64WithL0(ucPtr+ucMcontextRegs+uintptr(i)*8, l0PA)
		if ok {
			t.Context.X[i] = val
		}
	}
	if val, ok := kmem.ReadUserUint64WithL0(ucPtr+ucMcontextSP, l0PA); ok {
		t.Context.SP = val
	}
	if val, ok := kmem.ReadUserUint64WithL0(ucPtr+ucMcontextPC, l0PA); ok {
		t.Context.ELR = val
	}
	if val, ok := kmem.ReadUserUint64WithL0(ucPtr+ucMcontextPstate, l0PA); ok {
		t.Context.SPSR = val
	}

	restoreFPSIMDFromSignalFrame(t, ucPtr+ucReserved, l0PA)

	t.SignalUctxAddr = 0 // Consumed
}

// restoreFPSIMDFromSignalFrame finds the fpsimd_context record in the
// __reserved area at resPtr and copies it into the thread's Context.
//
// It walks the records as Linux does, so a handler may have put other records
// first. The walk ends at a zero header, at a header whose size is not a
// multiple of 16, is smaller than a header or runs past the area, or at a
// word that cannot be read.
//
// When there is no fpsimd_context record of the right size, the thread's FP/SIMD
// state is NOT restored: the thread goes on with what Context holds, which is
// what its registers were when it was last switched out or when the signal
// was delivered, whichever came later. That is logged, since a frame the kernel
// built always has the record and only a handler that overwrote it can remove
// it. Linux kills the process with SIGSEGV in that case; the kernel has no
// path yet that ends a process from inside rt_sigreturn.
//
//go:nosplit
func restoreFPSIMDFromSignalFrame(t *Thread, resPtr uintptr, l0PA uintptr) {
	for off := uintptr(0); off+sigRecordHeaderLen <= ucReservedSize; {
		head, ok := kmem.ReadUserUint64WithL0(resPtr+off, l0PA)
		if !ok {
			break
		}
		magic, size := uint32(head), uintptr(head>>32)
		if magic == 0 && size == 0 {
			break // terminator
		}
		if size < sigRecordHeaderLen || size%16 != 0 || off+size > ucReservedSize {
			break
		}
		if magic != fpsimdMagic || size != fpsimdSize {
			off += size
			continue
		}
		rec := resPtr + off
		// fpsr and fpcr are the two halves of one 64-bit word.
		if ctl, ok := kmem.ReadUserUint64WithL0(rec+fpsimdFPSROffset, l0PA); ok {
			t.Context.FPSR = ctl & 0xFFFFFFFF
			t.Context.FPCR = ctl >> 32
		}
		for i := range t.Context.V {
			if val, ok := kmem.ReadUserUint64WithL0(rec+fpsimdVOffset+uintptr(i)*8, l0PA); ok {
				t.Context.V[i] = val
			}
		}
		return
	}
	klog.Errf("[signal] ERROR: rt_sigreturn TID=%d: no fpsimd_context record in the signal frame; FP/SIMD state not restored\n", t.TID)
}
