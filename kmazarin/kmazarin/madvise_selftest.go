package main

import (
	"unsafe"

	"mazzy/kmazarin/klog"
)

//go:linkname runtimeMadvise runtime.madvise
//go:noescape
func runtimeMadvise(addr unsafe.Pointer, n uintptr, advice int32) int32

// runMadviseSelfTest checks that pages which the Go runtime gives back read as
// zero afterwards, and that their neighbours keep their content. The runtime
// relies on it: it does not clear memory that it has given back before it
// allocates it again. On amd64 madvise used to do nothing, so new objects held
// old pointers and the garbage collector followed them (MAZ-284).
func runMadviseSelfTest() {
	const page, dontNeed = 4096, 4 // MADV_DONTNEED
	buf := make([]byte, 5*page)
	for i := range buf {
		buf[i] = 0xA5
	}
	start := int(-uintptr(unsafe.Pointer(&buf[0]))&(page-1)) + page
	end := start + 2*page
	if ret := runtimeMadvise(unsafe.Pointer(&buf[start]), 2*page, dontNeed); ret != 0 {
		klog.Errf("[madvise-selftest] FAIL: madvise returned %d\n", ret)
		panic("runMadviseSelfTest: madvise failed")
	}
	for i, b := range buf {
		want := byte(0xA5)
		if i >= start && i < end {
			want = 0
		}
		if b != want {
			klog.Errf("[madvise-selftest] FAIL: byte %d of the buffer is %#x, want %#x (given back: %d to %d)\n", i, b, want, start, end)
			panic("runMadviseSelfTest: wrong memory content after madvise")
		}
	}
	klog.Criticalf("[MADV]", "[madvise-selftest] OK — pages given back read as zero\n")
}
