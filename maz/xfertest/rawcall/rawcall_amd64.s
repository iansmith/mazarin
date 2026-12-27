#include "textflag.h"

// SET_FLAGS adds the flags in R9 to the processor flags and keeps the old
// flags in R13. RESTORE_FLAGS returns the flags in CX and puts the old ones
// back.
#define SET_FLAGS \
	PUSHFQ; \
	POPQ	R13; \
	ORQ	R13, R9; \
	PUSHQ	R9; \
	POPFQ

#define RESTORE_FLAGS \
	PUSHFQ; \
	POPQ	CX; \
	PUSHQ	R13; \
	POPFQ

// func call(nr, a0, a1, a2, a3, sp, setFlags uintptr) (ret int64, flags, spAfter, cs uintptr)
//
// Registers: BX the real stack pointer, R12 the one for the call and then the
// one after it, R13 the old flags. SYSCALL changes only AX, CX and R11.
// Between the two moves to SP nothing may use the stack.
TEXT ·call(SB), NOSPLIT, $0-88
	MOVQ	nr+0(FP), AX
	MOVQ	a0+8(FP), DI
	MOVQ	a1+16(FP), SI
	MOVQ	a2+24(FP), DX
	MOVQ	a3+32(FP), R10
	MOVQ	sp+40(FP), R12
	MOVQ	setFlags+48(FP), R9
	MOVQ	SP, BX
	TESTQ	R12, R12
	CMOVQEQ	BX, R12
	SET_FLAGS
	MOVQ	R12, SP
	SYSCALL
	MOVQ	SP, R12
	MOVQ	BX, SP
	MOVW	CS, R8
	RESTORE_FLAGS
	MOVWQZX	R8, R8
	MOVQ	AX, ret+56(FP)
	MOVQ	CX, flags+64(FP)
	MOVQ	R12, spAfter+72(FP)
	MOVQ	R8, cs+80(FP)
	RET

// func Touch(base, n, step, setFlags uintptr) (seen, flags uintptr)
TEXT ·Touch(SB), NOSPLIT, $0-48
	MOVQ	base+0(FP), DI
	MOVQ	n+8(FP), SI
	MOVQ	step+16(FP), DX
	MOVQ	setFlags+24(FP), R9
	XORL	AX, AX
	SET_FLAGS
page:
	ORQ	(DI), AX
	MOVQ	$0x5A, (DI)	// Mark
	ADDQ	DX, DI
	DECQ	SI
	JNZ	page
	RESTORE_FLAGS
	MOVQ	AX, seen+32(FP)
	MOVQ	CX, flags+40(FP)
	RET

// func Spin(n, setFlags uintptr) (flags uintptr)
TEXT ·Spin(SB), NOSPLIT, $0-24
	MOVQ	n+0(FP), SI
	MOVQ	setFlags+8(FP), R9
	SET_FLAGS
spin:
	DECQ	SI
	JNZ	spin
	RESTORE_FLAGS
	MOVQ	CX, flags+16(FP)
	RET
