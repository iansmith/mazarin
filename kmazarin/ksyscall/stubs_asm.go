package ksyscall

import _ "unsafe" // for go:linkname

// Forward declarations for yield-related functions

//go:linkname threadFindReadyForYield main.ThreadFindReady
func threadFindReadyForYield() uintptr

//go:linkname setSyscallSwitchTargetForYield main.SetSyscallSwitchTarget
func setSyscallSwitchTargetForYield(target uintptr)

// thread0HasPendingWork returns true if the current thread is thread 0
// AND there is pending kernel dispatch work (RunShepherd/UringConnect/CloneExec).
// Used by SyscallSchedYield to skip OS-level thread switches when
// thread 0 has pending work, allowing Go's goroutine scheduler to
// reach the dispatcher goroutine in KernelIdleLoop.
//
//go:linkname thread0HasPendingWork main.Thread0HasPendingWork
func thread0HasPendingWork() bool
