package kirq

import "unsafe"

// MLocksPtr returns &g.m.locks for the g at address g, or nil if g is 0, either
// offset is not set yet, or g.m is 0.
//
//go:nosplit
func MLocksPtr(g uintptr) *int32 {
	gmOff, mLocksOff := PreemptGMOffset, PreemptMLocksOffset
	if g == 0 || (gmOff == 0 && mLocksOff == 0) {
		return nil
	}
	m := *(*uintptr)(unsafe.Pointer(g + gmOff))
	if m == 0 {
		return nil
	}
	return (*int32)(unsafe.Pointer(m + mLocksOff))
}
