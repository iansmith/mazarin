package main

import (
	"mazzy/kmazarin/ds"
	"mazzy/kmazarin/kmem"
	"sync/atomic"
	"unsafe"
)

// ============================================================================
// Per-CPU Data Structures for SMP Safety
// ============================================================================
//
// In an SMP (Symmetric Multi-Processing) environment, each CPU core needs
// its own copy of certain variables to prevent race conditions. This file
// provides the infrastructure for per-CPU data access.
//
// The per-CPU data is indexed by a logical CPU ID obtained from
// platform-specific assembly (getCPUIDAsm).
//
// Access Pattern:
//   cpu := GetPerCPU()
//   t := cpu.CurrentThread()
//   cpu.SetCurrentThread(newThread)

// MaxCPUs is the maximum number of CPU cores supported.
const MaxCPUs = 16

// Stack sizes for each CPU
const (
	PerCPUG0StackSize        = 0x10000 // 64KB g0 stack (SP_EL0)
	PerCPUExceptionStackSize = 0x20000 // 128KB exception stack (SP_EL1)
)

// PerCPU contains per-CPU data that must not be shared across cores.
// Each field is isolated per-core to prevent SMP race conditions.
type PerCPU struct {
	// currentThread is the thread currently executing on this CPU.
	// Uses unsafe.Pointer to avoid GC write barriers in exception context.
	// Access via CurrentThread()/SetCurrentThread() methods.
	currentThread unsafe.Pointer

	// topHalfIRQNum is set by the assembly IRQ handler before calling
	// NonTimerIRQTopHalf. Each CPU needs its own copy because IRQs can
	// fire simultaneously on different cores.
	TopHalfIRQNum uint64

	// _reservedAsyncPreempt is padding (was NeedsAsyncPreempt).
	// Kept to preserve struct layout for assembly hardcoded offsets.
	// NeedsThreadPreempt is at offset 20, LocalTickCounter at 24.
	_reservedAsyncPreempt uint32

	// needsThreadPreempt is set when a thread has exceeded its time slice.
	// Each CPU needs its own flag.
	NeedsThreadPreempt uint32

	// localTickCounter is the tick count for this CPU's timer.
	// Useful for per-CPU timing and statistics.
	LocalTickCounter uint64

	// ============================================================================
	// Per-CPU Stack Allocation for SMP
	// ============================================================================
	// Each secondary CPU needs its own stacks. CPU 0 uses the existing
	// kernel stacks mapped during boot.

	// G0StackTop is the top of the g0 stack for this CPU (SP_EL0).
	// For CPU 0, this is the kernel g0 stack from constants.
	// For CPUs 1-N, this is dynamically allocated.
	G0StackTop uint64

	// G0StackBottom is the bottom of the g0 stack for this CPU.
	G0StackBottom uint64

	// ExceptionStackTop is the top of the exception stack (SP_EL1).
	// For CPU 0, this is the kernel exception stack from constants.
	// For CPUs 1-N, this is dynamically allocated.
	ExceptionStackTop uint64

	// ExceptionStackBottom is the bottom of the exception stack.
	ExceptionStackBottom uint64

	// Online indicates whether this CPU is online and running.
	// Set to 1 when the CPU finishes its initialization sequence.
	Online uint32

	// SVCDepth tracks whether this CPU is inside an SVC handler.
	// 0 = running normal code (safe to preempt), 1 = inside SVC handler (NOT safe).
	// Set to 1 at SVC entry in assembly, cleared to 0 at SVC exit (sync_return).
	// Read by timer ISR to decide whether kernel threads can be preempted.
	// Per-CPU for SMP: each CPU has its own exception stack and SVC state.
	SVCDepth uint32

	// LocalReadyQueue is this CPU's ready queue for per-CPU scheduling.
	// Protected by LocalLock (finer-grained than schedulerLock).
	LocalReadyQueue ds.StaticQueue[ThreadId]

	// LocalLock protects LocalReadyQueue only.
	// Lock ordering: schedulerLock → LocalLock (never reverse)
	LocalLock ds.Spinlock
}

// perCPUData is the array of per-CPU data structures.
// Indexed by logical CPU ID from getCPUIDAsm().
var perCPUData [MaxCPUs]PerCPU

// svcDepth tracks whether the CPU is inside an SVC handler.
// 0 = running normal code (safe to preempt), 1 = inside SVC handler (NOT safe).
// Accessed directly from assembly as ·svcDepth(SB).
// For SMP: move to PerCPU struct and access via per-CPU pointer.
var svcDepth uint32

// perCPUInitialized tracks whether InitPerCPU has been called.
var perCPUInitialized bool = false

// Per-CPU ready queue backing storage (statically allocated)
// Each CPU has its own queue with capacity for 64 threads.
const perCPUQueueCapacity = 64

var perCPUReadyQueueData [MaxCPUs][perCPUQueueCapacity]ThreadId
var perCPUReadyQueueInUse [MaxCPUs][perCPUQueueCapacity]bool

// getCPUIDAsm returns the CPU ID directly from assembly (fast path).
func getCPUIDAsm() uint64

// getPerCPUPtrAsm returns pointer to current CPU's PerCPU struct (fast path).
func getPerCPUPtrAsm() uintptr

// InitPerCPU initializes the per-CPU data structures.
// Must be called early in kernel boot, before any per-CPU access.
//
//go:nosplit
func InitPerCPU() {
	// MAZ-136: probe + cache the CPU's APIC ID once, so hot-path per-CPU access
	// (getCPUIDAsm / the timer IRQ handler) reads the cache instead of executing
	// CPUID — an unconditional VM-exit that stormed the nested-KVM x86 host.
	// No-op on arm64 (getCPUIDAsm reads MPIDR_EL1, which never traps).
	initCPUIDCacheArch()

	// Zero all per-CPU structures and initialize local ready queues
	for i := 0; i < MaxCPUs; i++ {
		perCPUData[i].currentThread = nil
		perCPUData[i].TopHalfIRQNum = 0
		perCPUData[i]._reservedAsyncPreempt = 0
		perCPUData[i].NeedsThreadPreempt = 0
		perCPUData[i].LocalTickCounter = 0
		perCPUData[i].G0StackTop = 0
		perCPUData[i].G0StackBottom = 0
		perCPUData[i].ExceptionStackTop = 0
		perCPUData[i].ExceptionStackBottom = 0
		perCPUData[i].Online = 0
		perCPUData[i].SVCDepth = 0

		// Initialize per-CPU ready queue with backing arrays
		perCPUData[i].LocalReadyQueue.Data = perCPUReadyQueueData[i][:]
		perCPUData[i].LocalReadyQueue.InUse = perCPUReadyQueueInUse[i][:]
		perCPUData[i].LocalReadyQueue.Clear()
	}

	// CPU 0 uses the kernel stacks from platform-specific constants (already mapped during boot)
	g0Top, g0Bottom, excTop, excBottom := platformCPU0Stacks()
	perCPUData[0].G0StackTop = g0Top
	perCPUData[0].G0StackBottom = g0Bottom
	perCPUData[0].ExceptionStackTop = excTop
	perCPUData[0].ExceptionStackBottom = excBottom
	perCPUData[0].Online = 1 // CPU 0 is already online

	perCPUInitialized = true
}

// AllocSecondaryCPUStacks gives each secondary CPU (1 to cpuCount-1) a g0
// stack and an exception stack and records them in perCPUData, which is where
// secondaryCPUEntry reads them. A CPU that already has stacks is skipped, so
// calling this twice allocates nothing the second time.
//
// Must be called after the buddy allocator is initialized, and before any
// secondary CPU is woken.
//
// Returns false if an allocation failed. CPUs handled before the failure keep
// their stacks (they are recorded, so nothing is lost); the CPU that failed
// gets neither stack.
func AllocSecondaryCPUStacks(cpuCount uint64) bool {
	if cpuCount > MaxCPUs {
		cpuCount = MaxCPUs
	}

	// Stacks are reached through the kernel's linear map (VA = PA + offset).
	kernelVAOffset := platformKernelVAOffset()

	for cpuID := uint64(1); cpuID < cpuCount; cpuID++ {
		cpu := &perCPUData[cpuID]
		if cpu.G0StackTop != 0 && cpu.ExceptionStackTop != 0 {
			continue
		}

		g0StackPA := allocStack(PerCPUG0StackSize)
		excStackPA := allocStack(PerCPUExceptionStackSize)
		if g0StackPA == 0 || excStackPA == 0 {
			freeStack(g0StackPA, PerCPUG0StackSize)
			freeStack(excStackPA, PerCPUExceptionStackSize)
			return false
		}

		cpu.G0StackBottom = uint64(g0StackPA) + kernelVAOffset
		cpu.G0StackTop = cpu.G0StackBottom + PerCPUG0StackSize
		cpu.ExceptionStackBottom = uint64(excStackPA) + kernelVAOffset
		cpu.ExceptionStackTop = cpu.ExceptionStackBottom + PerCPUExceptionStackSize
	}

	return true
}

// stackOrder returns the buddy order of the smallest block that holds size bytes.
func stackOrder(size uintptr) int {
	order := 0
	for (uintptr(kmem.PageSize) << uint(order)) < size {
		order++
	}
	return order
}

// allocStack allocates one physically contiguous, zeroed kernel stack of size
// bytes from the buddy allocator. Returns its physical address, or 0 on failure.
func allocStack(size uintptr) uintptr {
	pa := kmem.BuddyAllocTyped(stackOrder(size), kmem.PageKernelStack, 0)
	if pa == 0 {
		return 0
	}
	for off := uintptr(0); off < size; off += uintptr(kmem.PageSize) {
		kmem.ZeroFrame(pa + off)
	}
	return pa
}

// freeStack returns a stack from allocStack to the buddy allocator.
// A zero address is ignored.
func freeStack(pa, size uintptr) {
	if pa != 0 {
		kmem.BuddyFreeTyped(pa, stackOrder(size), kmem.PageKernelStack)
	}
}

// GetCPUID returns the current CPU's ID (0 to MaxCPUs-1).
// Uses the platform-specific getCPUIDAsm() to read the CPU ID register.
//
//go:nosplit
func GetCPUID() uint64 {
	return getCPUIDAsm()
}

// GetPerCPU returns a pointer to the current CPU's per-CPU data structure.
// This is the primary accessor for per-CPU data.
//
//go:nosplit
func GetPerCPU() *PerCPU {
	cpuID := GetCPUID()
	if cpuID >= MaxCPUs {
		cpuID = MaxCPUs - 1
	}
	// Modulo is a no-op after the clamp (cpuID is already < MaxCPUs), but it
	// gives the SSA prover a fact it can chain into the slice index, so no
	// runtime.panicBounds64 frame is generated on the IRQ path.
	return &perCPUData[uint(cpuID)%uint(MaxCPUs)]
}

// GetPerCPUByID returns the per-CPU data for a specific CPU ID.
// Used for cross-CPU operations (IPI, statistics, etc).
//
//go:nosplit
func GetPerCPUByID(cpuID uint64) *PerCPU {
	if cpuID >= MaxCPUs {
		cpuID = MaxCPUs - 1
	}
	return &perCPUData[uint(cpuID)%uint(MaxCPUs)]
}

// CurrentThread returns the thread currently running on this CPU.
// Uses atomic load for safe concurrent access.
//
//go:nosplit
func (p *PerCPU) CurrentThread() *Thread {
	return (*Thread)(atomic.LoadPointer(&p.currentThread))
}

// SetCurrentThread sets the thread currently running on this CPU.
//
// WB-free intentionally: called from the exception handler path (DoContextSwitch),
// which runs with x28=g0 while a kernel goroutine may be mid-wbBufFlush1 with
// P.wbBuf.next temporarily zeroed. A write barrier here would store into that
// zero pointer and fault (FAR=0). Thread objects are always reachable via
// threadList, so skipping the write barrier is GC-safe.
//
//go:nosplit
func (p *PerCPU) SetCurrentThread(t *Thread) {
	*(*uintptr)(unsafe.Pointer(&p.currentThread)) = uintptr(unsafe.Pointer(t))
}

// ============================================================================
// Compatibility Layer - Bridge between global CurrentThread and PerCPU
// ============================================================================
//
// During the migration from global CurrentThread to per-CPU, these functions
// provide backward compatibility. The global CurrentThread variable is kept
// for assembly code that hasn't been updated yet.

// GetCurrentThread returns the current thread for this CPU.
// This is the new preferred way to access CurrentThread.
//
//go:nosplit
func GetCurrentThread() *Thread {
	return GetPerCPU().CurrentThread()
}

// SetCurrentThreadGlobal updates both the per-CPU and global CurrentThread.
// Used during the migration period. Eventually, only per-CPU will be used.
//
// WB-free intentionally: same reason as SetCurrentThread — called from the
// exception handler with x28=g0 while P.wbBuf.next may be temporarily zeroed
// during wbBufFlush1. Thread reachability via threadList makes this GC-safe.
//
//go:nosplit
func SetCurrentThreadGlobal(t *Thread) {
	GetPerCPU().SetCurrentThread(t)
	*(*uintptr)(unsafe.Pointer(&CurrentThread)) = uintptr(unsafe.Pointer(t))
}

// ============================================================================
// Assembly-Accessible Per-CPU Offsets
// ============================================================================
//
// These variables hold offsets within the PerCPU struct for assembly access.
// Computed once at startup and used by exception handlers.

var (
	// PerCPUCurrentThreadOffset is the offset of currentThread within PerCPU
	PerCPUCurrentThreadOffset uintptr

	// PerCPUTopHalfIRQNumOffset is the offset of TopHalfIRQNum within PerCPU
	PerCPUTopHalfIRQNumOffset uintptr

	// PerCPUSize is the size of one PerCPU struct (for indexing)
	PerCPUSize uintptr
)

// initPerCPUOffsets computes PerCPU struct field offsets for assembly access.
// Must be called before any assembly code uses per-CPU data.
//
//go:nosplit
func initPerCPUOffsets() {
	var p PerCPU
	PerCPUCurrentThreadOffset = unsafe.Offsetof(p.currentThread)
	PerCPUTopHalfIRQNumOffset = unsafe.Offsetof(p.TopHalfIRQNum)
	PerCPUSize = unsafe.Sizeof(p)
}

// PerCPUDataBaseAddr returns the address of the perCPUData array for assembly.
// Assembly can compute per-CPU address as: base + (cpuID * PerCPUSize) + fieldOffset
//
//go:nosplit
func PerCPUDataBaseAddr() uintptr {
	return uintptr(unsafe.Pointer(&perCPUData[0]))
}
