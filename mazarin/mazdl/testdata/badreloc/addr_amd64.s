#include "textflag.h"

// func hostAddr() uintptr
TEXT ·hostAddr(SB), NOSPLIT, $0-8
	LEAQ	runtime·writeBarrier(SB), AX
	MOVQ	AX, ret+0(FP)
	RET
