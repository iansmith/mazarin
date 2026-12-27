package main

import (
	"time"

	"mazzy/maz/internal/teststage"
)

// testKernelBoundary runs the stages about what a program may make the kernel
// do with its own memory. targetSID is a shepherd to share pages with.
func testKernelBoundary(targetSID int) bool {
	ok := testKernelEntry()
	return testKernelMemory(targetSID) && ok
}

// stageCase runs one case under a limit and prints its PASS or FAIL line. The
// case returns "" or what went wrong.
func stageCase(r *teststage.Runner, name string, limit time.Duration, fn func() string) bool {
	return r.Run(name, limit, func(st *teststage.Stage) bool {
		if bad := fn(); bad != "" {
			st.Say("FAIL " + name + ": " + bad)
			return false
		}
		st.Say("PASS " + name)
		return true
	})
}
