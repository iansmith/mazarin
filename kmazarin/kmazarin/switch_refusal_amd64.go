package main

import "unsafe"

// interruptedCode returns the interrupted PC and SP from an exception frame,
// and whether the interrupt came from kernel mode.
//
//go:nosplit
func interruptedCode(framePtr uintptr) (pc, sp uintptr, kernelMode bool) {
	frame := (*[21]uint64)(unsafe.Pointer(framePtr))
	return uintptr(frame[excFrameRIP/8]), uintptr(frame[excFrameRSP/8]), frame[excFrameCS/8] == kernelCS
}
