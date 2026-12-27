package main

import (
	"runtime"
	"syscall"
	"time"
	"unsafe"

	"mazzy/maz/internal/sigprobe"
	"mazzy/maz/internal/teststage"
	"mazzy/maz/xfertest/rawcall"
	"mazzy/mazarin/sys"
	"mazzy/shared/constants"
)

var entryStages = teststage.New("[entrytest] ", uart)

// testKernelEntry is the MAZ-296 and MAZ-297 stage: the stack pointer and the
// processor flags belong to the program. The kernel must not decide anything
// from them, must not run with those flags itself, and must give both back.
func testKernelEntry() bool {
	ok := true
	run := func(name string, fn func() string) {
		ok = stageCase(entryStages, name, limitDelegated, func() string { return entryQuiet(fn) }) && ok
	}
	const excBottom, excTop = uintptr(constants.KernelExcStackBottom), uintptr(constants.KernelExcStackTop)
	run("stack pointer with only bit 63", func() string { return entryStack(1 << 63) })
	run("stack pointer at a kernel address", func() string { return entryStack(0xFFFF800000000000) })
	run("stack pointer at the end of the exception stack", func() string { return entryStack(excBottom + 8) })
	run("stack pointer inside the exception stack", func() string { return entryStack(excBottom + (excTop-excBottom)/2) })
	for _, f := range [...]struct {
		name string
		flag uintptr
	}{{"NT", rawcall.NT}, {"DF", rawcall.DF}, {"TF", rawcall.TF}, {"AC", rawcall.AC}} {
		run("flag "+f.name+", simple call", func() string { return entryFlagSimple(f.flag) })
		run("flag "+f.name+", blocking call", func() string { return entryFlagBlocking(f.flag) })
	}
	run("flag DF, page faults", entryFlagFaults)
	run("flag DF, interrupts", entryFlagInterrupts)
	return ok
}

// entryQuiet runs fn on a locked thread and with SIGURG ignored. The runtime
// sends SIGURG to a thread that runs for long, and a return from a signal
// handler takes NT and TF away.
func entryQuiet(fn func() string) string {
	const sigIgn = 1
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()
	old, e := sigprobe.Install(syscall.SIGURG, sigIgn)
	if e != 0 {
		return "sigaction: " + e.Error()
	}
	defer sigprobe.Restore(syscall.SIGURG, &old)
	return fn()
}

// entryCheck returns what is wrong with the state after a call: the answer, the
// mode the program runs in, or a flag that is gone.
func entryCheck(r rawcall.Result, want int64, flag uintptr) string {
	switch {
	case r.CS&3 != 3:
		return "the call came back with code segment 0x" + sys.Hex64(uint64(r.CS))
	case r.Ret != want:
		return "the call returned " + sys.Itoa(r.Ret) + ", want " + sys.Itoa(want)
	case r.Flags&flag != flag:
		return "flags 0x" + sys.Hex64(uint64(r.Flags)) + " after the call"
	}
	return ""
}

// entryStack: a system call with the stack pointer sp.
func entryStack(sp uintptr) string {
	want := int64(syscall.Gettid())
	r := rawcall.Call(syscall.SYS_GETTID, 0, 0, 0, 0, sp, 0)
	if bad := entryCheck(r, want, 0); bad != "" {
		return bad
	}
	if r.SP != sp {
		return "the stack pointer came back as 0x" + sys.Hex64(uint64(r.SP))
	}
	return ""
}

// entryFlagSimple: the kernel answers this call itself.
func entryFlagSimple(flag uintptr) string {
	want := int64(syscall.Gettid())
	return entryCheck(rawcall.Call(syscall.SYS_GETTID, 0, 0, 0, 0, 0, flag), want, flag)
}

// entryFlagBlocking: the linux shepherd answers this call, so the kernel
// switches to other threads and back.
func entryFlagBlocking(flag uintptr) string {
	const atFDCWD = ^uintptr(99)
	path := append([]byte(missingFile), 0)
	r := rawcall.Call(syscall.SYS_OPENAT, atFDCWD, uintptr(unsafe.Pointer(&path[0])), syscall.O_RDONLY, 0, 0, flag)
	return entryCheck(r, -int64(syscall.ENOENT), flag)
}

// entryFlagFaults: DF is set while page faults bring in new pages. The pages
// are more than 2 MiB apart, so that each needs a page table of its own too.
func entryFlagFaults() string {
	const (
		page  = 4096
		n     = 32
		step  = 2<<20 + page
		flags = syscall.MAP_ANON | syscall.MAP_PRIVATE
		prot  = syscall.PROT_READ | syscall.PROT_WRITE
	)
	// Leave some freed pages that are not zero, for the kernel to use again.
	dirty, err := syscall.Mmap(-1, 0, 4*n*page, prot, flags)
	if err != nil {
		return "mmap: " + err.Error()
	}
	for i := range dirty {
		dirty[i] = 0xFF
	}
	if err := syscall.Munmap(dirty); err != nil {
		return "munmap: " + err.Error()
	}

	mem, err := syscall.Mmap(-1, 0, n*step, prot, flags)
	if err != nil {
		return "mmap: " + err.Error()
	}
	defer syscall.Munmap(mem)
	seen, after := rawcall.Touch(uintptr(unsafe.Pointer(&mem[0])), n, step, rawcall.DF)
	if seen != 0 {
		return "a new page began with 0x" + sys.Hex64(uint64(seen))
	}
	if after&rawcall.DF == 0 {
		return "flags 0x" + sys.Hex64(uint64(after)) + " at the end"
	}
	for i := 0; i < n; i++ {
		for off, b := range mem[i*step : i*step+page] {
			want := byte(0)
			if off == 0 {
				want = rawcall.Mark
			}
			if b != want {
				return "page " + sys.Itoa(int64(i)) + ", byte " + sys.Itoa(int64(off)) + " is 0x" + sys.Hex64(uint64(b))
			}
		}
	}
	return ""
}

// entryFlagInterrupts: DF is set while timer interrupts come, for 2 s.
func entryFlagInterrupts() string {
	for start := time.Now(); time.Since(start) < 2*time.Second; {
		if flags := rawcall.Spin(20_000_000, rawcall.DF); flags&rawcall.DF == 0 {
			return "flags 0x" + sys.Hex64(uint64(flags)) + " after a while"
		}
	}
	return ""
}
