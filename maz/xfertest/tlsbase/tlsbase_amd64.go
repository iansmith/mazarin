// Package tlsbase points the calling thread's thread-local area (FS_BASE)
// somewhere else for a moment, with arch_prctl, as a C library may do
// (MAZ-287). Go code cannot run in between, so the work is in assembly.
package tlsbase

// Switch sets FS_BASE to base, makes yields calls of sched_yield, and sets
// FS_BASE back. The thread must be locked. setErr and backErr are what the two
// arch_prctl calls returned. If touch is not 0, seen is the word at base-8,
// read through FS after the last sched_yield; the caller must have stored G()
// there, because a signal handler looks for g at that place.
//
//go:noescape
func Switch(base, yields, touch uintptr) (setErr, backErr int64, seen uintptr)

// G returns the g that the thread-local area holds.
func G() uintptr
