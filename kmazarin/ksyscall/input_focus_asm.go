package ksyscall

import (
	_ "unsafe" // for go:linkname
)

// Forward declarations for input focus functions provided via go:linkname.

// RequestWindowManagerKernel atomically claims the WM role for a shepherd.
// Returns true if successful.
//
//go:linkname RequestWindowManagerKernel main.requestWindowManagerKernel
func RequestWindowManagerKernel(sid int32) bool
