package main

// mapExceptionToSignal maps an x86_64 exception to a Linux signal. The vector
// is in the low 8 bits of excInfo; above it is the error code of a page fault.
//
//go:nosplit
func mapExceptionToSignal(excInfo uint64) int {
	switch excInfo & 0xFF {
	case 0: // #DE - Divide Error
		return _SIGFPE
	case 6: // #UD - Invalid Opcode
		return _SIGILL
	case 7: // #NM - Device Not Available (FPU)
		return _SIGFPE
	case 11: // #NP - Segment Not Present
		return _SIGBUS
	case 12: // #SS - Stack-Segment Fault
		return _SIGSEGV
	case 13: // #GP - General Protection Fault
		return _SIGSEGV
	case 14: // #PF - Page Fault
		return _SIGSEGV
	case 16: // #MF - x87 FP Exception
		return _SIGFPE
	case 17: // #AC - Alignment Check
		return _SIGBUS
	case 19: // #XM/#XF - SIMD FP Exception
		return _SIGFPE
	default:
		return _SIGSEGV
	}
}

// mapExceptionToSICode maps an x86_64 exception to a Linux si_code. Bit 0 of a
// page fault's error code is set when there is a page, but not for this access.
//
//go:nosplit
func mapExceptionToSICode(signum int, excInfo uint64) int32 {
	if signum == _SIGSEGV {
		if excInfo&0xFF == 14 && excInfo>>8&1 != 0 {
			return _SEGV_ACCERR
		}
		return _SEGV_MAPERR
	}
	return 1
}
