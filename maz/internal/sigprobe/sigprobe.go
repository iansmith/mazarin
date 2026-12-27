// Package sigprobe takes signals with a handler of its own that changes the
// signal frame, to test what the kernel does with a frame it gets back
// (MAZ-231, MAZ-282, MAZ-293). The handler and the code it interrupts are in
// assembly: the Go runtime's own handler never writes such frames.
//
// The signals are synchronous: Trap and Store fault, so the kernel delivers
// them at once and on the calling thread. The thread must be locked. The
// settings below are global; one test runs at a time.
package sigprobe

import (
	"syscall"
	"unsafe"
)

// What the handler does. It reads these on every run.
var (
	// Skip is added to the pc in the frame: the length of the instruction
	// that faulted. Trap and Store set it.
	Skip uint64
	// PokeOff and PokeVal: store the 64-bit PokeVal at this offset in the
	// ucontext, after Skip was added. No store if PokeOff is 0.
	PokeOff, PokeVal uint64
	// SetFS: call arch_prctl(ARCH_SET_FS) with this value, unless it is 0
	// (amd64 only).
	SetFS uint64
)

// What the handler saw.
var (
	Runs   uint64
	SICode uint64
)

func trap() (flags uint64)
func store(addr uintptr)
func handlerAddr() uintptr

// Trap executes an undefined instruction with some condition flags set and
// returns the processor flags after the handler returned.
func Trap() uint64 {
	Skip = trapLen
	return trap()
}

// Store writes one byte 0 to addr. If that faults, the handler skips it.
func Store(addr uintptr) {
	Skip = storeLen
	store(addr)
}

// Sigaction is the kernel's struct sigaction, as this kernel lays it out on
// both architectures.
type Sigaction struct {
	Handler  uintptr
	Flags    uint64
	Restorer uintptr
	Mask     uint64
}

const saSiginfoOnstack = 0x4 | 0x08000000

// Install makes handler (0: this package's) the handler of sig and returns the
// old action.
func Install(sig syscall.Signal, handler uintptr) (old Sigaction, err syscall.Errno) {
	if handler == 0 {
		handler = handlerAddr()
	}
	act := Sigaction{Handler: handler, Flags: saSiginfoOnstack}
	_, _, err = syscall.RawSyscall6(syscall.SYS_RT_SIGACTION, uintptr(sig),
		uintptr(unsafe.Pointer(&act)), uintptr(unsafe.Pointer(&old)), 8, 0, 0)
	return old, err
}

// Restore puts an old action back.
func Restore(sig syscall.Signal, old *Sigaction) syscall.Errno {
	_, _, err := syscall.RawSyscall6(syscall.SYS_RT_SIGACTION, uintptr(sig),
		uintptr(unsafe.Pointer(old)), 0, 8, 0, 0)
	return err
}

// Stack is the kernel's stack_t.
type Stack struct {
	SP    uintptr
	Flags int32
	_     int32
	Size  uintptr
}

// Altstack calls sigaltstack for this thread.
func Altstack(ss, old *Stack) syscall.Errno {
	_, _, err := syscall.RawSyscall(syscall.SYS_SIGALTSTACK,
		uintptr(unsafe.Pointer(ss)), uintptr(unsafe.Pointer(old)), 0)
	return err
}
