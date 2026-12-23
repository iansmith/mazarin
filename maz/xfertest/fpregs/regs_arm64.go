package fpregs

import (
	"sync/atomic"
	"syscall"
	"unsafe"
)

const (
	// NumVecWords covers V0-V31, two words each.
	NumVecWords = 64
	// NumCtl covers FPCR and FPSR, in that order.
	NumCtl = 2
	// VecName is the prefix of a vector register's name.
	VecName = "V"
)

var ctlNames = [NumCtl]string{"FPCR", "FPSR"}

// fillCtl picks control values that are not the defaults and that every
// ARMv8 CPU implements. FPCR: a rounding mode other than round-to-nearest
// (bits 23:22), and flush-to-zero (bit 24) for some seeds. FPSR: the
// saturation flag (bit 27) and one of the five cumulative exception flags.
// No trap-enable bit is set.
func fillCtl(r *Regs, seed uint64) {
	r.Ctl[0] = (seed%3+1)<<22 | (seed>>2&1)<<24
	r.Ctl[1] = 1<<27 | 1<<(seed%5)
}

// SignalCase reports whether this architecture has the signal handler below.
const SignalCase = true

// TestSignal is the signal the stage sends itself. The Go runtime does
// nothing with SIGUSR2 unless a program asks for it, and xfertest does not.
const TestSignal = syscall.SIGUSR2

// sigCount counts runs of sigClobber.
var sigCount uint64

// sigClobber is the signal handler: it overwrites V0-V31, FPCR and FPSR, adds
// one to sigCount and returns. The kernel must put every register back when
// the handler returns, as Linux does from the fpsimd_context record of the
// signal frame.
func sigClobber()

// sigClobberAddr returns the address of sigClobber as the kernel needs it.
func sigClobberAddr() uintptr

// sigaction is the kernel's struct sigaction on arm64.
type sigaction struct {
	handler  uintptr
	flags    uint64
	restorer uintptr
	mask     uint64
}

const (
	saSiginfo = 0x4
	saOnstack = 0x08000000
)

// InstallClobberHandler makes sigClobber the handler of TestSignal and
// returns a function that puts the previous handler back.
func InstallClobberHandler() (restore func(), err error) {
	act := sigaction{handler: sigClobberAddr(), flags: saSiginfo | saOnstack}
	var old sigaction
	if _, _, e := syscall.RawSyscall6(syscall.SYS_RT_SIGACTION, uintptr(TestSignal),
		uintptr(unsafe.Pointer(&act)), uintptr(unsafe.Pointer(&old)), 8, 0, 0); e != 0 {
		return nil, e
	}
	return func() {
		syscall.RawSyscall6(syscall.SYS_RT_SIGACTION, uintptr(TestSignal),
			uintptr(unsafe.Pointer(&old)), 0, 8, 0, 0)
	}, nil
}

// SignalsHandled returns how many times the handler has run.
func SignalsHandled() uint64 { return atomic.LoadUint64(&sigCount) }
