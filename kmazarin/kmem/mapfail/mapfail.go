// Package mapfail is the test-only failure injection for kmem.MapPageInProcess:
// a shepherd asks that one of its own next calls fail, so that a test can
// drive the rollback paths of the page-transfer syscalls (xfertest does).
//
// It is its own package, with nothing but atomics in it, so that it can be
// tested on the host; kmem does not build there.
//
// The injection belongs to the shepherd that armed it. Only calls made while
// that shepherd is the caller count down or fire. It used to be machine-wide:
// any process that mapped a page while xfertest was armed took the failure
// (a bogus error for that process, a false FAIL for xfertest) or moved the
// countdown (MAZ-277).
//
// What it does not tell apart: the threads of the arming shepherd. A map
// call made for another thread of that shepherd between Arm and the call
// under test counts like any other.
package mapfail

import "sync/atomic"

// state is 0 when disarmed. When armed, the low 32 bits hold how many calls
// of the owner are left up to and including the one that fails (1 = the next
// call fails), and bits 32..47 hold the owner's SID. The count is never 0
// while armed, so the word is 0 only when disarmed and the disarmed check is
// one load.
var state atomic.Uint64

// Arm makes the n-th next call of shepherd sid fail (n = 1: the next one).
// It replaces whatever was armed before, by sid or by anyone else: there is
// one injection, not one per shepherd. n <= 0 is Disarm(sid).
//
//go:nosplit
func Arm(sid int16, n int32) {
	if n <= 0 {
		Disarm(sid)
		return
	}
	state.Store(uint64(uint16(sid))<<32 | uint64(uint32(n)))
}

// Disarm clears the injection if sid owns it. The kernel also calls it when
// a shepherd is torn down, so that an injection does not outlive its owner
// and fire for the next shepherd that is given the same SID.
//
//go:nosplit
func Disarm(sid int16) {
	for {
		s := state.Load()
		if s == 0 || int16(s>>32) != sid {
			return
		}
		if state.CompareAndSwap(s, 0) {
			return
		}
	}
}

// Armed reports whether an injection is armed, for any shepherd. This is the
// whole cost on the production path: one load and one branch.
//
//go:nosplit
func Armed() bool {
	return state.Load() != 0
}

// Consume is called for each MapPageInProcess call made while shepherd caller
// is running. It reports whether this call must fail. A call that fails
// disarms the injection, so the calls a rollback makes afterwards succeed.
//
//go:nosplit
func Consume(caller int16) bool {
	for {
		s := state.Load()
		if s == 0 || int16(s>>32) != caller {
			return false
		}
		// Count down; the call that finds 1 fails and leaves the word 0.
		next := s - 1
		fire := uint32(s) == 1
		if fire {
			next = 0
		}
		if state.CompareAndSwap(s, next) {
			return fire
		}
	}
}
