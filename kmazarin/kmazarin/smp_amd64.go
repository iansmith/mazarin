//go:build amd64

package main

// Wake error codes returned by platformWakeCPU.
const (
	wakeErrInvalidCPU     = -1
	wakeErrNoMailbox      = -2
	wakeErrNotImplemented = -3
)

// mailboxBase is meant to hold the physical address of an AP mailbox array:
// one uint64 per CPU, 0 = parked, non-zero = address to jump to.
//
// Nothing sets it. Diplomat does not park the application processors before
// ExitBootServices and does not pass a mailbox address, so it is always 0 and
// platformSMPAvailable always reports false. Bringing up x86_64 secondaries
// needs either that Diplomat support (APs parked in long mode on the kernel's
// page tables, polling the mailbox) or an INIT-SIPI-SIPI sequence from the
// kernel with a real-mode trampoline.
var mailboxBase uintptr

// platformSMPAvailable returns true if the mailbox wake mechanism is available.
// On x86_64, this checks whether diplomat provided a valid mailbox address.
//
//go:nosplit
func platformSMPAvailable() bool {
	if mailboxBase == 0 {
		print("[SMP] x86_64: no AP mailbox provided by bootloader\n")
		return false
	}
	print("[SMP] x86_64: AP mailbox at ")
	printHex64(uint64(mailboxBase))
	print("\n")
	return true
}

// platformWakeCPU is where a secondary CPU would be woken by writing the entry
// point to its mailbox slot. The write is not implemented, because there is no
// mailbox and so no slot layout to write to (see mailboxBase). It always
// returns a negative error code and never reports a CPU as woken.
//
//go:nosplit
func platformWakeCPU(cpuID uint64, entryPoint uintptr, contextID uint64) int64 {
	if cpuID == 0 || cpuID >= MaxCPUs {
		return wakeErrInvalidCPU
	}
	if mailboxBase == 0 {
		return wakeErrNoMailbox
	}
	return wakeErrNotImplemented
}

// platformWakeErrorString returns a human-readable string for a wake error code.
func platformWakeErrorString(code int64) string {
	switch code {
	case 0:
		return "success"
	case wakeErrInvalidCPU:
		return "invalid CPU ID"
	case wakeErrNoMailbox:
		return "no mailbox from bootloader"
	case wakeErrNotImplemented:
		return "mailbox wake not implemented"
	default:
		return "unknown error"
	}
}
