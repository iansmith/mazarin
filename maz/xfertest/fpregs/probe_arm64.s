// probe_arm64.s — the MAZ-226 register probe. See fpregs.go.

#include "textflag.h"

// Regs layout (fpregs.go): V0-V31 at 0..511, FPCR at 512, FPSR at 520.
#define REGS_FPCR 512
#define REGS_FPSR 520
#define REGS_WORDS 66

// func hold(want, got *Regs, mode, n, arg uintptr) (bad, gaps uintptr)
//
// Registers: R19 want, R20 got, R21 mode, R22 n, R23 arg, R24/R25 the
// caller's FPCR/FPSR, R15 step, R16 gaps, R17 gap threshold in timer ticks.
// R0-R8 are scratch. R18, R26-R29 are not touched.
TEXT ·hold(SB), NOSPLIT, $0-56
	MOVD	want+0(FP), R19
	MOVD	got+8(FP), R20
	MOVD	mode+16(FP), R21
	MOVD	n+24(FP), R22
	MOVD	arg+32(FP), R23
	MRS	FPCR, R24
	MRS	FPSR, R25
	FLDPQ	0(R19), (F0, F1)
	FLDPQ	32(R19), (F2, F3)
	FLDPQ	64(R19), (F4, F5)
	FLDPQ	96(R19), (F6, F7)
	FLDPQ	128(R19), (F8, F9)
	FLDPQ	160(R19), (F10, F11)
	FLDPQ	192(R19), (F12, F13)
	FLDPQ	224(R19), (F14, F15)
	FLDPQ	256(R19), (F16, F17)
	FLDPQ	288(R19), (F18, F19)
	FLDPQ	320(R19), (F20, F21)
	FLDPQ	352(R19), (F22, F23)
	FLDPQ	384(R19), (F24, F25)
	FLDPQ	416(R19), (F26, F27)
	FLDPQ	448(R19), (F28, F29)
	FLDPQ	480(R19), (F30, F31)
	MOVD	REGS_FPCR(R19), R0
	MSR	R0, FPCR
	MOVD	REGS_FPSR(R19), R0
	MSR	R0, FPSR
	MOVD	$0, R15
	MOVD	$0, R16
	// A gap is a loop turn longer than 1/32768 s (30 us). A turn is a few
	// instructions; only an interrupt makes it that long.
	MRS	CNTFRQ_EL0, R17
	LSR	$15, R17, R17
step:
	CMP	R22, R15
	BHS	clean
	ADD	$1, R15
	CMP	$1, R21
	BEQ	fault
	CMP	$2, R21
	BEQ	sys
	CMP	$3, R21
	BEQ	raise
	MOVD	R23, R1
	MRS	CNTVCT_EL0, R2
spin:
	MRS	CNTVCT_EL0, R3
	SUB	R2, R3, R4
	MOVD	R3, R2
	CMP	R17, R4
	BLS	nogap
	ADD	$1, R16
nogap:
	SUBS	$1, R1
	BHI	spin
	B	check
fault:
	SUB	$1, R15, R1
	ADD	R1<<12, R23, R1
	MOVD	$1, R2
	MOVB	R2, (R1)
	B	check
sys:
	MOVD	R23, R8
	MOVD	$0, R0
	MOVD	$0, R1
	MOVD	$0, R2
	MOVD	$0, R3
	MOVD	$0, R4
	MOVD	$0, R5
	SVC
	B	check
raise:
	// R23 -> RaiseArgs: pid, tid, sig, then a timespec.
	MOVD	0(R23), R0
	MOVD	8(R23), R1
	MOVD	16(R23), R2
	MOVD	$131, R8	// tgkill
	SVC
	ADD	$24, R23, R0
	MOVD	$0, R1
	MOVD	$101, R8	// nanosleep
	SVC
check:
	FSTPQ	(F0, F1), 0(R20)
	FSTPQ	(F2, F3), 32(R20)
	FSTPQ	(F4, F5), 64(R20)
	FSTPQ	(F6, F7), 96(R20)
	FSTPQ	(F8, F9), 128(R20)
	FSTPQ	(F10, F11), 160(R20)
	FSTPQ	(F12, F13), 192(R20)
	FSTPQ	(F14, F15), 224(R20)
	FSTPQ	(F16, F17), 256(R20)
	FSTPQ	(F18, F19), 288(R20)
	FSTPQ	(F20, F21), 320(R20)
	FSTPQ	(F22, F23), 352(R20)
	FSTPQ	(F24, F25), 384(R20)
	FSTPQ	(F26, F27), 416(R20)
	FSTPQ	(F28, F29), 448(R20)
	FSTPQ	(F30, F31), 480(R20)
	MRS	FPCR, R0
	MOVD	R0, REGS_FPCR(R20)
	MRS	FPSR, R0
	MOVD	R0, REGS_FPSR(R20)
	MOVD	$0, R1
compare:
	MOVD	(R19)(R1<<3), R2
	MOVD	(R20)(R1<<3), R3
	CMP	R2, R3
	BNE	out
	ADD	$1, R1
	CMP	$REGS_WORDS, R1
	BLO	compare
	B	step
clean:
	MOVD	$0, R15
out:
	MSR	R24, FPCR
	MSR	R25, FPSR
	MOVD	R15, bad+40(FP)
	MOVD	R16, gaps+48(FP)
	RET

// func sigClobber()
//
// Entered by the kernel as a signal handler, on the signal stack, with LR at
// the kernel's sigreturn trampoline. It is not called from Go.
TEXT ·sigClobber(SB), NOSPLIT|NOFRAME, $0-0
	MOVD	$0xDEADBEEFCAFEF00D, R3
	VDUP	R3, V0.D2
	VDUP	R3, V1.D2
	VDUP	R3, V2.D2
	VDUP	R3, V3.D2
	VDUP	R3, V4.D2
	VDUP	R3, V5.D2
	VDUP	R3, V6.D2
	VDUP	R3, V7.D2
	VDUP	R3, V8.D2
	VDUP	R3, V9.D2
	VDUP	R3, V10.D2
	VDUP	R3, V11.D2
	VDUP	R3, V12.D2
	VDUP	R3, V13.D2
	VDUP	R3, V14.D2
	VDUP	R3, V15.D2
	VDUP	R3, V16.D2
	VDUP	R3, V17.D2
	VDUP	R3, V18.D2
	VDUP	R3, V19.D2
	VDUP	R3, V20.D2
	VDUP	R3, V21.D2
	VDUP	R3, V22.D2
	VDUP	R3, V23.D2
	VDUP	R3, V24.D2
	VDUP	R3, V25.D2
	VDUP	R3, V26.D2
	VDUP	R3, V27.D2
	VDUP	R3, V28.D2
	VDUP	R3, V29.D2
	VDUP	R3, V30.D2
	VDUP	R3, V31.D2
	MOVD	$(2<<22), R3	// FPCR: round towards minus infinity
	MSR	R3, FPCR
	MOVD	$0x1F, R3	// FPSR: every cumulative exception flag
	MSR	R3, FPSR
	MOVD	$·sigCount(SB), R3
sig_count:			// atomically: two workers' handlers can overlap
	LDAXR	(R3), R4
	ADD	$1, R4
	STLXR	R4, (R3), R5
	CBNZ	R5, sig_count
	RET

// func sigClobberAddr() uintptr
TEXT ·sigClobberAddr(SB), NOSPLIT, $0-8
	MOVD	$·sigClobber(SB), R0
	MOVD	R0, ret+0(FP)
	RET
