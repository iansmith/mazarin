package sigprobe

const (
	trapLen  = 2 // UD2
	storeLen = 3 // MOVB $0, (AX)

	// OffPC and OffFlags are offsets in the ucontext.
	OffPC    = 40 + 128
	OffFlags = 40 + 136
	// OffFP is where the frame would say which FP state it has; 0 means that
	// this architecture's frame has none (MAZ-283).
	OffFP = 0

	// PrivilegedFlags is a value for OffFlags that user code may not set: I/O
	// privilege level 3, nested task, single step, and interrupts off. The
	// carry flag is what it may set.
	PrivilegedFlags = 3<<12 | 1<<14 | 1<<8 | KeptFlags
	KeptFlags       = 1 << 0
	// CheckFlags are the flags Trap's result must have exactly as in
	// KeptFlags, but for the interrupt flag, which must be set.
	CheckFlags = 3<<12 | 1<<14 | 1<<8 | 1<<9 | 1<<0 | 1<<6
	WantFlags  = 1<<9 | KeptFlags
)
