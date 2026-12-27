package main

import (
	toml "github.com/pelletier/go-toml/v2"
	"mazzy/kmazarin/console"
	"mazzy/kmazarin/device"
	"mazzy/kmazarin/device/virtio/block"
	"mazzy/kmazarin/device/virtio/gpu"
	"mazzy/kmazarin/device/virtio/input"
	"mazzy/kmazarin/device/virtio/net"
	"mazzy/kmazarin/device/virtio/rng"
	"mazzy/kmazarin/kirq"
	"mazzy/kmazarin/klog"
	"mazzy/kmazarin/kmem"
	"mazzy/kmazarin/ksyscall"
	"mazzy/kmazarin/ktime"
	"mazzy/kmazarin/ktimer"
	"mazzy/kmazarin/serial"
	"mazzy/kmazarin/uart"
	"mazzy/shared/constants"
	"mazzy/shared/hid"
	_ "os" // Keep to maintain BSS size
	"runtime"
	"runtime/debug"
	"sync"
	"sync/atomic"
	"unsafe"
)

// SyscallDispatch is defined in abi_stubs_<arch>.s as an ABI0 entry point
// that tail-calls syscallDispatchInternal. This is the actual implementation.
//
// Called from exception handler - nosplit required because SP may be on a foreign
// stack (e.g., clone child stack) where Go's stack check would fail.
//
//go:nosplit
//go:noinline
func syscallDispatchInternal(syscallNum, arg0, arg1, arg2, arg3, arg4, arg5 uint64) int64 {
	t := GetCurrentThread()
	if t == nil {
		return ksyscall.DispatchSyscall(syscallNum, arg0, arg1, arg2, arg3, arg4, arg5)
	}
	// The kernel's own code makes system calls too, also while it handles one
	// of a program on the same thread. Restore the flag for that one.
	saved := t.SyscallFromKernel
	t.SyscallFromKernel = inKernelText(t.SyscallELR)
	ret := ksyscall.DispatchSyscall(syscallNum, arg0, arg1, arg2, arg3, arg4, arg5)
	t.SyscallFromKernel = saved
	return ret
}

// callerIsKernel says whether the system call in progress came from kernel
// code. kmem uses it through a linkname. A thread of the kernel (PID 0) runs
// nothing else, and may come here without a system call instruction
// (ksyscall.DispatchFromOverlay). With no thread yet, only the kernel runs.
//
//go:nosplit
func callerIsKernel() bool {
	t := GetCurrentThread()
	return t == nil || t.PID == 0 || t.SyscallFromKernel
}

// IRQDispatch is defined in abi_stubs_<arch>.s as an ABI0 entry point
// that tail-calls irqDispatchInternal. This is the actual implementation.
//
// No assembly calls IRQDispatch.
//
//go:nosplit
//go:noinline
func irqDispatchInternal(irqNum uint64, framePtr uintptr, elr, spEl0 uint64) (newELR, newSP, newLR uint64, doPreempt bool) {
	info := kirq.DispatchIRQ(irqNum, framePtr, elr, spEl0)
	return info.NewELR, info.NewSP, info.NewLR, info.DoPreempt
}

// timerIRQHandlerInternal is reached through the TimerIRQHandler stub, which only
// x86_64 assembly calls. ARM64 uses kirq.TimerIRQHandlerAsm.
//
//go:nosplit
//go:noinline
func timerIRQHandlerInternal(irqNum uint64, framePtr uintptr, elr, spEl0 uint64) (newELR, newSP, newLR uint64, doPreempt bool) {
	info := kirq.TimerIRQHandlerCanPreempt(irqNum, framePtr, elr, spEl0)

	// AMD64: Check if the current thread's preemption deadline has expired.
	// On ARM64, TimerIRQHandlerAsm is called directly from the exception
	// handler and sets NeedsThreadPreempt. AMD64 has no such handler, so we
	// check the deadline here instead.
	t := GetCurrentThread()
	if t != nil {
		currentTick := kirq.ReadCounterValue()
		if currentTick >= t.ThreadPreemptDeadline {
			atomic.StoreUint32(&kirq.NeedsThreadPreempt, 1)
		}
	}

	return info.NewELR, info.NewSP, info.NewLR, info.DoPreempt
}

// dumpInstructionPageFaultInternal is the Go wrapper for DumpInstructionPageFaultAsm.
// No assembly calls it, and kmem.DumpInstructionPageFault is a no-op on both
// architectures.
//
//go:nosplit
//go:noinline
func dumpInstructionPageFaultInternal(faultAddr uint64) {
	kmem.DumpInstructionPageFault(uintptr(faultAddr))
}

// HandlePageFaultAsm is defined in abi_stubs_<arch>.s as an ABI0 entry point
// that tail-calls handlePageFaultInternal. This is the actual implementation.
// Returns 1 if the fault was handled successfully, 0 otherwise.
//
//go:nosplit
func handlePageFaultInternal(faultAddr uint64) uint64 {
	if kmem.HandlePageFault(uintptr(faultAddr)) {
		return 1
	}
	return 0
}

// HandleUserPageFaultAsm is defined in abi_stubs_<arch>.s as an ABI0 entry point
// that tail-calls handleUserPageFaultInternal. This handles page faults from EL0.
// isPermFault is 1 if the exception was a permission fault, 0 for translation/access.
// Returns 1 if the fault was handled successfully, 0 otherwise.
//
//go:nosplit
//go:noinline
func handleUserPageFaultInternal(faultAddr, isPermFault uint64) uint64 {
	if kmem.HandleUserPageFault(uintptr(faultAddr), isPermFault) {
		return 1
	}
	return 0
}

// init runs before main - called after Go runtime is fully initialized
// Initializes threads, early devices and timer state. Interrupts stay masked.
func init() {
	// NOTE: Runtime config is already initialized in runtime_config.go:init()
	// which runs at package load time, before the Go runtime initializes.

	// NOTE: Syscall table is initialized at package level, before runtime init

	// The result is unused; simpleMain calls this again for SetVBAR.
	vectorAddr := GetExceptionVectorBase()
	_ = vectorAddr

	// Initialize thread table - M0 is thread 0
	// MUST happen before any clone syscalls!
	InitThreads()

	// Wire on-demand [status] dump trigger so .maz programs can call
	// sys.DumpKernelStatus() when they observe interesting events.
	ksyscall.EpochStatusDumpFn = RequestEpochStatusDump

	// Wire the ring-full park + handler-context drop counter reads for
	// xfertest's console-backpressure stage (MAZ-193).
	ksyscall.RingPushParkCountFn = GetKernelRingPushParkCount
	ksyscall.HandlerCtxDropsFn = GetSoftIRQHandlerCtxDrops

	// Early console, thread table and driver registration
	EarlyInit()

	// Initialize timer hardware and IRQ handlers.
	// Timer frequency and tick thresholds are set later by initTimerFrequency()
	// in simpleMain, before EnableTimerIRQ().
	kirq.InitTimer()
	kirq.RegisterHandlers()
	kirq.InitPreemption()

	// Initialize signal delivery infrastructure (sigreturn trampoline address)
	InitSignals()

	// Start the status-dump and page-audit goroutines
	StartBottomHalfProcessors()

	// IRQs stay masked until simpleMain has set up the interrupt controller.
}

// safeDTBVirtAddr holds the VA of a copy of the FDT, made before the large
// physical allocations (the framebuffer) and used for device discovery.
var safeDTBVirtAddr uintptr

// copyFDTToSafeLocation copies the Device Tree Blob to a buddy-allocated
// buffer so it survives large physical memory allocations like the framebuffer.
func copyFDTToSafeLocation() {
	dtbPhysAddr := GetDtbPhysAddr()
	if dtbPhysAddr == 0 {
		return
	}

	dtbVA := dtbVirtAddr(dtbPhysAddr)

	// Read big-endian FDT header: magic (4 bytes) + totalsize (4 bytes)
	hdr := (*[8]byte)(unsafe.Pointer(dtbVA))
	magic := uint32(hdr[0])<<24 | uint32(hdr[1])<<16 | uint32(hdr[2])<<8 | uint32(hdr[3])
	if magic != 0xd00dfeed {
		klog.Fatalf("DTB BAD MAGIC\n", "[DTB] Bad magic at VA 0x%X: 0x%X\n", dtbVA, magic)
		return
	}

	totalSize := uint32(hdr[4])<<24 | uint32(hdr[5])<<16 | uint32(hdr[6])<<8 | uint32(hdr[7])
	if totalSize == 0 || totalSize > 1<<20 {
		klog.Fatalf("DTB BAD SIZE\n", "[DTB] Invalid size: %d\n", totalSize)
		return
	}

	buf := kmem.AllocBuffer(uint64(totalSize))
	if buf == nil {
		klog.Fatalf("DTB ALLOC FAIL\n", "[DTB] Failed to alloc %d bytes\n", totalSize)
		return
	}

	// Copy the FDT data
	src := unsafe.Slice((*byte)(unsafe.Pointer(dtbVA)), int(totalSize))
	copy(buf.Bytes(), src)

	safeDTBVirtAddr = buf.VA
}

// testRuntimeReadiness makes a few allocations and runtime calls to check that
// the Go runtime works.
// Returns true if all tests pass, false otherwise
func testRuntimeReadiness() bool {
	// Test 1: Memory allocation with make()
	s := make([]byte, 16)
	if len(s) != 16 {
		return false
	}
	s[0] = 42
	if s[0] != 42 {
		return false
	}

	// Test 2: Memory allocation with new()
	p := new(int)
	if p == nil {
		return false
	}
	*p = 123
	if *p != 123 {
		return false
	}

	// Test 3: GOMAXPROCS (scheduler P structs)
	n := runtime.GOMAXPROCS(0)
	if n == 0 {
		return false
	}

	// Test 4: Goroutine count
	ng := runtime.NumGoroutine()
	if ng == 0 {
		return false
	}

	// Test 5: Mutex operations
	var mu sync.Mutex
	mu.Lock()
	mu.Unlock()

	// Test 6: String operations (uses runtime)
	str1 := "Hello"
	str2 := "World"
	str3 := str1 + " " + str2
	if len(str3) != 11 {
		return false
	}

	// Test 7: Thread structure allocation
	thread := new(Thread)
	if thread == nil {
		return false
	}
	thread.State = ThreadReady
	thread.TID = 999
	thread.Context.SetReturnValue(0xDEADBEEF)
	if thread.State != ThreadReady || thread.TID != 999 || thread.Context.GetReturnValue() != 0xDEADBEEF {
		return false
	}

	// Test 8: Slice of Threads allocation
	threadSlice := make([]Thread, 4)
	if len(threadSlice) != 4 {
		return false
	}
	for i := 0; i < 4; i++ {
		threadSlice[i].TID = ThreadId(100 + i)
	}
	for i := 0; i < 4; i++ {
		if threadSlice[i].TID != ThreadId(100+i) {
			return false
		}
	}

	return true
}

// DisableTimerIRQ disables BOTH the timer hardware and its IRQ at the interrupt controller.
// This is necessary because disabling just the IRQ masks delivery but doesn't
// stop the timer from generating interrupt requests.
func DisableTimerIRQ() {
	ktimer.Disable()
	disableTimerAtController()
}

// EnableTimerIRQ enables the timer IRQ.
// On ARM64, the timer
// also needs to be enabled at the GIC. On x86_64, the LAPIC timer
// is local and doesn't need the IOAPIC.
func EnableTimerIRQ() {
	// CRITICAL: Rearm timer BEFORE enabling the IRQ at the controller.
	// On ARM64, IRQ 27 is edge-triggered. If the timer line is already
	// asserted (ISTATUS=1 from a previous expiration) when we enable
	// the controller, there's no rising edge and the interrupt never fires.
	// Rearming first clears the pending state, then after the enable,
	// the next expiration creates a proper edge.
	ktimer.Rearm(kirq.TimerRearmTicks)
	enableTimerAtController()
}

// discoverDevices initializes the devices named in the DTB, starts kernel time
// from the clock and wires the device interrupts. EarlyInit registered the
// drivers.
func discoverDevices() {
	// Use safe FDT copy if available (protects against framebuffer overwrite),
	// otherwise fall back to the original location.
	var dtbAddr uintptr
	if safeDTBVirtAddr != 0 {
		dtbAddr = safeDTBVirtAddr
	} else {
		dtbPhysAddr := GetDtbPhysAddr()
		if dtbPhysAddr == 0 {
			return
		}
		dtbAddr = dtbVirtAddr(dtbPhysAddr)
	}
	// Parse DTB and discover devices
	err := device.InitFromDTB(dtbAddr)
	if err != nil {
		klog.Fatalf("DTB PARSE FAIL\n", "[Devices] DTB parse error: %v\n", err)
		return
	}

	// Initialize kernel time subsystem (reads RTC once, caches for tick-based derivation).
	// On platforms without an RTC, falls back to uptime mode (base=0).
	ktime.Init()

	// Wire up interrupts now that interrupt controller is discovered
	if err := device.WireInterrupts(); err != nil {
		klog.Fatalf("WIRE IRQ FAIL\n", "[Devices] ERROR wiring interrupts: %v\n", err)
	} else {
		// Set up UART soft IRQ hook for userspace serial RX, and
		// register the interrupt-driven TX path (QueueByte → txBuf → top-half drain).
		if bs, ok := device.GetByteStream(); ok {
			if pl011, ok := bs.(*uart.PL011); ok {
				SetupUartSoftIRQ(pl011.IRQ())
				serial.SetQueueByteFunc(pl011.WriteByte)
				serial.SetQueueByteTryFunc(pl011.WriteByteTry)
				serial.SetTxKickFunc(pl011.TxKick)
				StoreUartTxDriver(pl011)
			}
		}
		// AMD64: register COM1 as UART if no DTB-based UART was found.
		if uartIRQNum == 0 {
			initCOM1Uart()
		}
	}
}

// initTimerFrequency discovers the platform timer frequency and sets
// kirq.SystemTimerFrequency, then computes the kernel tick count
// (kirq.TimerRearmTicks from TickIntervalMs) and thread preemption
// quantum (kirq.ThreadPreemptTicks from PreemptIntervalMs).
//
// The frequency comes from ktimer, which ktimer.Init() sets during early boot
// (CNTFRQ_EL0 on ARM64, PIT calibration on x86_64).
//
// Called from simpleMain() after DTB processing, before EnableTimerIRQ().
func initTimerFrequency() {
	kirq.SystemTimerFrequency = uint64(ktimer.Frequency())

	if kirq.SystemTimerFrequency == 0 {
		kirq.SystemTimerFrequency = 62500000 // Fallback for QEMU virt
	}

	// Update the runtime's nanotime1 conversion factor from the actual frequency.
	// nsPerTickX256 = 256_000_000_000 / freq gives a fixed-point ×256 multiplier
	// that assembly uses: ns = (ticks × nsPerTickX256) >> 8.
	nsPerTickX256 = 256_000_000_000 / kirq.SystemTimerFrequency

	// Compute tick counts from frequency and default policy values.
	// These may be reconfigured later by TOML boot config (InitPreemptConfig).
	kirq.InitPreemptConfig(0, 0, 0)

}

// initVirtIOGPU initializes the VirtIO GPU device for display output
func initVirtIOGPU() {
	if !gpu.Init() {
		return
	}

	// Boot splash (MAZ-178): diplomat loads /EFI/Linux/bootimg.bin into
	// UEFI-allocated pages and passes it via AT_BOOT_IMAGE_PHYS/SIZE; both
	// are zero when the ESP carries no image. Read through the TTBR1 linear
	// map (phys + KernelVAOffset) like every other physical-memory consumer
	// (DTB, framebuffer) — NOT via the raw PA, which only resolves while
	// diplomat's residual TTBR0 identity map survives (an ordering accident,
	// not a contract). The pages are UEFI EfiLoaderData outside the kernel's
	// frame pools by construction; they are deliberately never reclaimed
	// (bounded one-time ~1.5 MB — reclaiming would require the pools to
	// absorb UEFI ranges, out of scope).
	fc := getFullConfig()
	if fc.BootImagePhysAddr != 0 && fc.BootImageSize != 0 {
		imageVA := uintptr(fc.BootImagePhysAddr) + constants.KernelVAOffset
		if gpu.RenderBootImage(imageVA, fc.BootImageSize) {
			gpu.UpdateDisplay(0, 0, gpu.GetWidth(), gpu.GetHeight())
			klog.Logf("[VirtIO GPU] boot splash rendered (%d bytes @ %#x)\n",
				fc.BootImageSize, fc.BootImagePhysAddr)
		} else {
			klog.Errf("[VirtIO GPU] boot splash render failed (size=%d @ %#x)\n",
				fc.BootImageSize, fc.BootImagePhysAddr)
		}
	}
}

// initVirtIOInputDevices discovers VirtIO input devices and wires their
// PCI INTx interrupts into the interrupt controller so keypresses generate IRQs.
func initVirtIOInputDevices() {
	input.InitVirtIOInput()

	// Wire each input device's INTx IRQ into the interrupt controller
	devices := input.AllDevices()
	if len(devices) == 0 {
		return
	}

	for _, dev := range devices {
		if dev == nil {
			continue
		}
		irqNum := dev.IRQNum
		if irqNum == 0 {
			continue
		}

		// Wire hardware interrupt controller for real IRQs.
		// ARM64 uses PCI INTx (GIC SPIs 35-38). AMD64 uses MSI-X, which
		// writes directly to the LAPIC, so enableDeviceIRQ does nothing there.
		enableDeviceIRQ(irqNum, dev.ISRBase)
	}

	// Register devices with the nosplit top-half handler so it can read
	// events directly from the DMA-mapped used ring without Go allocation.
	for _, dev := range devices {
		if dev == nil {
			continue
		}
		// devType: 0=keyboard, 1=mouse, 2=tablet
		devType := 0
		if dev.DevType == hid.DeviceTypeMouse {
			devType = 1
		} else if dev.DevType == hid.DeviceTypeTablet {
			devType = 2
		}
		vq := &dev.EventQueue
		usedVA := uintptr(unsafe.Pointer(vq.Used))
		evtBufVA := uintptr(unsafe.Pointer(&dev.EventBuffers[0]))
		availVA := uintptr(unsafe.Pointer(vq.Available))
		descVA := uintptr(vq.DescTable)
		notifyAddr := dev.NotifyBase +
			uintptr(dev.EventQueueNotifyOff)*uintptr(dev.NotifyConfig.NotifyOffMultiplier)
		evtBufPA := dev.EventBuffersPA
		initAvailIdx := vq.Available.Idx
		SetTopHalfDev(dev.IRQNum, usedVA, evtBufVA, availVA, descVA,
			notifyAddr, evtBufPA, dev.ISRBase, vq.QueueSize, initAvailIdx, devType)
	}

}

// kernelBootTick is the hardware counter value when kmazarin's main() starts.
// Used to compute true kernel uptime (excluding UEFI boot).
var kernelBootTick uint64

func simpleMain() {
	// INVARIANT (MAZ-136): kernel main MUST NEVER GOPARK. The exception-
	// dispatch design borrows the g0/m0 identity for every vector-129
	// handler, which is only safe while m0 holds a P — and that holds
	// precisely because kernel main runs on m0 forever (KernelIdleLoop
	// never goparks; workers run ON m0 via async preemption so the P
	// never leaves). One gopark migrates kernel main off m0 and m0 sits
	// parked WITHOUT a P from then on; the first allocating user-syscall
	// handler nil-derefs in mallocgc. Full story + the LockOSThread
	// non-fix: the canary comment in netpoll_init.go.

	kernelBootTick = kirq.ReadCounterValue()

	// Test runtime readiness FIRST
	if testRuntimeReadiness() {
		// NOTE: GOGC is NOT set here — kernel uses Go default (100%).
		// Userspace programs also get GOGC=100 via their envp in launch.go.
		// diplomat passes GOMEMLIMIT from kernel_mem_limit (default 24MiB);
		// this raises the limit.
		debug.SetMemoryLimit(64 * 1024 * 1024) // 64MB soft heap cap
	} else {
		klog.Fatalf("RT NOT READY\n", "[Main] Runtime not ready\n")
	}

	// Copy FDT to a safe location BEFORE GPU init allocates the framebuffer.
	copyFDTToSafeLocation()

	// Parse the embedded kernel config early so the framebuffer size cap
	// (framebuffer_max_mb, the single source of truth) is applied before the GPU
	// allocates its framebuffer below. The config is reused for the rest of boot.
	kernelCfg := parseKernelConfig()
	// framebuffer_max_mb is operator-supplied; reject a value that is negative or
	// large enough that *1MiB would wrap the uint32 cap, rather than silently
	// installing a bogus (tiny) cap.
	if mb := kernelCfg.FramebufferMaxMB; mb < 0 || mb > constants.MaxFramebufferMB {
		klog.Fatalf("BAD FB CAP\n",
			"[boot] framebuffer_max_mb out of range: %d (0 = default, max %d)\n",
			mb, constants.MaxFramebufferMB)
	}
	gpu.SetFramebufferMaxBytes(uint32(kernelCfg.FramebufferMaxMB) * 1024 * 1024)

	// Initialize VirtIO GPU. It polls, so it needs no IRQs.
	initVirtIOGPU()

	// Install kmazarin's exception vectors. On ARM64 diplomat already pointed
	// VBAR_EL1 at this table as it jumped here; on x86_64 the IDT is diplomat's
	// until this call. It must precede anything that might enable interrupts.
	vectorAddr := GetExceptionVectorBase()
	SetVBAR(vectorAddr)

	// Mark syscall handlers as operational. This enables the runtime overlays
	// (usleep, futex) to issue real SVCs for proper blocking instead of spin+yield.
	SetSyscallReady()

	// Configure SYSCALL MSRs for userspace (x86_64 only; no-op on ARM64)
	SetupSyscallMSRs()

	discoverDevices()

	// Discover platform timer frequency and compute tick thresholds.
	// Uses the frequency from ktimer.Init().
	// Must be called before EnableTimerIRQ().
	initTimerFrequency()

	// Cache interrupt controller pointer for per-arch IRQ enable/disable
	initInterruptController()

	// Initialize VirtIO Input devices (keyboard, mouse).
	initVirtIOInputDevices()

	// Initialize VirtIO block device. Init() configures MSI-X for it.
	blockReady := block.Init()
	if !blockReady {
		klog.Errf("[Main] VirtIO Block init failed (no device found?)\n")
	} else {
		klog.Logf("[Main] VirtIO Block init OK, IRQ=%d\n", uint64(block.GetIRQNum()))
	}

	// Initialize VirtIO network device: PCI discovery + handshake (MAZ-19),
	// MSI-X config (MAZ-26). net.elf owns the buffers and arms RX (MAZ-28).
	// IRQs are enabled below alongside the block wire-up.
	if !net.Init() {
		klog.Errf("[Main] VirtIO Net init failed (no device found?)\n")
	} else {
		klog.Logf("[Main] VirtIO Net init OK\n")
	}

	// Initialize VirtIO RNG device (entropy source).
	// Uses polling (no IRQ) — RNG requests are infrequent.
	if !rng.Init() {
		klog.Errf("[Main] VirtIO RNG init failed (no device found?)\n")
	}

	// Wire up block device IRQ: register with top-half dispatcher and
	// enable at the interrupt controller so interrupts reach the CPU.
	if irq := block.GetIRQNum(); blockReady && irq != 0 {
		SetBlockIRQ(irq, block.GetISRBase(), block.GetEnginePtr(), block.GetSidecarFreeBitsPtr())
		enableMSIXDeviceIRQ(irq)
	}

	// Wire up net device IRQ (MAZ-28). The top half drains RX itself, so
	// SetNetIRQ also takes the ISR base, the engines and the device.
	if irq := net.GetIRQNum(); irq != 0 {
		SetNetIRQ(irq, net.GetISRBase(), net.GetRxEnginePtr(), net.GetTxEnginePtr(), net.GetDevicePtr())
		enableMSIXDeviceIRQ(irq)
		klog.Logf("[Main] VirtIO Net IRQ wired: IRQ=%d\n", uint64(irq))
	}

	// CRITICAL: Enable IRQs at CPU AFTER GIC is initialized
	// This unmasks IRQs at the CPU (clears DAIF.I bit)
	EnableIRQs()
	// Fix clone threads created during Go runtime init — on x86_64 they have
	// IF=0 in their saved RFLAGS because they were cloned before EnableIRQs().
	// Without this, those threads run without timer interrupts when scheduled, causing
	// the system to freeze if they pick up a non-blocking goroutine.
	FixCloneThreadIFFlags()
	EnableTimerIRQ()

	unmapCardinal()
	DisableTimerIRQ()

	// kernelCfg was parsed earlier (before initVirtIOGPU) so the framebuffer cap
	// is known before the GPU allocates; reuse it here.

	// Initialize constraint system and publish kernel attributes before
	// launching shepherds, so they can discover kernel attrs at startup.
	if kmem.InitConstraintPages() && ksyscall.InitKernelAttrManager() {
		ksyscall.PublishKernelAttributes()
		ksyscall.PublishSystemAttributes(GetTotalRAMSize()>>20, GetCPUCount(), GetKernelBudgetMB())
		ksyscall.PublishBootConfigAttributes(kernelCfg.Timezone, kernelCfg.GoMemLimitMB, kernelCfg.GCPercentage)
	}

	if kernelCfg.Timezone != "" {
		ksyscall.SetBootTimezone(kernelCfg.Timezone)
	}
	ksyscall.SetSuppressSerialStdioCopy(kernelCfg.SuppressSerialStdioCopy)
	if kernelCfg.GCPercentage > 0 {
		ksyscall.SetShepherdGCPercentage(kernelCfg.GCPercentage)
	}
	if kernelCfg.GoMemLimitMB > 0 {
		ksyscall.SetShepherdMemLimitMB(kernelCfg.GoMemLimitMB)
	}

	runMadviseSelfTest()
	runKernelTLSSelfTest()

	// MAZ-135 context-marshal value-flow self-test, gated by config
	// (ctx_marshal_test). Drives the real savers with synthetic inputs on a
	// scratch thread and asserts every ThreadContext field is populated. Self-masks
	// IRQs around the global swaps; only thread 0 runs here.
	if kernelCfg.CtxMarshalTest {
		runContextMarshalSelfTest()
	}

	// MAZ-108 kmem teardown leak-soak self-test. Gated by config; OFF by
	// default. Runs before launchEmbeddedFS, so no shepherd threads exist yet
	// — but CPU IRQs were already enabled earlier in simpleMain (only the
	// timer IRQ is currently masked), so a live device IRQ's bottom-half could
	// allocate/free a frame mid-measurement and skew the free-frame delta.
	// Mask IRQs around the self-test so the measurement window is quiescent by
	// construction. Only thread 0 runs here, so the brief IRQ-off window during
	// this diagnostic is safe.
	if kernelCfg.KmemLeakTest {
		savedDAIF := SaveAndDisableIRQs()
		runKmemLeakSelfTest()
		RestoreIRQs(savedDAIF)
	}

	// MAZ-112 clone_exec startup-state race self-test. Gated by config; OFF
	// by default. Same quiescent-window rationale as the kmem leak test above:
	// run IRQ-off before launchEmbeddedFS while only thread 0 exists, so the
	// synthetic child is created and reaped without the scheduler ever running
	// it.
	if kernelCfg.CloneExecRaceTest {
		savedDAIF := SaveAndDisableIRQs()
		runCloneExecRaceSelfTest()
		RestoreIRQs(savedDAIF)
	}

	// Reconfigure timer policy from kernel config.
	// Must happen before EnableTimerIRQ so the first tick uses correct values.
	// Policy arrives in wall-clock units (ms/Hz); tick counts are derived
	// inside InitPreemptConfig (MAZ-172).
	if kernelCfg.KernelTickRate > 0 || kernelCfg.PreemptIntervalMs > 0 || kernelCfg.TimeUpdateHz > 0 {
		kirq.InitPreemptConfig(kernelCfg.KernelTickRate, kernelCfg.PreemptIntervalMs, kernelCfg.TimeUpdateHz)
	}
	klog.Logf("[timing] tick=%dHz quantum=%dms (%d ticks) time-update=%dHz\n",
		kirq.KernelTickRate, kirq.PreemptAfterTicks*kirq.TickIntervalMs,
		kirq.PreemptAfterTicks, kirq.TimeUpdateHz)

	// Re-enable IRQs and timer for ongoing scheduling
	EnableIRQs()
	EnableTimerIRQ()

	// Secondary CPUs: see smpBringUpEnabled in smp.go.
	if smpBringUpEnabled {
		StartSecondaryCPUs()
	}

	// Start program clock for tick accounting (baseline for ResetTickAccounting).
	// Disable IRQs briefly so no timer preemption during reset.
	savedDAIF := SaveAndDisableIRQs()
	startingTicksProgram = kirq.ReadCounterValue()
	ResetTickAccounting(startingTicksProgram)
	RestoreIRQs(savedDAIF)

	// Apply kernel memory budget from config (overrides diplomat auxv value).
	if kernelCfg.KernelBudgetMB > 0 {
		kmem.SetKernelBudgetMB(kernelCfg.KernelBudgetMB)
	}

	// Silence the kernel runtime's own serial writes (runtime.suppressSerial)
	// under the same setting that stops the userspace stdio copy.
	if kernelCfg.SuppressSerialStdioCopy {
		atomic.StoreUint32(&suppressSerial, 1)
	}

	// Suppress kernel console output (KPrintf, etc.) if configured.
	if kernelCfg.SuppressKernelSerial {
		console.SetSuppressed(true)
	}

	// Initialize kernel worker goroutines. Must be done
	// before KernelIdleLoop since the workers need normal goroutine stacks.
	initKernelWorkers()

	// Start the kernel time-attribute updates, made from the timer top half.
	ksyscall.StartKernelAttrUpdaters()
	SetupTopHalfTimeUpdate()

	// Initialize the KERNEL runtime's netpoll now rather than at the first
	// kernel timer-heap insertion, so a broken kernel epoll path fails at boot
	// every time (MAZ-136). netpoll_init.go says why it is a direct call: kernel
	// main must never gopark. Keep it before launchEmbeddedFS, so the canary
	// passes before any shepherd runs.
	kernelNetpollEagerInit()

	// Launch the embedded fs shepherd from memory — no disk I/O needed.
	// fs reads /startup.toml from disk and launches all [[shepherd]]
	// entries. Must stay after kernelNetpollEagerInit().
	launchEmbeddedFS()

	// Enter the kernel idle loop. Thread 0 (m0/g0) stays alive as a normal
	// scheduled thread. Shepherd threads are already running. The timer IRQ
	// preempts thread 0 and context-switches to shepherd threads naturally.
	//
	// This preserves thread 0 for the Go runtime — m0 continues to exist
	// and can run goroutines (sysmon, GC, etc.) when scheduled back.
	KernelIdleLoop()

	// Should never reach here
	klog.Fatalf("IDLE RETURNED\n", "[Main] ERROR: KernelIdleLoop returned!\n")
}

func main() {
	simpleMain()
}

// parseKernelConfig parses the embedded kernel.toml (compiled into the binary).
// A parse error is logged, and what was decoded is returned.
func parseKernelConfig() constants.KernelConfig {
	var cfg constants.KernelConfig
	err := toml.Unmarshal(EmbeddedKernelConfig, &cfg)
	if err != nil {
		klog.Errf("[boot] kernel.toml parse error: %v\n", err)
		return cfg
	}
	return cfg
}

// launchEmbeddedFS launches the fs shepherd from the go:embed'd ELF data.
// This eliminates the circular bootstrap dependency — fs no longer needs to
// be loaded from the filesystem it implements.
func launchEmbeddedFS() {
	result := ksyscall.LaunchFromMemory(EmbeddedFSElf, "fs")
	if result == 0 {
		kmem.FinalUserspaceSync()
	} else {
		klog.Fatalf("FS LAUNCH FAIL\n", "[boot] embedded fs launch FAILED (error %d)\n", result)
	}
}
