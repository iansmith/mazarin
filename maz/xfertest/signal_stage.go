package main

import (
	"runtime"
	"syscall"
	"time"
	"unsafe"

	"mazzy/maz/internal/sigprobe"
	"mazzy/mazarin/attr"
	"mazzy/mazarin/sys"
)

const sigTag = "[sigtest] "

// sigNoMemory is an address where the kernel never puts memory: the end of the
// mmap area (kmem.UserMmapEnd). An address that was unmapped would not do: the
// kernel gives a program new memory there when it is used again.
const sigNoMemory = 0x700000000000

// testSignals is the MAZ-231 stage: the kernel must check what a program
// gives it for signals. The cases in which it must kill the program are run by
// forkexectest, in children.
func testSignals() bool {
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()
	ok := sigCase("bad pointers", sigBadPointers)
	ok = sigCase("tkill", sigTkill) && ok
	ok = sigCase("si_code", sigCode) && ok
	ok = sigCase("privileged flags", sigPrivilegedFlags) && ok
	ok = sigArchCases() && ok
	return ok
}

// sigCase runs one case, which returns "" or what went wrong.
func sigCase(name string, fn func() string) bool {
	if bad := fn(); bad != "" {
		sys.UartWriteString(sigTag + "FAIL " + name + ": " + bad + "\n")
		return false
	}
	sys.UartWriteString(sigTag + "PASS " + name + "\n")
	return true
}

// sigBadPointers: sigaction and sigaltstack report memory they cannot use, and
// change nothing then.
func sigBadPointers() string {
	const kernelAddr = 0xFFFF800000000000
	mem, err := syscall.Mmap(-1, 0, 4096, syscall.PROT_READ|syscall.PROT_WRITE, syscall.MAP_ANON|syscall.MAP_PRIVATE)
	if err != nil {
		return "mmap: " + err.Error()
	}
	defer syscall.Munmap(mem)
	page := uintptr(unsafe.Pointer(&mem[0]))

	var before, now sigprobe.Sigaction
	const sig = uintptr(syscall.SIGUSR1)
	action := func(act, old uintptr) syscall.Errno {
		_, _, e := syscall.RawSyscall6(syscall.SYS_RT_SIGACTION, sig, act, old, 8, 0, 0)
		return e
	}
	if e := action(0, uintptr(unsafe.Pointer(&before))); e != 0 {
		return "sigaction query: " + e.Error()
	}
	for _, bad := range [...]uintptr{8, sigNoMemory, 1 << 50, kernelAddr, sigKernelImage} {
		if e := action(bad, 0); e != syscall.EFAULT {
			return "sigaction from 0x" + sys.Hex64(uint64(bad)) + " returned " + sys.Itoa(int64(e))
		}
		if e := action(0, bad); e != syscall.EFAULT {
			return "sigaction to 0x" + sys.Hex64(uint64(bad)) + " returned " + sys.Itoa(int64(e))
		}
	}
	if action(0, uintptr(unsafe.Pointer(&now))); now != before {
		return "a refused sigaction changed the action"
	}

	var stBefore, stNow sigprobe.Stack
	if e := sigprobe.Altstack(nil, &stBefore); e != 0 {
		return "sigaltstack query: " + e.Error()
	}
	stack := func(ss, old uintptr) syscall.Errno {
		_, _, e := syscall.RawSyscall(syscall.SYS_SIGALTSTACK, ss, old, 0)
		return e
	}
	for _, bad := range [...]uintptr{8, sigNoMemory, 1 << 50, kernelAddr, sigKernelImage} {
		if e := stack(bad, 0); e != syscall.EFAULT {
			return "sigaltstack from 0x" + sys.Hex64(uint64(bad)) + " returned " + sys.Itoa(int64(e))
		}
		if e := stack(0, bad); e != syscall.EFAULT {
			return "sigaltstack to 0x" + sys.Hex64(uint64(bad)) + " returned " + sys.Itoa(int64(e))
		}
	}
	for _, c := range [...]struct {
		ss   sigprobe.Stack
		want syscall.Errno
	}{
		{sigprobe.Stack{SP: page, Size: 0}, syscall.ENOMEM},
		{sigprobe.Stack{SP: page, Size: 1024}, syscall.ENOMEM},
		{sigprobe.Stack{SP: kernelAddr, Size: 32768}, syscall.EFAULT},
		{sigprobe.Stack{SP: sigKernelImage &^ 0xFFF, Size: 32768}, syscall.EFAULT},
		{sigprobe.Stack{SP: page, Size: ^uintptr(0) - 4096}, syscall.EFAULT},
		{sigprobe.Stack{SP: page, Size: 32768, Flags: 64}, syscall.EINVAL},
	} {
		if e := sigprobe.Altstack(&c.ss, nil); e != c.want {
			return "sigaltstack(sp=0x" + sys.Hex64(uint64(c.ss.SP)) + ", size=" + sys.Itoa(int64(c.ss.Size)) +
				", flags=" + sys.Itoa(int64(c.ss.Flags)) + ") returned " + sys.Itoa(int64(e)) + ", want " + sys.Itoa(int64(c.want))
		}
	}
	if sigprobe.Altstack(nil, &stNow); stNow != stBefore {
		return "a refused sigaltstack changed the stack"
	}
	return ""
}

// sigTkill: tkill sends its signal. It used to do nothing and return 0.
func sigTkill() string {
	if _, _, e := syscall.RawSyscall(syscall.SYS_TKILL, 32000, uintptr(syscall.SIGURG), 0); e != syscall.ESRCH {
		return "a thread that does not exist: " + sys.Itoa(int64(e))
	}
	old, e := sigprobe.Install(syscall.SIGUSR1, 0)
	if e != 0 {
		return "sigaction: " + e.Error()
	}
	defer sigprobe.Restore(syscall.SIGUSR1, &old)
	sigprobe.Skip, sigprobe.Runs = 0, 0 // go on where the signal came
	if _, _, e := syscall.RawSyscall(syscall.SYS_TKILL, uintptr(syscall.Gettid()), uintptr(syscall.SIGUSR1), 0); e != 0 {
		return "this thread: " + e.Error()
	}
	// The scheduler delivers it when it switches to this thread again.
	for start := time.Now(); sigprobe.Runs == 0; {
		if time.Since(start) > 30*time.Second {
			return "no signal after 30 s"
		}
		ts := syscall.Timespec{Nsec: int64(time.Millisecond)}
		syscall.RawSyscall(syscall.SYS_NANOSLEEP, uintptr(unsafe.Pointer(&ts)), 0, 0)
	}
	return ""
}

// sigCode: a write to read-only memory is SEGV_ACCERR, one to no memory at all
// SEGV_MAPERR.
func sigCode() string {
	const mapErr, accErr = 1, 2
	old, e := sigprobe.Install(syscall.SIGSEGV, 0)
	if e != 0 {
		return "sigaction: " + e.Error()
	}
	defer sigprobe.Restore(syscall.SIGSEGV, &old)
	sigprobe.Runs = 0
	sigprobe.Store(attr.UserConstraintPagesVA) // read-only in every program
	ro, roRuns := sigprobe.SICode, sigprobe.Runs
	sigprobe.Store(sigNoMemory)
	if roRuns != 1 || sigprobe.Runs != 2 || ro != accErr || sigprobe.SICode != mapErr {
		return "read-only " + sys.Itoa(int64(ro)) + ", unmapped " + sys.Itoa(int64(sigprobe.SICode)) +
			", handler runs " + sys.Itoa(int64(sigprobe.Runs))
	}
	return ""
}

// sigPrivilegedFlags: a handler asks for kernel mode in the frame it returns.
// The code must go on in user mode, with the condition flags of the frame.
func sigPrivilegedFlags() string {
	old, e := sigprobe.Install(syscall.SIGILL, 0)
	if e != 0 {
		return "sigaction: " + e.Error()
	}
	defer sigprobe.Restore(syscall.SIGILL, &old)
	sigprobe.Runs = 0
	sigprobe.PokeOff, sigprobe.PokeVal = sigprobe.OffFlags, sigprobe.PrivilegedFlags
	flags := sigprobe.Trap()
	sigprobe.PokeOff = 0
	if sigprobe.Runs != 1 {
		return "handler runs " + sys.Itoa(int64(sigprobe.Runs))
	}
	if flags&sigprobe.CheckFlags != sigprobe.WantFlags {
		return "flags 0x" + sys.Hex64(flags) + " after the handler"
	}
	return ""
}
