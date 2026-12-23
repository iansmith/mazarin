package fpregs

import "syscall"

const (
	// NumVecWords covers X0-X15, two words each.
	NumVecWords = 32
	// NumCtl covers MXCSR.
	NumCtl = 1
	// VecName is the prefix of a vector register's name.
	VecName = "X"
)

var ctlNames = [NumCtl]string{"MXCSR"}

// fillCtl picks an MXCSR that is not the default 0x1F80: all exceptions stay
// masked (bits 12:7), the rounding mode (bits 14:13) is not round-to-nearest,
// and one of the sticky exception flags (bits 5:0) is set.
func fillCtl(r *Regs, seed uint64) {
	r.Ctl[0] = 0x1F80 | (seed%3+1)<<13 | 1<<(seed%6)
}

// SignalCase is false: the handler that overwrites the registers exists for
// arm64 only. xfertest does not run on amd64 (MAZ-277), so an amd64 handler
// could not be tried.
const SignalCase = false

// TestSignal is unused on amd64.
const TestSignal = syscall.SIGUSR2

// InstallClobberHandler is not available on amd64.
func InstallClobberHandler() (restore func(), err error) { return nil, syscall.ENOSYS }

// SignalsHandled is always 0 on amd64.
func SignalsHandled() uint64 { return 0 }
