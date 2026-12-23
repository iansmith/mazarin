// Package fpregs holds known values in the floating-point and SIMD registers
// while the kernel interrupts the thread, and reports any register that came
// back changed (MAZ-226).
//
// The registers are loaded and checked by an assembly routine, because Go code
// may use them at any time and a Go syscall wrapper treats all of them as
// lost across the call. The routine makes its own system calls for the same
// reason.
package fpregs

import "mazzy/mazarin/sys"

// Regs is the register file the probe loads and reads back: the vector
// registers as 64-bit words, low word first, then the control registers.
// regs_<arch>.go says which registers these are.
type Regs struct {
	V   [NumVecWords]uint64
	Ctl [NumCtl]uint64
}

// Mode is what the probe does between two checks of the registers.
type Mode uintptr

const (
	// Spin counts down arg loop turns, reading the clock on each. Timer
	// interrupts and thread switches happen during it.
	Spin Mode = 0
	// Fault stores one byte to the next 4 KiB page starting at arg. A page
	// that was never touched takes a page fault.
	Fault Mode = 1
	// Syscall makes system call number arg with no arguments.
	Syscall Mode = 2
	// Raise sends the calling thread a signal and then sleeps: arg is the
	// address of a RaiseArgs.
	Raise Mode = 3
)

// RaiseArgs is what one Raise step does: tgkill(PID, TID, Sig), then
// nanosleep of Sec seconds and Nsec nanoseconds. The assembly reads the
// fields by offset.
type RaiseArgs struct {
	PID, TID, Sig uint64
	Sec, Nsec     int64
}

// Result is what one Hold call saw.
type Result struct {
	// BadStep is 0 when every check passed, else the 1-based step after
	// which a register differed.
	BadStep uintptr
	// Gaps counts the Spin loop turns that took far longer than a loop turn
	// can: the thread was interrupted there. Always 0 in the other modes.
	Gaps uintptr
	// Got is the register file as read at BadStep.
	Got Regs
}

// hold loads want into the registers, then runs n steps of mode. After each
// step it stores the registers to got and compares them with want. It returns
// the first step that differed (0 for none) and the number of gaps seen. The
// control registers are put back before it returns.
//
//go:noescape
func hold(want, got *Regs, mode, n, arg uintptr) (bad, gaps uintptr)

// Hold runs the probe. See Mode for the meaning of arg.
func Hold(want *Regs, mode Mode, n, arg uintptr) Result {
	var r Result
	r.BadStep, r.Gaps = hold(want, &r.Got, uintptr(mode), n, arg)
	return r
}

// Pattern returns a register file in which every word is different, and
// different from every word of the pattern of another seed below 256.
func Pattern(seed uint64) Regs {
	var r Regs
	for i := range r.V {
		r.V[i] = 0x5EED000000000000 | seed<<40 | (uint64(i+1)*0x9E3779B97F4A7C15)&0xFFFFFFFFFF
	}
	fillCtl(&r, seed)
	return r
}

// Diff names the first register that differs between want and got, with both
// values, or returns "" when they are equal.
func Diff(want, got *Regs) string {
	for i := range want.V {
		if want.V[i] != got.V[i] {
			half := ".lo"
			if i%2 == 1 {
				half = ".hi"
			}
			return VecName + sys.Itoa(int64(i/2)) + half +
				" want=0x" + sys.Hex64(want.V[i]) + " got=0x" + sys.Hex64(got.V[i])
		}
	}
	for i := range want.Ctl {
		if want.Ctl[i] != got.Ctl[i] {
			return ctlNames[i] +
				" want=0x" + sys.Hex64(want.Ctl[i]) + " got=0x" + sys.Hex64(got.Ctl[i])
		}
	}
	return ""
}
