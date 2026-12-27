package usermode

// The kernel's own code and data are at these addresses in the page table of
// every program, for the kernel only (kmem.initProcessL0). The kernel's software
// page walk does not look at the user bit, so an address here must be refused.
const kernelLo, kernelHi = 0x40000000, 0x80000000
