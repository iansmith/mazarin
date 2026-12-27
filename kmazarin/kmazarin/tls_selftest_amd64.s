#include "textflag.h"

// func tlsFaultProbe(addr unsafe.Pointer, fsBase, tlsG, r14 uint64) (fsAfter, gAfter, faults uint64)
//
// It touches no stack below its arguments between the two changes of g except
// through PUSHFQ before and POPFQ after. The fault runs on its own stack (IST1).
TEXT ·tlsFaultProbe(SB), NOSPLIT, $0-56
	MOVQ	addr+0(FP), SI
	MOVQ	fsBase+8(FP), R8
	MOVQ	tlsG+16(FP), R9
	MOVQ	r14+24(FP), R10
	PUSHFQ
	CLI
	MOVQ	R14, R11		// R11 = this goroutine
	MOVL	$0xC0000100, CX		// MSR_FS_BASE
	RDMSR
	SHLQ	$32, DX
	ORQ	DX, AX
	MOVQ	AX, R12			// R12 = this thread's FS_BASE

	MOVQ	R8, AX
	MOVQ	R8, DX
	SHRQ	$32, DX
	WRMSR
	MOVQ	R9, -8(R8)
	MOVQ	R10, R14

	MOVQ	·excCanaryCheckCount(SB), BX
	MOVB	(SI), DI		// the page fault
	SUBQ	·excCanaryCheckCount(SB), BX
	NEGQ	BX			// BX = exceptions returned from

	MOVL	$0xC0000100, CX
	RDMSR
	SHLQ	$32, DX
	ORQ	DX, AX
	MOVQ	AX, R13			// R13 = FS_BASE after the fault
	MOVQ	-8(R8), R9		// R9 = g after the fault

	MOVQ	R12, AX
	MOVQ	R12, DX
	SHRQ	$32, DX
	WRMSR
	MOVQ	R11, -8(R12)
	MOVQ	R11, R14
	POPFQ
	MOVQ	R13, fsAfter+32(FP)
	MOVQ	R9, gAfter+40(FP)
	MOVQ	BX, faults+48(FP)
	RET
