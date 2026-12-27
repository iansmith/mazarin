package main

import (
	"unsafe"

	"mazzy/kmazarin/klog"
)

// tlsFaultProbe sets FS_BASE to fsBase, the g at fsBase-8 to tlsG and R14 to
// r14, reads the byte at addr and returns FS_BASE and the g it finds after
// that, and the number of exceptions the read caused. It restores
// everything and runs with interrupts masked.
//
//go:noescape
func tlsFaultProbe(addr unsafe.Pointer, fsBase, tlsG, r14 uint64) (fsAfter, gAfter, faults uint64)

// tlsProbeBuf keeps the pages that the test faults on at one address.
var tlsProbeBuf []byte

// tlsProbeArea is the thread-local area of an imagined kernel thread.
var tlsProbeArea [2]uint64

// runKernelTLSSelfTest checks that an exception in kernel code gives back the
// thread-local area and the g in it exactly as they were. On amd64 g is also in
// R14, and the runtime changes the two one after the other, so neither can be
// derived from the other (MAZ-287).
func runKernelTLSSelfTest() {
	const page, dontNeed = 4096, 4 // MADV_DONTNEED
	growStackForSyscall()
	tlsProbeBuf = make([]byte, 2*page)
	fault := unsafe.Pointer(&tlsProbeBuf[-uintptr(unsafe.Pointer(&tlsProbeBuf[0]))&(page-1)])
	const goroutine = 0xffff800148008000 // like the address of a heap g
	ownArea := uint64(uintptr(unsafe.Pointer(&tlsProbeArea[1])))

	for _, c := range [...]struct {
		name              string
		fsBase, tlsG, r14 uint64
	}{
		{"morestack, before newstack", kmazarinFSBase, kmazarinG0Addr, goroutine},
		{"systemstack, after the switch back", kmazarinFSBase, goroutine, kmazarinG0Addr},
		{"a kernel thread with its own area", ownArea, goroutine, goroutine},
	} {
		if ret := runtimeMadvise(fault, page, dontNeed); ret != 0 {
			panic("runKernelTLSSelfTest: madvise failed")
		}
		fs, g, faults := tlsFaultProbe(fault, c.fsBase, c.tlsG, c.r14)
		if faults == 0 {
			panic("runKernelTLSSelfTest: the read caused no page fault")
		}
		if fs != c.fsBase || g != c.tlsG {
			klog.Errf("[tls-selftest] FAIL: %s: FS_BASE %#x and g %#x after a page fault, want %#x and %#x\n", c.name, fs, g, c.fsBase, c.tlsG)
			panic("runKernelTLSSelfTest: an exception changed the thread-local area")
		}
	}
	tlsProbeBuf = nil
	klog.Criticalf("[TLS]", "[tls-selftest] OK — a page fault in the kernel keeps FS_BASE and g\n")
}
