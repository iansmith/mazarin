package usermode

// The kernel's own code and data are at these addresses in the page table of
// every program, for the kernel only (kmem.initProcessL0). A program has no memory
// here; the kernel's own Go code passes such addresses to system calls.
const kernelLo, kernelHi = 0x40000000, 0x80000000
