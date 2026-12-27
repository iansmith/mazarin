#include "textflag.h"

// Two assembly functions that differ only in name. The runtime check knows the
// first by its name, which this program can use because it is package main, as
// the kernel is.

TEXT ·WaitForInterrupt(SB), NOSPLIT, $0-0
	RET

TEXT ·otherAssembly(SB), NOSPLIT, $0-0
	RET
