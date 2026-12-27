package usermode

// Page table entries, as the kernel's software walk of a program's page table
// sees them. An x86_64 program has the kernel's own code and data in its page
// table, for the kernel only and partly as 2 MB pages.

// Bits of an x86_64 page table entry.
const (
	x86Present = 1 << 0
	x86User    = 1 << 2
	x86PS      = 1 << 7 // in an entry above the last level: a large page
)

// Bits of an ARM64 descriptor.
const (
	arm64Valid = 1 << 0
	arm64Table = 1 << 1 // a table, or at the last level a page
	arm64EL0   = 1 << 6 // AP[1]: a program may use the page
)

// X86UserTable says whether e, an entry above the last level, points to a
// table of a program's own mappings.
//
//go:nosplit
func X86UserTable(e uint64) bool {
	return e&(x86Present|x86User|x86PS) == x86Present|x86User
}

// X86UserPage says whether e, an entry of the last level, is a page that the
// program may use. Bit 7 is a memory type bit here, not PS.
//
//go:nosplit
func X86UserPage(e uint64) bool {
	return e&(x86Present|x86User) == x86Present|x86User
}

// ARM64UserTable is X86UserTable for ARM64, where the levels above the last do
// not say who may use the memory.
//
//go:nosplit
func ARM64UserTable(e uint64) bool {
	return e&(arm64Valid|arm64Table) == arm64Valid|arm64Table
}

// ARM64UserPage is X86UserPage for ARM64.
//
//go:nosplit
func ARM64UserPage(e uint64) bool {
	const page = arm64Valid | arm64Table | arm64EL0
	return e&page == page
}

// InKernelImage says whether addr is one of the user addresses that the kernel
// has for its own code and data.
//
//go:nosplit
func InKernelImage(addr uint64) bool { return within(addr, kernelLo, kernelHi) }

//go:nosplit
func within(addr, lo, hi uint64) bool { return addr >= lo && addr < hi }
