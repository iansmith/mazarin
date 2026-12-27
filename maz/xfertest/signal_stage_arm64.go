package main

// sigArchCases: ARM64 has no thread-local base that a system call changes.
func sigArchCases() bool { return true }
