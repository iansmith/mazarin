#include "textflag.h"

#define UC_RIP 168

// func trap() (flags uint64)
TEXT ·trap(SB), NOSPLIT, $8-8
	XORL	AX, AX		// ZF set, CF clear; the frame says otherwise
	BYTE	$0x0F; BYTE $0x0B	// UD2
	PUSHFQ
	POPQ	AX
	MOVQ	AX, flags+0(FP)
	RET

// func store(addr uintptr)
TEXT ·store(SB), NOSPLIT, $0-8
	MOVQ	addr+0(FP), AX
	BYTE	$0xC6; BYTE $0x00; BYTE $0x00	// MOVB $0, (AX)
	RET

// The signal handler: DI = signal, SI = siginfo, DX = ucontext. The kernel
// restores every general register, so it may use them all.
TEXT ·handler(SB), NOSPLIT|NOFRAME, $0-0
	MOVQ	DX, BX
	MOVLQZX	8(SI), AX
	MOVQ	AX, ·SICode(SB)
	MOVQ	·Skip(SB), AX
	ADDQ	AX, UC_RIP(BX)
	MOVQ	·PokeOff(SB), CX
	TESTQ	CX, CX
	JZ	nopoke
	MOVQ	·PokeVal(SB), AX
	MOVQ	AX, (BX)(CX*1)
nopoke:
	INCQ	·Runs(SB)
	MOVQ	·SetFS(SB), SI
	TESTQ	SI, SI
	JZ	done
	MOVQ	$0x1002, DI	// ARCH_SET_FS
	MOVQ	$158, AX	// SYS_arch_prctl
	SYSCALL
done:
	MOVQ	$15, AX		// SYS_rt_sigreturn
	SYSCALL
	BYTE	$0x0F; BYTE $0x0B

// func handlerAddr() uintptr
TEXT ·handlerAddr(SB), NOSPLIT, $0-8
	LEAQ	·handler(SB), AX
	MOVQ	AX, ret+0(FP)
	RET
