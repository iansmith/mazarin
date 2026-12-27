package kirq

import "unsafe"

// MLocksPtr returns &g.m.locks for the g at address g, or nil if g is 0, either
// offset is not set yet, or g.m is 0.
//
//go:nosplit
func MLocksPtr(g uintptr) *int32 {
	gmOff := PreemptGMOffset
	if g == 0 || gmOff == 0 {
		return nil
	}
	return MLocksOfM(*(*uintptr)(unsafe.Pointer(g + gmOff)))
}

// MLocksOfM returns &m.locks for the m at address m, or nil if m is 0 or the
// offset is not set yet: the runtime starts threads before InitPreemption.
//
//go:nosplit
func MLocksOfM(m uintptr) *int32 {
	mLocksOff := PreemptMLocksOffset
	if m == 0 || mLocksOff == 0 {
		return nil
	}
	return (*int32)(unsafe.Pointer(m + mLocksOff))
}
