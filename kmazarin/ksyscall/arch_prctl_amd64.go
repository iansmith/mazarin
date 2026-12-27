//go:build amd64

package ksyscall

// arch_prctl constants
const (
	archSetFS = 0x1002 // Set FS base address

	// userAddrEnd is the end of user memory, as Linux has it (TASK_SIZE_MAX).
	userAddrEnd = 1<<47 - 4096
)

// NewFSBase is the FS_BASE that arch_prctl was given, if NewFSBaseSet is not 0.
// The syscall exit path takes it from here and gives it to the thread. The
// kernel must not run on it: it is a user address, possibly of a page that is
// not there yet. Go-owned; the assembly is in kmazarin/exceptions_amd64.s.
// System calls run with interrupts masked on one CPU, and arch_prctl does not
// block, so there is only one at a time.
var (
	NewFSBase    uint64
	NewFSBaseSet uint32
)

// SyscallArchPrctl handles the arch_prctl syscall (x86_64 specific).
// Stock Go runtime uses arch_prctl(ARCH_SET_FS, addr) to set the TLS base.
//
//go:nosplit
func SyscallArchPrctl(code, addr, _, _, _, _ uint64) int64 {
	if code != archSetFS {
		return -22 // EINVAL
	}
	if addr >= userAddrEnd {
		return -1 // EPERM. WRMSR would fault on an address that is not canonical.
	}
	NewFSBase = addr
	NewFSBaseSet = 1
	return 0
}
