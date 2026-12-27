package main

import (
	"os"
	"runtime"
	"syscall"
	"time"
	"unsafe"

	"mazzy/maz/internal/sigprobe"
)

// runSignalCase does one thing for which the kernel must kill the program with
// SIGSEGV (MAZ-231). It returns the exit status that says what happened
// instead: 72 for "the program went on", 73 for a failed preparation.
func runSignalCase(name string) int {
	const lived, broken = 72, 73
	const outside = 1 << 50 // not user memory, and not a valid address on amd64
	runtime.LockOSThread()

	// poke takes a signal whose handler stores val at off in its frame.
	poke := func(off, val uint64) int {
		if _, e := sigprobe.Install(syscall.SIGILL, 0); e != 0 {
			return broken
		}
		sigprobe.PokeOff, sigprobe.PokeVal = off, val
		sigprobe.Trap()
		return lived
	}
	// lostStack gives the thread a signal stack that is then unmapped.
	lostStack := func() bool {
		const size = 32768
		mem, err := syscall.Mmap(-1, 0, size, syscall.PROT_READ|syscall.PROT_WRITE, syscall.MAP_ANON|syscall.MAP_PRIVATE)
		if err != nil {
			return false
		}
		st := sigprobe.Stack{SP: uintptr(unsafe.Pointer(&mem[0])), Size: size}
		return sigprobe.Altstack(&st, nil) == 0 && syscall.Munmap(mem) == nil
	}

	switch name {
	case "bad-pc":
		return poke(sigprobe.OffPC, outside)
	case "no-fp-record": // ARM64 only: the x86_64 frame has no such record
		return poke(sigprobe.OffFP, 0)
	case "no-frame":
		syscall.RawSyscall(syscall.SYS_RT_SIGRETURN, 0, 0, 0)
		return lived
	case "bad-handler":
		if _, e := sigprobe.Install(syscall.SIGILL, outside); e != 0 {
			return broken
		}
		sigprobe.Trap()
		return lived
	case "lost-stack-fault":
		if _, e := sigprobe.Install(syscall.SIGILL, 0); e != 0 || !lostStack() {
			return broken
		}
		sigprobe.Trap()
		return lived
	case "lost-stack-tgkill":
		// The scheduler delivers this one, when it switches to the thread.
		if _, e := sigprobe.Install(syscall.SIGUSR1, 0); e != 0 || !lostStack() {
			return broken
		}
		pid, tid := os.Getpid(), syscall.Gettid()
		for start := time.Now(); time.Since(start) < quitLimit; {
			if _, _, e := syscall.RawSyscall(syscall.SYS_TGKILL, uintptr(pid), uintptr(tid), uintptr(syscall.SIGUSR1)); e != 0 {
				return broken
			}
			// A raw sleep: this thread must be the one that sleeps.
			ts := syscall.Timespec{Nsec: int64(time.Millisecond)}
			syscall.RawSyscall(syscall.SYS_NANOSLEEP, uintptr(unsafe.Pointer(&ts)), 0, 0)
		}
		return lived
	}
	return broken
}
