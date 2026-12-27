package main

import (
	"mazzy/maz/internal/teststage"
)

// testKernelBoundary runs the stages about what a program may make the kernel
// do with its own memory. targetSID is a shepherd to share pages with.
func testKernelBoundary(targetSID int) bool {
	ok := testKernelEntry()
	return testKernelMemory(targetSID) && ok
}

// stageCase runs one case under limitDelegated and prints its PASS or FAIL line. The
// case returns "" or what went wrong.
func stageCase(r *teststage.Runner, name string, fn func() string) bool {
	return r.Run(name, limitDelegated, func(st *teststage.Stage) bool {
		if bad := fn(); bad != "" {
			st.Say("FAIL " + name + ": " + bad)
			return false
		}
		st.Say("PASS " + name)
		return true
	})
}

const (
	atFDCWD     = ^uintptr(99)        // -100
	missingFile = "/no-such-file-295" // does not exist
)
