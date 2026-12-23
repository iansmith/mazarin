// probe_amd64.s — the MAZ-226 register probe, amd64 twin. See fpregs.go.
//
// xfertest is built for amd64 but does not run there (MAZ-277), so this file
// is known to assemble and has not been run.

#include "textflag.h"

// Regs layout (fpregs.go): X0-X15 at 0..255, MXCSR at 256.
#define REGS_MXCSR 256
#define REGS_WORDS 33
// A gap is a loop turn of more than this many TSC ticks.
#define GAP_TICKS 200000

// func hold(want, got *Regs, mode, n, arg uintptr) (bad, gaps uintptr)
//
// Registers: R12 want, R13 got, BX mode, R15 n, R8 step, R9 gaps, R10 the
// last TSC value. AX, CX, DX, SI, DI and R11 are scratch. BP and R14 are not
// touched. The caller's MXCSR is kept at 0(SP).
TEXT ·hold(SB), NOSPLIT, $8-56
	MOVQ	want+0(FP), R12
	MOVQ	got+8(FP), R13
	MOVQ	mode+16(FP), BX
	MOVQ	n+24(FP), R15
	STMXCSR	0(SP)
	MOVOU	0(R12), X0
	MOVOU	16(R12), X1
	MOVOU	32(R12), X2
	MOVOU	48(R12), X3
	MOVOU	64(R12), X4
	MOVOU	80(R12), X5
	MOVOU	96(R12), X6
	MOVOU	112(R12), X7
	MOVOU	128(R12), X8
	MOVOU	144(R12), X9
	MOVOU	160(R12), X10
	MOVOU	176(R12), X11
	MOVOU	192(R12), X12
	MOVOU	208(R12), X13
	MOVOU	224(R12), X14
	MOVOU	240(R12), X15
	LDMXCSR	REGS_MXCSR(R12)
	XORQ	R8, R8
	XORQ	R9, R9
step:
	CMPQ	R8, R15
	JAE	clean
	INCQ	R8
	CMPQ	BX, $1
	JEQ	fault
	CMPQ	BX, $2
	JEQ	sys
	CMPQ	BX, $3
	JEQ	raise
	MOVQ	arg+32(FP), SI
	RDTSC
	SHLQ	$32, DX
	ORQ	DX, AX
	MOVQ	AX, R10
spin:
	RDTSC
	SHLQ	$32, DX
	ORQ	DX, AX
	MOVQ	AX, CX
	SUBQ	R10, CX
	MOVQ	AX, R10
	CMPQ	CX, $GAP_TICKS
	JBE	nogap
	INCQ	R9
nogap:
	DECQ	SI
	JNZ	spin
	JMP	check
fault:
	MOVQ	R8, SI
	DECQ	SI
	SHLQ	$12, SI
	ADDQ	arg+32(FP), SI
	MOVB	$1, (SI)
	JMP	check
sys:
	MOVQ	arg+32(FP), AX
	XORQ	DI, DI
	XORQ	SI, SI
	XORQ	DX, DX
	SYSCALL
	JMP	check
raise:
	// arg -> RaiseArgs: pid, tid, sig, then a timespec.
	MOVQ	arg+32(FP), CX
	MOVQ	0(CX), DI
	MOVQ	8(CX), SI
	MOVQ	16(CX), DX
	MOVQ	$234, AX	// tgkill
	SYSCALL
	MOVQ	arg+32(FP), DI
	ADDQ	$24, DI
	XORQ	SI, SI
	MOVQ	$35, AX	// nanosleep
	SYSCALL
check:
	MOVOU	X0, 0(R13)
	MOVOU	X1, 16(R13)
	MOVOU	X2, 32(R13)
	MOVOU	X3, 48(R13)
	MOVOU	X4, 64(R13)
	MOVOU	X5, 80(R13)
	MOVOU	X6, 96(R13)
	MOVOU	X7, 112(R13)
	MOVOU	X8, 128(R13)
	MOVOU	X9, 144(R13)
	MOVOU	X10, 160(R13)
	MOVOU	X11, 176(R13)
	MOVOU	X12, 192(R13)
	MOVOU	X13, 208(R13)
	MOVOU	X14, 224(R13)
	MOVOU	X15, 240(R13)
	MOVQ	$0, REGS_MXCSR(R13)
	STMXCSR	REGS_MXCSR(R13)
	XORQ	SI, SI
compare:
	MOVQ	(R12)(SI*8), AX
	CMPQ	AX, (R13)(SI*8)
	JNE	out
	INCQ	SI
	CMPQ	SI, $REGS_WORDS
	JB	compare
	JMP	step
clean:
	XORQ	R8, R8
out:
	LDMXCSR	0(SP)
	XORPS	X15, X15	// Go's ABIInternal keeps X15 zero
	MOVQ	R8, bad+40(FP)
	MOVQ	R9, gaps+48(FP)
	RET
