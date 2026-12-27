package main

import (
	"runtime"
	"syscall"
	"unsafe"

	"mazzy/maz/xfertest/tlsbase"
	"mazzy/mazarin/sys"
)

// testTLSBase is the MAZ-287 stage: a program may put its thread-local area
// anywhere, and the kernel must neither need that memory nor change it.
//
//	untouched page  FS_BASE points into a page that no one has touched yet.
//	                The kernel read the word below FS_BASE when an exception
//	                interrupted it, took a page fault on that, read the word
//	                again, and ran out of stack.
//	bad address     arch_prctl refuses an address outside user memory, as
//	                Linux does. Loading it would fault in the kernel.
//	kept            the new FS_BASE is still there after other threads ran.
func testTLSBase() bool {
	const page, ePERM = 4096, -1
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()
	fail := func(what string) bool {
		sys.UartWriteString("[tlstest] FAIL " + what + "\n")
		return false
	}
	mem, err := syscall.Mmap(-1, 0, 2*page, syscall.PROT_READ|syscall.PROT_WRITE, syscall.MAP_ANON|syscall.MAP_PRIVATE)
	if err != nil {
		return fail("mmap: " + err.Error())
	}
	defer syscall.Munmap(mem)
	base := uintptr(unsafe.Pointer(&mem[0]))
	result := func(set, back int64) string {
		return "arch_prctl returned " + sys.Itoa(set) + " and, to go back, " + sys.Itoa(back)
	}

	if set, back, _ := tlsbase.Switch(base+64, 0, 0); set != 0 || back != 0 {
		return fail("untouched page: " + result(set, back))
	}
	for i, b := range mem[:page] {
		if b != 0 {
			return fail("untouched page: byte " + sys.Itoa(int64(i)) + " is not 0")
		}
	}
	for _, bad := range [...]uintptr{1 << 47, 1 << 63} {
		if set, back, _ := tlsbase.Switch(bad, 0, 0); set != ePERM || back != 0 {
			return fail("bad address: " + result(set, back))
		}
	}
	g := tlsbase.G()
	*(*uintptr)(unsafe.Pointer(&mem[page+56])) = g
	if set, back, seen := tlsbase.Switch(base+page+64, 200, 1); set != 0 || back != 0 || seen != g {
		return fail("kept: " + result(set, back) + ", g=" + sys.Itoa(int64(g)) + " read=" + sys.Itoa(int64(seen)))
	}
	sys.UartWriteString("[tlstest] PASS thread-local area\n")
	return true
}
