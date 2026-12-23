//go:build amd64

package main

// x86_64 has no way to start an application processor yet. Diplomat does not
// park the APs before ExitBootServices and passes no mailbox address, and the
// kernel has no INIT-SIPI-SIPI sequence or real-mode trampoline. Bringing up
// x86_64 secondaries needs one of those two: APs parked by Diplomat in long
// mode on the kernel's page tables, polling a mailbox slot for an address to
// jump to, or the SIPI path.

// platformSMPAvailable reports whether secondary CPUs can be woken.
// On x86_64 they cannot.
//
//go:nosplit
func platformSMPAvailable() bool {
	print("[SMP] x86_64: no way to start application processors yet\n")
	return false
}

// platformWakeCPU is where a secondary CPU would be woken. It is not
// implemented, always returns a negative error code and never reports a CPU
// as woken.
//
//go:nosplit
func platformWakeCPU(cpuID uint64, entryPoint uintptr, contextID uint64) int64 {
	return -1
}

// platformWakeErrorString returns a human-readable string for a wake error code.
func platformWakeErrorString(code int64) string {
	return "AP wake not implemented"
}
