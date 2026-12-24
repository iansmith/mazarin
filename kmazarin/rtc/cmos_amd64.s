#include "textflag.h"

// cmosRead writes a register index to port 0x70, then reads the value from port 0x71.
// func cmosRead(index uint8) uint8
TEXT ·cmosRead(SB), NOSPLIT, $0-9
	MOVB	index+0(FP), AX
	MOVW	$0x70, DX
	OUTB
	MOVW	$0x71, DX
	INB
	MOVB	AX, ret+8(FP)
	RET
