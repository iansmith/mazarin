// shared/fs/fat32/debug_arm64.s
// Debug output stub for ARM64

#include "textflag.h"

// func debugOut(c byte)
//
// No-op on ARM64
TEXT ·debugOut(SB), NOSPLIT, $0-1
	RET
