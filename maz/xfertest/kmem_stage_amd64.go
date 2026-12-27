package main

import (
	"syscall"
	"time"
	"unsafe"

	"mazzy/maz/internal/teststage"
	"mazzy/mazarin/sys"
	"mazzy/shared/mazzy"
)

var kmemStages = teststage.New("[kmemtest] ", uart)

// kmemAddrs are addresses in the kernel's low gigabyte, which is in every
// program's page table on x86_64: one in the kernel image, which is mapped with
// 4 KiB pages, and one in RAM that is mapped with a 2 MiB block.
var kmemAddrs = [...]uintptr{sigKernelImage, 0x50000000}

// kmemCall makes one system call with a kernel address.
type kmemCall func(addr uintptr) syscall.Errno

// testKernelMemory is the MAZ-295 stage: a system call must refuse a kernel
// address with EFAULT, as it refuses any address that is not the program's.
//
// The stage sees only what the calls return. A program cannot read kernel
// memory back, so the stage cannot show that kernel memory did not change.
func testKernelMemory(targetSID int) bool {
	ok := true
	run := func(name string, fn func() string) {
		ok = stageCase(kmemStages, name, limitDelegated, fn) && ok
	}
	refused := func(name string, call kmemCall) {
		run(name, func() string { return kmemRefused(call) })
	}
	sid := uintptr(targetSID)

	refused("futex word", func(addr uintptr) syscall.Errno {
		// The time limit is for a kernel that reads the word and finds this
		// value there.
		const val = 0xA5C396E1
		ts := syscall.Timespec{Nsec: int64(10 * time.Millisecond)}
		return kmemSyscall(syscall.SYS_FUTEX, addr, 0, val, uintptr(unsafe.Pointer(&ts)))
	})
	refused("futex timeout", func(addr uintptr) syscall.Errno {
		word := uint32(1)
		return kmemSyscall(syscall.SYS_FUTEX, uintptr(unsafe.Pointer(&word)), 0, 1, addr)
	})
	run("write to a pipe", kmemPipeWrite)
	run("read from a pipe", kmemPipeRead)
	refused("openat path", func(addr uintptr) syscall.Errno {
		const atFDCWD = ^uintptr(99)
		return kmemSyscall(syscall.SYS_OPENAT, atFDCWD, addr, syscall.O_RDONLY, 0)
	})
	refused("nanosleep", func(addr uintptr) syscall.Errno {
		return kmemSyscall(syscall.SYS_NANOSLEEP, addr, 0, 0, 0)
	})
	refused("QueryInputDevices", func(addr uintptr) syscall.Errno {
		return kmemSyscall(mazzy.SysQueryInputDevices, addr, 0, 0, 0)
	})
	refused("GetFramebuffer", func(addr uintptr) syscall.Errno {
		return kmemSyscall(mazzy.SysGetFramebuffer, addr, 0, 0, 0)
	})
	refused("ShepherdInfo", func(addr uintptr) syscall.Errno {
		return kmemSyscall(mazzy.SysShepherdInfo, addr, 1, 0, 0)
	})
	refused("SharePages", func(addr uintptr) syscall.Errno {
		return kmemSyscall(mazzy.SysSharePages, sid, addr, 0, 0)
	})
	refused("SharePagesWithTarget", func(addr uintptr) syscall.Errno {
		return kmemSyscall(mazzy.SysSharePagesWithTarget, sid, addr, 1, 0)
	})
	refused("ShareNetPageWithClient", func(addr uintptr) syscall.Errno {
		return kmemSyscall(mazzy.SysShareNetPageWithClient, sid, addr, 0, 0)
	})
	run("munmap", func() string {
		return kmemStillWorks(func(addr uintptr) { kmemSyscall(syscall.SYS_MUNMAP, addr, 4096, 0, 0) })
	})
	run("madvise", func() string {
		return kmemStillWorks(func(addr uintptr) {
			kmemSyscall(syscall.SYS_MADVISE, addr, 4096, syscall.MADV_DONTNEED, 0)
		})
	})
	return ok
}

// kmemSyscall does not hold the processor while the call blocks, so that the
// limit of the stage works.
func kmemSyscall(nr, a0, a1, a2, a3 uintptr) syscall.Errno {
	_, _, e := syscall.Syscall6(nr, a0, a1, a2, a3, 0, 0)
	return e
}

// kmemWrong says that a call with addr did not return EFAULT.
func kmemWrong(addr uintptr, e syscall.Errno) string {
	return "address 0x" + sys.Hex64(uint64(addr)) + " returned " + sys.Itoa(int64(e)) + ", want 14; "
}

// kmemRefused makes the call with every address and reports all wrong answers.
func kmemRefused(call kmemCall) (bad string) {
	for _, addr := range kmemAddrs {
		if e := call(addr); e != syscall.EFAULT {
			bad += kmemWrong(addr, e)
		}
	}
	return bad
}

// kmemPipeWrite: nothing arrives in the pipe.
func kmemPipeWrite() (bad string) {
	for _, addr := range kmemAddrs {
		var p [2]int
		if err := syscall.Pipe2(p[:], 0); err != nil {
			return bad + "pipe2: " + err.Error()
		}
		if e := kmemSyscall(syscall.SYS_WRITE, uintptr(p[1]), addr, 64, 0); e != syscall.EFAULT {
			bad += kmemWrong(addr, e)
		}
		// A byte of our own, so that the read does not block.
		var buf [128]byte
		if _, err := syscall.Write(p[1], []byte{'.'}); err != nil {
			bad += "write after it: " + err.Error() + "; "
		} else if n, err := syscall.Read(p[0], buf[:]); err != nil {
			bad += "read after it: " + err.Error() + "; "
		} else if n != 1 || buf[0] != '.' {
			bad += sys.Itoa(int64(n)) + " bytes arrived, want 1; "
		}
		syscall.Close(p[0])
		syscall.Close(p[1])
	}
	return bad
}

// kmemPipeRead: a read of eight bytes that are there.
func kmemPipeRead() (bad string) {
	for _, addr := range kmemAddrs {
		var p [2]int
		if err := syscall.Pipe2(p[:], 0); err != nil {
			return bad + "pipe2: " + err.Error()
		}
		if _, err := syscall.Write(p[1], make([]byte, 8)); err != nil {
			bad += "write before it: " + err.Error() + "; "
		} else if e := kmemSyscall(syscall.SYS_READ, uintptr(p[0]), addr, 8, 0); e != syscall.EFAULT {
			bad += kmemWrong(addr, e)
		}
		syscall.Close(p[0])
		syscall.Close(p[1])
	}
	return bad
}

// kmemStillWorks makes the call with every address. Whatever it returns, the
// kernel must go on: memory, a delegated call, and a sleep. The sleep is the
// system call: time.Sleep took up to 60 s here on a kernel that was fine.
func kmemStillWorks(call func(addr uintptr)) string {
	for _, addr := range kmemAddrs {
		call(addr)
		mem, err := syscall.Mmap(-1, 0, 4096, syscall.PROT_READ|syscall.PROT_WRITE, syscall.MAP_ANON|syscall.MAP_PRIVATE)
		if err != nil {
			return "mmap after it: " + err.Error()
		}
		mem[0] = 1
		if err := syscall.Munmap(mem); err != nil {
			return "munmap after it: " + err.Error()
		}
		if fd, err := syscall.Open(missingFile, syscall.O_RDONLY, 0); err != syscall.ENOENT {
			return "open of a missing file after it returned " + sys.Itoa(int64(fd))
		}
		ts := syscall.Timespec{Nsec: int64(20 * time.Millisecond)}
		if e := kmemSyscall(syscall.SYS_NANOSLEEP, uintptr(unsafe.Pointer(&ts)), 0, 0, 0); e != 0 {
			return "nanosleep after it: " + e.Error()
		}
	}
	return ""
}

// missingFile is a file that does not exist.
const missingFile = "/no-such-file-295"
