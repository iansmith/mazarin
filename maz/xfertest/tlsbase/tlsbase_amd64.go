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
// setErr is -1000 if the thread's own FS_BASE was not found.
func Switch(base, yields, touch uintptr) (setErr, backErr int64, seen uintptr) {
	o := own()
	if o == 0 {
		return -1000, -1000, 0
	}
	return change(o, base, yields, touch)
}

// Trap executes UD2, whose signal handler must move the thread-local area to a
// place that has G() at base-8. It returns the word at base-16 and what the
// arch_prctl call that moves the area back returned. The handler must skip the
// two bytes of UD2.
func Trap() (backErr int64, seen uintptr) {
	o := own()
	if o == 0 {
		return -1000, 0
	}
	return trap(o)
}

func own() uintptr
func trap(own uintptr) (backErr int64, seen uintptr)
func change(own, base, yields, touch uintptr) (setErr, backErr int64, seen uintptr)

// G returns the g that the thread-local area holds.
func G() uintptr
