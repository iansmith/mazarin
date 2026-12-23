//go:build arm64

// smp_entry_arm64.s - Secondary CPU entry point for SMP boot
//
// STATUS: nothing can reach this code yet. PSCI CPU_ON starts a CPU with the
// MMU off at a physical address; this code is linked at a kernel virtual
// address and uses kernel virtual addresses from its first instructions. The
// trampoline that turns the MMU on and then branches here is not written, and
// platformSMPAvailable refuses to wake anything until it is (see
// arm64SecondaryEntryReady in smp_arm64.go).
//
// Once entered at EL1 with the kernel's page tables live, each secondary CPU:
// 1. Reads its CPU ID from MPIDR_EL1 and checks it against MaxCPUs
// 2. Sets up stacks (SP_EL1 and SP_EL0) from per-CPU data
// 3. Enables FPU
// 4. Installs exception vectors
// 5. Disables alignment checking
// 6. Initializes its banked GIC CPU Interface (GICC) registers
// 7. Marks itself as online
// 8. Parks in WFI with interrupts masked
//
// It parks rather than taking work because it has no Go g or m: R28 is not a
// g, and the exception handlers call Go code that needs one. Before IRQs may
// be unmasked here this CPU needs a g0 and m bound to its g0 stack, its own
// timer PPI enabled and programmed, and interrupts routed to it in the GIC
// distributor.

#include "go_asm.h"
#include "textflag.h"

// ============================================================================
// Secondary CPU Entry Point
// ============================================================================
// PSCI CPU_ON passes context_id in X0. It is not used: the CPU ID comes from
// MPIDR_EL1, so a wrong context_id cannot send a CPU to another CPU's stacks.
//
// func secondaryCPUEntry()
TEXT ·secondaryCPUEntry(SB), NOSPLIT|NOFRAME, $0
	// Keep every exception class masked until this CPU can handle one.
	MSR	$0xF, DAIFSet

	// ========================================
	// Step 1: Get CPU ID from MPIDR_EL1
	// ========================================
	// Aff0 (bits 7:0) is the CPU ID; see WakeCPU for when that holds.
	// Aff0 can be up to 255 and perCPUData has MaxCPUs entries, so a CPU
	// outside the array parks without touching memory or marking itself
	// online.
	MRS	MPIDR_EL1, R0
	AND	$0xFF, R0, R19		// R19 = CPU ID
	CMP	$const_MaxCPUs, R19
	BHS	secondary_park

	// ========================================
	// Step 2: Compute per-CPU data address
	// ========================================
	// Address = &perCPUData[0] + (cpuID * sizeof(PerCPU))
	MOVD	$·perCPUData(SB), R20	// R20 = base of perCPUData array
	MOVD	$PerCPU__size, R1
	MUL	R1, R19, R1		// R1 = cpuID * sizeof(PerCPU)
	ADD	R1, R20, R20		// R20 = pointer to our PerCPU struct

	// ========================================
	// Step 3: Set up stacks
	// ========================================
	MOVD	PerCPU_G0StackTop(R20), R1		// R1 = G0StackTop
	MOVD	PerCPU_ExceptionStackTop(R20), R2	// R2 = ExceptionStackTop

	// StartSecondaryCPUs records the stacks before it wakes any CPU, so a
	// CPU without them was never meant to start. Park; do not retry.
	CBZ	R1, secondary_park
	CBZ	R2, secondary_park

	// The kernel runs in EL1t: SP_EL0 is the g0 stack and SP_EL1 is the
	// exception stack. At EL1 neither can be written as a system register
	// in every mode: "MSR Xn, SP_EL1" is only defined at EL2 and above, and
	// "MSR Xn, SP_EL0" is undefined while SP_EL0 is the selected stack
	// pointer. So select SP_EL1, write it as the stack pointer, write
	// SP_EL0 while it is not selected, then switch to SP_EL0.
	MSR	$1, SPSel
	MOVD	R2, RSP			// SP_EL1 = exception stack top
	MSR	R1, SP_EL0		// SP_EL0 = g0 stack top
	MSR	$0, SPSel		// EL1t: run on SP_EL0

	// ========================================
	// Step 4: Enable FPU (CPACR_EL1)
	// ========================================
	// Enable SIMD/FP: set FPEN bits [21:20] to 0b11
	MOVD	$(3 << 20), R1
	MSR	R1, CPACR_EL1
	ISB	$15

	// ========================================
	// Step 5: Install exception vectors
	// ========================================
	// Use the same exception vectors as CPU 0
	MOVD	$·ExceptionVectorTable(SB), R1
	MSR	R1, VBAR_EL1
	ISB	$15

	// ========================================
	// Step 6: Disable alignment checking
	// ========================================
	// Go runtime requires unaligned access
	MRS	SCTLR_EL1, R1
	BIC	$2, R1, R1		// Clear A bit (alignment check)
	MSR	R1, SCTLR_EL1
	ISB	$15

	// ========================================
	// Step 7: Initialize GIC CPU Interface (GICC)
	// ========================================
	// The GICC registers are banked per CPU, so CPU 0's setup does not
	// cover this one. This is the GICv2 memory-mapped interface.
	//   GICC_CTLR (0x000) = 0x01: Enable Group 0 interrupts
	//   GICC_PMR  (0x004) = 0xFF: Allow all priority levels
	//   GICC_BPR  (0x008) = 0x00: Binary point (matches CPU 0)
	MOVD	$const_GicCpuBase, R4	// R4 = GICC base (kernel VA)

	// Set priority mask to allow all interrupts (GICC_PMR)
	MOVW	$0xFF, R1
	MOVW	R1, 4(R4)		// GICC_PMR = 0xFF

	// Set binary point (GICC_BPR)
	MOVW	$0, R1
	MOVW	R1, 8(R4)		// GICC_BPR = 0

	// Enable CPU interface for Group 0 (GICC_CTLR)
	MOVW	$1, R1
	MOVW	R1, (R4)		// GICC_CTLR = 0x01

	// Make sure the GICC writes have taken effect
	DSB	$15
	ISB	$15

	// ========================================
	// Step 8: Mark CPU as online
	// ========================================
	ADD	$PerCPU_Online, R20, R3	// R3 = address of Online field
	MOVD	$1, R1
	STLRW	R1, (R3)		// Store with release semantics to Online field

	// ========================================
	// Step 9: Park
	// ========================================
	// Interrupts stay masked (see the header for what unmasking needs).
	// WFI still returns when an interrupt becomes pending for this CPU, so
	// it has to be a loop.
secondary_park:
	WFI
	B	secondary_park

// ============================================================================
// getSecondaryCPUEntryAddr returns the address of secondaryCPUEntry.
// This is the link (virtual) address. PSCI CPU_ON needs a physical one, which
// is one of the things the missing trampoline has to supply.
// ============================================================================
// func getSecondaryCPUEntryAddr() uintptr
TEXT ·getSecondaryCPUEntryAddr(SB), NOSPLIT|NOFRAME, $0-8
	MOVD	$·secondaryCPUEntry(SB), R0
	MOVD	R0, ret+0(FP)
	RET
