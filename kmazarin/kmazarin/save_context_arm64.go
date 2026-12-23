//go:build arm64

package main

import (
	"mazzy/kmazarin/serial"
	"unsafe"
)

// Context switch diagnostics — written by doContextSwitchABI0 when ELR=0 detected
var ctxSwitchDiagTID int32
var ctxSwitchDiagSP uint64
var ctxSwitchDiagLR uint64
var ctxSwitchDiagSPSR uint64

// SaveContextFromFrame saves the current thread's context from an ARM64 exception frame.
// Frame layout: x0-x27 at [0:27], x28-x30 at [28:30], ELR at [32], SPSR at [33], SP at [36],
// FPSR at [40], FPCR at [41], V0-V31 at [42:106] (excFrame* in goroutine_preempt_arm64.go).
//
// frameaudit:save — must populate every ThreadContext field.
//
//go:nosplit
//go:noinline
func SaveContextFromFrame(framePtr uintptr) {
	t := GetCurrentThread()
	if t == nil {
		return
	}

	// Handle nil frame (can happen in tests)
	if framePtr == 0 {
		return
	}
	frame := (*[excFrameWords]uint64)(unsafe.Pointer(framePtr))

	for i := 0; i < 28; i++ {
		t.Context.X[i] = frame[i]
	}

	t.Context.X[28] = frame[28]
	t.Context.X[29] = frame[29]
	t.Context.X[30] = frame[30]
	t.Context.SP = frame[36]
	t.Context.ELR = frame[32]
	t.Context.SPSR = frame[33]
	t.Context.FPSR = frame[excFrameFPSR/8]
	t.Context.FPCR = frame[excFrameFPCR/8]
	t.Context.V = [64]uint64(frame[excFrameV/8:])
}

// doContextSwitchABI0 is the ABI0 entry point for context switching.
// Called from assembly via DoContextSwitch stub with 2 arguments.
// targetPtr is actually a pointer to ThreadContext (returned by getSyscallSwitchTargetInternal).
//
//go:nosplit
//go:noinline
func doContextSwitchABI0(framePtr uint64, targetPtr uint64) uint64 {
	// Find which thread owns this context
	targetCtx := (*ThreadContext)(unsafe.Pointer(uintptr(targetPtr)))

	// Find the thread index by matching context pointer
	// Use StaticList.Data slice which points to threadListData
	targetIdx := int32(-1)
	for i := int32(0); i < MaxThreads; i++ {
		if &threadList.Data[i].Context == targetCtx {
			targetIdx = i
			break
		}
	}

	if targetIdx < 0 {
		serial.PollWrite('!')
		return 0
	}

	// Use NormalSchedulerFunc for production calls from assembly
	ctx := doContextSwitchImpl(&NormalSchedulerFunc, uintptr(framePtr), targetIdx)
	if ctx != nil && ctx.ELR == 0 {
		// ELR=0 detected — store diagnostic info in globals for the crash handler
		serial.PollWrite('Z')
		ctxSwitchDiagTID = int32(targetIdx)
		ctxSwitchDiagSP = ctx.SP
		ctxSwitchDiagLR = ctx.X[30]
		ctxSwitchDiagSPSR = ctx.SPSR
	}
	return uint64(uintptr(unsafe.Pointer(ctx)))
}
