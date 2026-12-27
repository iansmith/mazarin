#include "textflag.h"

#define UC_PC 440

// func trap() (flags uint64)
TEXT ·trap(SB), NOSPLIT, $0-8
	MOVD	$(4<<28), R0	// Z set, N clear; the frame says otherwise
	MSR	R0, NZCV
	WORD	$0		// UDF #0
	MRS	NZCV, R0
	MOVD	R0, flags+0(FP)
	RET

// func store(addr uintptr)
TEXT ·store(SB), NOSPLIT, $0-8
	MOVD	addr+0(FP), R0
	MOVB	ZR, (R0)
	RET

// The signal handler: R0 = signal, R1 = siginfo, R2 = ucontext. The kernel
// restores every general register, so it may use them all.
TEXT ·handler(SB), NOSPLIT|NOFRAME, $0-0
	MOVWU	8(R1), R3
	MOVD	$·SICode(SB), R4
	MOVD	R3, (R4)
	MOVD	$·Skip(SB), R4
	MOVD	(R4), R3
	MOVD	UC_PC(R2), R5
	ADD	R3, R5
	MOVD	R5, UC_PC(R2)
	MOVD	$·PokeOff(SB), R4
	MOVD	(R4), R6
	CBZ	R6, nopoke
	MOVD	$·PokeVal(SB), R4
	MOVD	(R4), R3
	MOVD	R3, (R2)(R6)
nopoke:
	MOVD	$·Runs(SB), R4
	MOVD	(R4), R3
	ADD	$1, R3
	MOVD	R3, (R4)
	MOVD	$139, R8	// SYS_rt_sigreturn
	SVC
	WORD	$0

// func handlerAddr() uintptr
TEXT ·handlerAddr(SB), NOSPLIT, $0-8
	MOVD	$·handler(SB), R0
	MOVD	R0, ret+0(FP)
	RET
