#include "textflag.h"

#define SYS_sched_yield 24
#define SYS_arch_prctl 158
#define ARCH_SET_FS 0x1002

// MOVQ FS:-8, AX and MOVQ AX, FS:-8. Written as bytes, because the assembler's
// (TLS) form depends on the build mode.
#define LOAD_TLSG_AX BYTE $0x64; BYTE $0x48; BYTE $0x8B; BYTE $0x04; BYTE $0x25; LONG $0xFFFFFFF8
#define STORE_AX_TLSG BYTE $0x64; BYTE $0x48; BYTE $0x89; BYTE $0x04; BYTE $0x25; LONG $0xFFFFFFF8

// func G() uintptr
TEXT ·G(SB), NOSPLIT, $0-8
	LOAD_TLSG_AX
	MOVQ	AX, ret+0(FP)
	RET

// func own() uintptr
//
// Returns the thread's FS_BASE, or 0 if it was not found.
TEXT ·own(SB), NOSPLIT, $0-8
	// Find the thread's own FS_BASE; the kernel has no ARCH_GET_FS. g lives in
	// m.tls[0], and FS_BASE is the address of the word after it. m.curg is equal
	// to g too, so look for the word that changes with FS:-8.
	// Change it to 0 and not to anything else: the runtime's signal handler
	// ignores a preemption signal that arrives while g is 0.
	LOAD_TLSG_AX
	MOVQ	AX, DX			// DX = g
	MOVQ	48(DX), BX		// BX = g.m
	MOVQ	BX, SI
	ADDQ	$1024, SI		// end of the search
find:
	CMPQ	(BX), DX
	JNE	next
	XORL	AX, AX
	STORE_AX_TLSG
	MOVQ	(BX), CX
	MOVQ	DX, AX
	STORE_AX_TLSG
	CMPQ	CX, DX
	JNE	found
next:
	ADDQ	$8, BX
	CMPQ	BX, SI
	JB	find
	MOVQ	$0, ret+0(FP)
	RET
found:
	ADDQ	$8, BX
	MOVQ	BX, ret+0(FP)
	RET

// func trap(own uintptr) (backErr int64, seen uintptr)
//
// UD2 runs a signal handler that moves the thread-local area. Then seen is the
// word at FS_BASE-16.
TEXT ·trap(SB), NOSPLIT, $0-24
	MOVQ	own+0(FP), R12
	BYTE	$0x0F; BYTE $0x0B	// UD2
	BYTE	$0x64; BYTE $0x48; BYTE $0x8B; BYTE $0x04; BYTE $0x25; LONG $0xFFFFFFF0	// MOVQ FS:-16, AX
	MOVQ	AX, seen+16(FP)
	MOVQ	$ARCH_SET_FS, DI
	MOVQ	R12, SI
	MOVQ	$SYS_arch_prctl, AX
	SYSCALL
	MOVQ	AX, backErr+8(FP)
	RET

// func change(own, base, yields, touch uintptr) (setErr, backErr int64, seen uintptr)
//
// Registers: R12 the thread's own FS_BASE, R13 base, R15 yields left, R8 the
// first result, R9 seen. SYSCALL changes only AX, CX and R11.
TEXT ·change(SB), NOSPLIT, $0-56
	MOVQ	base+8(FP), R13
	MOVQ	yields+16(FP), R15
	XORL	R9, R9

	MOVQ	own+0(FP), R12

	MOVQ	$ARCH_SET_FS, DI
	MOVQ	R13, SI
	MOVQ	$SYS_arch_prctl, AX
	SYSCALL
	MOVQ	AX, R8
yield:
	TESTQ	R15, R15
	JZ	yielded
	MOVQ	$SYS_sched_yield, AX
	SYSCALL
	DECQ	R15
	JMP	yield
yielded:
	CMPQ	touch+24(FP), $0
	JE	back
	LOAD_TLSG_AX
	MOVQ	AX, R9
back:
	MOVQ	$ARCH_SET_FS, DI
	MOVQ	R12, SI
	MOVQ	$SYS_arch_prctl, AX
	SYSCALL
	MOVQ	R8, setErr+32(FP)
	MOVQ	AX, backErr+40(FP)
	MOVQ	R9, seen+48(FP)
	RET
