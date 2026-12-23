#include "textflag.h"

// func hostAddr() uintptr
TEXT ·hostAddr(SB), NOSPLIT, $0-8
	MOVD	$runtime·writeBarrier(SB), R0
	MOVD	R0, ret+0(FP)
	RET
