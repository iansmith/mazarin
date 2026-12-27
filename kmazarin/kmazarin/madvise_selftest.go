package main

import (
	"unsafe"

	"mazzy/kmazarin/klog"
	"mazzy/kmazarin/kmem"
)

//go:linkname runtimeMadvise runtime.madvise
//go:noescape
func runtimeMadvise(addr unsafe.Pointer, n uintptr, advice int32) int32

// madviseTestBuf keeps the self-test's buffer on the heap, not on the stack.
var madviseTestBuf []byte

// growStackForSyscall makes room on this goroutine's stack. On amd64 a system
// call of the kernel runs its handler on the caller's stack, which cannot grow
// there. (The runtime itself calls madvise on g0.)
//
//go:noinline
func growStackForSyscall() {
	var room [8192]byte
	touch(&room)
}

//go:noinline
func touch(room *[8192]byte) { room[0] = 1 }

// runMadviseSelfTest checks the memory that the Go runtime gives back:
//   - It reads as zero afterwards. The runtime does not clear it before it
//     allocates it again. On amd64 madvise used to do nothing, so new objects
//     held old pointers and the garbage collector followed them (MAZ-284).
//   - Its neighbours keep their content.
//   - Its physical frames are free again. They used to stay pinned for good.
func runMadviseSelfTest() {
	const page, dontNeed, rounds = 4096, 4, 64 // MADV_DONTNEED
	growStackForSyscall()
	buf := make([]byte, 5*page)
	madviseTestBuf = buf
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

	_, before := kmem.GetFrameStats()
	for range rounds {
		runtimeMadvise(unsafe.Pointer(&buf[start]), 2*page, dontNeed)
		buf[start], buf[start+page] = 1, 1 // each takes a frame again
	}
	// Other kernel threads may take a few frames meanwhile.
	if _, after := kmem.GetFrameStats(); after+rounds < before {
		klog.Errf("[madvise-selftest] FAIL: %d free frames before and %d after giving 2 pages back %d times\n", before, after, rounds)
		panic("runMadviseSelfTest: madvise loses frames")
	}
	madviseTestBuf = nil
	klog.Criticalf("[MADV]", "[madvise-selftest] OK — pages given back read as zero and their frames are free\n")
}
