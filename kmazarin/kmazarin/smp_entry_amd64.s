#include "go_asm.h"
#include "textflag.h"

// secondaryCPUEntry is the entry point for secondary CPUs on x86_64.
//
// STATUS: nothing can reach this code yet. It expects a CPU already in 64-bit
// long mode on the kernel's page tables, which is the state an application
// processor would be in if Diplomat parked it on an AP mailbox. Diplomat does
// not do that, and platformWakeCPU has no wake to perform (see smp_amd64.go).
//
// Steps:
// 1. Read APIC ID (CPUID leaf 1, EBX[31:24]) -> CPU ID, checked against MaxCPUs
// 2. Compute perCPU pointer: &perCPUData + cpuID * sizeof(PerCPU)
// 3. Load G0StackTop -> set RSP
// 4. Store 1 to Online with a full barrier
// 5. Park in HLT with interrupts disabled
//
// It parks rather than taking work because this CPU has none of the per-CPU
// state the kernel's handlers assume. Before STI is safe here it needs the
// kernel's GDT and IDT loaded, its own TSS (with PerCPU.ExceptionStackTop, which
// is allocated but not installed anywhere yet), its LAPIC and timer enabled,
// its per-CPU base set up, and a Go g and m bound to its g0 stack.
//
// The APIC ID is used directly as the index into perCPUData, which assumes
// APIC IDs are dense and start at 0.
//
// func secondaryCPUEntry()
TEXT ·secondaryCPUEntry(SB), NOSPLIT|NOFRAME, $0
    // Keep interrupts off until this CPU can handle one.
    CLI

    // Step 1: Get CPU ID from APIC ID
    MOVL    $1, AX
    CPUID
    SHRL    $24, BX
    MOVBQZX BL, R12             // R12 = CPU ID

    // The APIC ID can be up to 255 and perCPUData has MaxCPUs entries, so a
    // CPU outside the array parks without touching memory or marking itself
    // online.
    CMPQ    R12, $const_MaxCPUs
    JAE     secondary_park

    // Step 2: Compute per-CPU data address
    LEAQ    ·perCPUData(SB), R13 // R13 = base of perCPUData array
    MOVQ    $PerCPU__size, R14
    IMULQ   R12, R14             // R14 = cpuID * sizeof(PerCPU)
    ADDQ    R14, R13             // R13 = pointer to our PerCPU struct

    // Step 3: Set up stack from G0StackTop.
    // StartSecondaryCPUs records the stacks before it wakes any CPU, so a
    // CPU without one was never meant to start. Park; do not retry. The test
    // is on a scratch register so RSP is never loaded with zero.
    MOVQ    PerCPU_G0StackTop(R13), AX
    TESTQ   AX, AX
    JZ      secondary_park
    MOVQ    AX, SP               // RSP = G0StackTop

    // Step 4: Mark CPU as online
    MOVL    $1, AX
    XCHGL   AX, PerCPU_Online(R13) // Atomic store with full barrier

    // Step 5: Park. Interrupts stay disabled (see the header for what
    // enabling them needs). HLT can still return on NMI or SMI, so it has to
    // be a loop.
secondary_park:
    HLT
    JMP     secondary_park

// getSecondaryCPUEntryAddr returns the address of secondaryCPUEntry
// for use with the AP mailbox wake mechanism.
//
// func getSecondaryCPUEntryAddr() uintptr
TEXT ·getSecondaryCPUEntryAddr(SB), NOSPLIT|NOFRAME, $0-8
    LEAQ    ·secondaryCPUEntry(SB), AX
    MOVQ    AX, ret+0(FP)
    RET
