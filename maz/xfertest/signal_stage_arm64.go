package main

import (
	"syscall"

	"mazzy/mazarin/sys"
)

// sigKernelImage: on ARM64 the kernel's code and data are at high addresses.
const sigKernelImage = 0xFFFFFFFF40000000

func sigArchCases() bool {
	return sigCase("clone with a bad stack", sigCloneBadStack)
}

// sigCloneBadStack: clone reads three words below the new stack, so it must
// refuse one outside user memory.
func sigCloneBadStack() string {
	const flags = 0x100 | 0x200 | 0x400 | 0x800 | 0x10000 // VM FS FILES SIGHAND THREAD
	for _, bad := range [...]uintptr{16, sigNoMemory, 1 << 50, 0xFFFF800000000000} {
		if _, _, e := syscall.RawSyscall6(syscall.SYS_CLONE, flags, bad, 0, 0, 0, 0); e != syscall.EFAULT {
			return "stack 0x" + sys.Hex64(uint64(bad)) + " returned " + sys.Itoa(int64(e))
		}
	}
	return ""
}
