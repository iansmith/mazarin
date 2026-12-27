// Package usermode decides what a program may ask for in the registers that
// the kernel loads for it, and in its signal stack. A program can write
// anything into its signal frame, and rt_sigreturn loads the frame (MAZ-231).
//
// It imports nothing, and all but one constant is the same on both
// architectures, so that both are tested on the host.
package usermode

// End is the end of user memory, as Linux on x86_64 has it (TASK_SIZE_MAX).
// Nothing is mapped for a program above it on ARM64 either.
const End = 1<<47 - 4096

// Range says whether the size bytes from addr are all in user memory.
//
//go:nosplit
func Range(addr, size uint64) bool { return rangeWithout(addr, size, kernelLo, kernelHi) }

// rangeWithout is Range for a kernel that has [lo, hi) of the user addresses.
//
//go:nosplit
func rangeWithout(addr, size, lo, hi uint64) bool {
	return addr < End && size <= End-addr && (addr+size <= lo || addr >= hi)
}

// InKernelLow says whether addr is one of the user addresses that the kernel
// has for itself.
//
//go:nosplit
func InKernelLow(addr uint64) bool { return within(addr, kernelLo, kernelHi) }

//go:nosplit
func within(addr, lo, hi uint64) bool { return addr >= lo && addr < hi }

// minPC is the lowest address a program can have memory at.
const minPC = 0x10000

// PC says whether the kernel may resume a program at pc. An x86_64 IRETQ to an
// address that is not canonical faults in the kernel, and the scheduler takes
// a thread with pc 0 for a broken one.
//
//go:nosplit
func PC(pc uint64) bool { return pc >= minPC && pc < End }

// PSTATE bits, as SPSR_EL1 holds them.
const (
	psNZCV  = 0xF << 28
	psTCO   = 1 << 25
	psDIT   = 1 << 24
	psSSBS  = 1 << 12
	psBTYPE = 3 << 10

	psUser = psNZCV | psTCO | psDIT | psSSBS | psBTYPE
	psMode = 0x1F // M[4:0]; 0 is EL0t, 64-bit
)

// PSTATE returns the ARM64 processor state to run a program with that asks for
// v: the bits that are its own, in user mode with interrupts on.
//
//go:nosplit
func PSTATE(v uint64) uint64 { return v & psUser }

// IsUserPSTATE says whether v is the state of 64-bit user code.
//
//go:nosplit
func IsUserPSTATE(v uint64) bool { return v&psMode == 0 }

// RFLAGS bits.
const (
	flCF   = 1 << 0
	flOne  = 1 << 1 // always 1
	flPF   = 1 << 2
	flAF   = 1 << 4
	flZF   = 1 << 6
	flSF   = 1 << 7
	flTF   = 1 << 8
	flIF   = 1 << 9
	flDF   = 1 << 10
	flOF   = 1 << 11
	flRF   = 1 << 16
	flAC   = 1 << 18
	flUser = flCF | flPF | flAF | flZF | flSF | flDF | flOF | flAC
)

// RFLAGS returns the x86_64 flags to run a program with that asks for v: the
// bits that are its own, with interrupts on. Unlike Linux it leaves out the
// trap flag, for which the kernel has no use yet.
//
//go:nosplit
func RFLAGS(v uint64) uint64 { return v&flUser | flIF | flOne }

// HandlerRFLAGS returns the flags a signal handler starts with when it
// interrupts code that runs with v. The ABI wants the direction flag clear.
//
//go:nosplit
func HandlerRFLAGS(v uint64) uint64 { return v &^ (flDF | flTF | flRF) }

// Flags of sigaltstack, and the smallest stack it takes (MINSIGSTKSZ).
const (
	SSOnStack    = 1
	SSDisable    = 2
	SSAutodisarm = 1 << 31

	MinStackARM64 = 5120
	MinStackAMD64 = 2048
)

// CheckStack returns the error (0 or a negative errno) for a signal stack that
// a program wants to install. min is the smallest size.
//
//go:nosplit
func CheckStack(sp, size uint64, flags uint32, min uint64) int64 {
	switch flags &^ SSAutodisarm {
	case SSDisable:
		return 0 // sp and size do not matter
	case 0, SSOnStack:
	default:
		return -22 // EINVAL
	}
	if size < min {
		return -12 // ENOMEM
	}
	if !Range(sp, size) {
		return -14 // EFAULT
	}
	return 0
}
