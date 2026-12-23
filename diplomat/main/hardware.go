// diplomat/main/hardware.go - Architecture-neutral hardware info types

package main

import "mazzy/shared/bootmem"

// HardwareInfo holds hardware information discovered from UEFI.
type HardwareInfo struct {
	CPUCount uint64 // Number of processors
	RAMBase  uint64 // Physical base address of RAM
	RAMSize  uint64 // Total RAM size in bytes
}

// EFI_MP_SERVICES_PROTOCOL is the UEFI PI multiprocessor services protocol.
// Every member is a function pointer and there is no revision field, so
// GetNumberOfProcessors is at offset 0. The ARM64 call stub takes the offset
// from this struct through go_asm.h.
type EFI_MP_SERVICES_PROTOCOL struct {
	GetNumberOfProcessors uintptr
	GetProcessorInfo      uintptr
	StartupAllAPs         uintptr
	StartupThisAP         uintptr
	SwitchBSP             uintptr
	EnableDisableAP       uintptr
	WhoAmI                uintptr
}

// ramRegionScratch collects usable RAM regions from the UEFI memory map for
// bootmem.LargestContiguousRAM. Package-level (not stack) to keep queryRAM's
// frame small; sized for the most descriptors memMapQueryBuf (32KB) can hold.
var ramRegionScratch [1024]bootmem.Region
