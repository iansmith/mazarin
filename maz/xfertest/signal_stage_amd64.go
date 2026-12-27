package main

import (
	"syscall"
	"unsafe"

	"mazzy/maz/internal/sigprobe"
	"mazzy/maz/xfertest/tlsbase"
	"mazzy/mazarin/sys"
)

// sigKernelImage is in the kernel's code and data, which have low addresses on
// x86_64 and are in every program's page table.
const sigKernelImage = 0x45A95000

func sigArchCases() bool {
	ok := sigCase("thread-local area set in a handler", sigTLSInHandler)
	return sigCase("clone with a bad thread-local area", sigCloneBadTLS) && ok
}

// sigTLSInHandler: a handler moves the thread-local area and returns. The new
// one must stay (MAZ-293).
func sigTLSInHandler() string {
	const marker = 0x5A5A1234
	mem, err := syscall.Mmap(-1, 0, 4096, syscall.PROT_READ|syscall.PROT_WRITE, syscall.MAP_ANON|syscall.MAP_PRIVATE)
	if err != nil {
		return "mmap: " + err.Error()
	}
	defer syscall.Munmap(mem)
	*(*uintptr)(unsafe.Pointer(&mem[48])) = marker
	*(*uintptr)(unsafe.Pointer(&mem[56])) = tlsbase.G()
	old, e := sigprobe.Install(syscall.SIGILL, 0)
	if e != 0 {
		return "sigaction: " + e.Error()
	}
	defer sigprobe.Restore(syscall.SIGILL, &old)
	sigprobe.Skip = 2 // the length of UD2
	sigprobe.SetFS = uint64(uintptr(unsafe.Pointer(&mem[64])))
	back, seen := tlsbase.Trap()
	sigprobe.SetFS = 0
	if back != 0 || seen != marker {
		return "read 0x" + sys.Hex64(uint64(seen)) + " there, arch_prctl to go back returned " + sys.Itoa(back)
	}
	return ""
}

// sigCloneBadTLS: clone refuses a thread-local base outside user memory, as
// Linux does. Loading it halted the kernel (MAZ-292).
func sigCloneBadTLS() string {
	const flags = 0x100 | 0x200 | 0x400 | 0x800 | 0x10000 | 0x80000 // VM FS FILES SIGHAND THREAD SETTLS
	stack := make([]byte, 4096)
	top := (uintptr(unsafe.Pointer(&stack[0])) + 4096) &^ 15
	for _, bad := range [...]uintptr{1 << 47, 1 << 63} {
		if _, _, e := syscall.RawSyscall6(syscall.SYS_CLONE, flags, top, 0, 0, bad, 0); e != syscall.EPERM {
			return "tls 0x" + sys.Hex64(uint64(bad)) + " returned " + sys.Itoa(int64(e))
		}
	}
	return ""
}
