package main

import (
	"sync/atomic"
	"unsafe"

	"mazzy/kmazarin/kirq"
)

// MAZ-284 — when an interrupt may take the CPU from a kernel thread.
//
// System calls and faults of user threads run on the kernel's g0, so on m0 and
// m0's P. They allocate, store pointers and take runtime locks there. If
// thread 0, the thread of m0, was switched out in the middle of such work, the
// handler continues on its half-done update: a write barrier buffer that is
// being flushed (the crash of MAZ-284), a span cache that is being refilled
// (MAZ-140), m.locks that is not 0 (MAZ-147). So an interrupt does not switch
// then, and the next tick asks again.
//
// This covers the switches an interrupt makes. A switch that thread 0 asks for
// (futex, nanosleep, yield) happens at a point the runtime chose.
//
// It relies on m0 holding the kernel's only P, as KERNEL MAIN MUST NEVER
// GOPARK in main.go demands, and on one CPU.

// switchRefusedInUserCall is refuseSwitch's own reason, after those of
// runtime.KernelSwitchRefusal: the interrupted code is the kernel's work for a
// user thread. That work itself runs on m0.
const switchRefusedInUserCall = 10

//go:linkname kernelSwitchRefusal runtime.KernelSwitchRefusal
func kernelSwitchRefusal(pc, sp uintptr) uint32

// Refused switches, for the status report. A run is a series of refusals
// without a longer pause than two ticks; a long one means that user threads
// had to wait. Written with interrupts masked.
var (
	switchRefusals       uint64
	switchRefusedAt      uint64 // counter value of the last refusal
	switchRefusedRunFrom uint64 // ... and of the first one of its run
	switchRefusedLongest uint64 // longest run in counter ticks, with
	switchRefusedReason  uint32 // the reason and
	switchRefusedPC      uint64 // the address of its last refusal
)

// refuseSwitch reports whether the interrupt with the exception frame at
// framePtr must leave the CPU to t, the thread it interrupted. If so it makes
// the next tick ask again: a priority wake has already been taken off
// priorityWakePending, and without this the woken thread would wait for the
// rest of t's time slice.
func refuseSwitch(t *Thread, framePtr uintptr, now uint64) bool {
	pc, sp, kernelMode := interruptedCode(framePtr)
	if !kernelMode {
		return false
	}
	var reason uint32
	switch {
	case t.PID != 0:
		reason = switchRefusedInUserCall
	case t.TID == 0:
		reason = kernelSwitchRefusal(pc, sp)
	default:
		// Another kernel thread has an M of its own. What it shares with
		// the system calls is the runtime's locks: switched out while it
		// holds one, it would leave them waiting for it.
		if locks := (*int32)(unsafe.Pointer(uintptr(t.MPtr) + kirq.PreemptMLocksOffset)); *locks != 0 {
			reason = 1
		}
	}
	if reason == 0 {
		return false
	}
	if t.ThreadPreemptDeadline > now {
		t.ThreadPreemptDeadline = now
	}
	if now-switchRefusedAt > 2*kirq.TimerRearmTicks {
		switchRefusedRunFrom = now
	}
	switchRefusedAt = now
	if run := now - switchRefusedRunFrom; run > switchRefusedLongest {
		switchRefusedLongest, switchRefusedReason, switchRefusedPC = run, reason, uint64(pc)
	}
	atomic.AddUint64(&switchRefusals, 1)
	return true
}
