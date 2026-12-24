package ksyscall

import (
	"mazzy/kmazarin/proc"
	_ "unsafe" // Required for go:linkname
)

// kernelSpanGroup is the fallback span group for kernel-context calls
// (when proc.CurrentShepherd() returns nil). Kernel threads do not perform
// userspace mmap, so this group is effectively unused in practice.
var kernelSpanGroup proc.LockedSpanGroup

// getCurrentSpanGroup returns the span group for the current process.
//
//go:nosplit
func getCurrentSpanGroup() *proc.LockedSpanGroup {
	p := proc.CurrentShepherd()
	if p == nil {
		return &kernelSpanGroup
	}
	return &p.Spans
}

// addSpan records a new VA reservation for the current process.
//
//go:nosplit
func addSpan(start, length uint64) bool {
	return getCurrentSpanGroup().Add(start, length)
}

// removeSpan removes/splits spans overlapping the given range.
//
//go:nosplit
func removeSpan(start, length uint64) {
	getCurrentSpanGroup().Remove(start, length)
}

// tryReserveHint attempts to reserve a hint address if it doesn't overlap.
//
//go:nosplit
func tryReserveHint(hint, length uint64) uint64 {
	return getCurrentSpanGroup().TryReserve(hint, length)
}

// findSpanOverlapEnd returns the end of any span overlapping [start, start+length).
// Returns 0 if no overlap. Used by the bump allocator to skip past reserved regions.
//
//go:nosplit
func findSpanOverlapEnd(start, length uint64) uint64 {
	return getCurrentSpanGroup().FindOverlapEnd(start, length)
}
