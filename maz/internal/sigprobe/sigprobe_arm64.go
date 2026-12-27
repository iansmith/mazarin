package sigprobe

const (
	trapLen  = 4
	storeLen = 4

	// OffPC and OffFlags are offsets in the ucontext.
	OffPC    = 176 + 264
	OffFlags = 176 + 272
	// OffFP is the header of the FP state record.
	OffFP = 176 + 288

	// PrivilegedFlags is a value for OffFlags that user code may not set:
	// kernel mode (EL1h) with every interrupt masked. The N flag is what it
	// may set.
	PrivilegedFlags = 0x5 | 0xF<<6 | KeptFlags
	KeptFlags       = 1 << 31
	// Trap returns only the condition flags.
	CheckFlags = 0xF << 28
	WantFlags  = KeptFlags
)
