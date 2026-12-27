package main

import "unsafe"

// interruptedCode returns the interrupted PC and SP from an exception frame,
// and whether the interrupt came from kernel mode (EL1: SPSR.M[2]). The SP is
// SP_EL0, which kernel threads run on; the callers have ruled out EL1h.
//
//go:nosplit
func interruptedCode(framePtr uintptr) (pc, sp uintptr, kernelMode bool) {
	frame := (*[excFrameWords]uint64)(unsafe.Pointer(framePtr))
	return uintptr(frame[excFrameELR/8]), uintptr(frame[excFrameSPEL0/8]), frame[excFrameSPSR/8]&0x4 != 0
}
