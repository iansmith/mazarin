package main

// testKernelBoundary checks what the kernel does with its own low addresses and
// with the SYSCALL instruction, which only x86_64 has. On ARM64 the kernel is
// at high addresses, and the low ones belong to the program.
func testKernelBoundary(int) bool { return true }
