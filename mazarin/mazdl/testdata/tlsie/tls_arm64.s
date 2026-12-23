#include "textflag.h"

// The assembler only emits a TLS access for a symbol it knows is
// thread-local, so repeat the runtime's declaration (runtime/tls_arm64.s).
GLOBL runtime·tls_g+0(SB), TLSBSS+DUPOK, $8

// func tlsOffset() uintptr
TEXT ·tlsOffset(SB), NOSPLIT, $0-8
	MOVD	runtime·tls_g(SB), R0
	MOVD	R0, ret+0(FP)
	RET
