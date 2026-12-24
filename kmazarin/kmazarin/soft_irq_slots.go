//go:build arm64 || amd64

package main

import (
	"mazzy/kmazarin/asm"
	"mazzy/kmazarin/console"
	"mazzy/kmazarin/device/virtio/input"
	"mazzy/kmazarin/klog"
	"mazzy/shared/hid"
	"sync/atomic"
	"unsafe"
)

// Debug counters for preemption tracking
var dbgPreemptSwitchCount uint64
var dbgPreemptNoNextCount uint64

// Debug counters for WakeSlotForIRQ / BlockOnSlot instrumentation
var dbgWakeSlotCalls uint32      // total WakeSlotForIRQ calls
var dbgWakeSlotNoSlot uint32     // IRQ had no registered slot
var dbgWakeSlotNoThread uint32   // slot had no blocked thread (blockedTID < 0)
var dbgWakeSlotWoke uint32       // successfully woke a blocked thread
var dbgWakeSlotStale uint32      // thread found but state wasn't BlockedSoftIRQ
var dbgBlockOnSlotCalls uint32   // total BlockOnSlot calls
var dbgBlockOnSlotBlocked uint32 // thread actually blocked (next thread found)
var dbgBlockOnSlotNoNext uint32  // no next thread found, fell through to WFI loop

// Debug counters for deadline/signal wake tracking
var dbgDeadlineWokeSleeper uint64
var dbgSignalWokeFutex uint64

// blockDeviceOwnerPID tracks which shepherd owns the block device.
// Set by IOUringSetup when a shepherd creates a block ring.
// -1 means no owner.
var blockDeviceOwnerPID int16 = -1

// GetBlockDeviceOwnerPID returns the PID of the shepherd that owns the block device.
// Returns -1 if no shepherd has registered for block device ownership.
//
//go:nosplit
func GetBlockDeviceOwnerPID() int16 {
	return blockDeviceOwnerPID
}

// SetBlockDeviceOwnerPID sets the block device owner PID.
// Called from IOUringSetup when a shepherd claims block device ownership.
func SetBlockDeviceOwnerPID(pid int16) {
	blockDeviceOwnerPID = pid
}

// ============================================================================
// Soft IRQ Slot System
// ============================================================================
//
// Maps the UART interrupt → slot → ring buffer → blocked thread.
// Userspace registers a slot via RegisterSoftIRQ. The UART ring is the only
// one: input and block events go through io_uring. The WaitSoftIRQ syscall
// drains from the ring, blocking if empty.

const maxSoftIRQSlots = 32

// softIRQSlot represents one registered soft IRQ slot.
type softIRQSlot struct {
	active           uint32 // atomic: 1 = active
	irqNum           uint32
	shepherdID       int16
	blockedTID       ThreadId // TID of thread blocked on this slot (-1 = none)
	blockedThreadPtr uintptr  // cached *Thread as uintptr (avoids GC write barrier in nosplit ISR)
}

// Ider implementation for StaticList compatibility.
// The slot's ID is its index, stored externally.
func (s *softIRQSlot) Id() int32 { return int32(s.irqNum) }

var softIRQSlotData [maxSoftIRQSlots]softIRQSlot
var softIRQSlotInUse [maxSoftIRQSlots]bool

// irqToSlot maps IRQ numbers to slot indices for fast lookup from IRQ context.
var irqToSlot [256]int32 // -1 = no mapping

// SoftIRQSlotFire is called from the input device IRQ handler (via softIRQFireFunc).
// With the ring buffer architecture, this is a no-op — events are pushed directly
// by NonTimerIRQTopHalf and wake happens via WakeSlotForIRQ.
//
//go:nosplit
func SoftIRQSlotFire(irqNum uint32) {}

func init() {
	for i := range irqToSlot {
		irqToSlot[i] = -1
	}
	for i := range softIRQSlotData {
		softIRQSlotData[i].blockedTID = -1
	}
}

// RegisterSoftIRQSlotKsyscall registers an IRQ on a soft IRQ slot for a shepherd.
// Called from ksyscall via linkname.
func RegisterSoftIRQSlotKsyscall(irqNum uint32, slotNum int32, shepherdID int16) int64 {
	if slotNum < 0 || slotNum >= maxSoftIRQSlots {
		return -22 // EINVAL
	}

	if uartIRQNum == 0 || irqNum != uartIRQNum {
		klog.Errf("[SoftIRQSlot] IRQ %d has no soft IRQ events\n", irqNum)
		return -19 // ENODEV
	}

	slot := &softIRQSlotData[slotNum]
	slot.irqNum = irqNum
	slot.shepherdID = shepherdID
	slot.blockedTID = -1
	atomic.StoreUint32(&slot.active, 1)
	softIRQSlotInUse[slotNum] = true

	if irqNum < 256 {
		irqToSlot[irqNum] = slotNum
	}

	// When a userspace shepherd registers on the UART serial slot,
	// switch the kernel console to push through the soft IRQ ring
	// so the shepherd receives kernel output.
	if !IsSoftIRQConsoleActive() {
		EnableSoftIRQConsole()
	}

	return 0
}

// WakeSlotForIRQ is called from the nosplit top-half after pushing events.
// If a thread is blocked on a slot for this IRQ, wake it with priority.
//
//go:nosplit
//go:noinline
func WakeSlotForIRQ(irqNum uint32) {
	atomic.AddUint32(&dbgWakeSlotCalls, 1)
	if irqNum >= 256 {
		return
	}
	slotIdx := atomic.LoadInt32(&irqToSlot[irqNum])
	if slotIdx < 0 || slotIdx >= maxSoftIRQSlots {
		atomic.AddUint32(&dbgWakeSlotNoSlot, 1)
		return
	}
	slot := &softIRQSlotData[slotIdx]
	tid := slot.blockedTID
	if tid < 0 {
		atomic.AddUint32(&dbgWakeSlotNoThread, 1)
		return // no blocked thread, events stay in ring
	}

	// CRITICAL: Disable IRQs before acquiring schedulerLock.
	// Without this, a timer interrupt can fire while we hold the lock,
	// and the timer handler's checkThreadPreemptionImpl will try to
	// acquire the same lock — deadlock.
	savedDAIF := SaveAndDisableIRQs()
	schedulerLock.Lock()

	// Re-check after acquiring lock
	tid = slot.blockedTID
	if tid < 0 {
		schedulerLock.Unlock()
		RestoreIRQs(savedDAIF)
		return
	}

	t := (*Thread)(unsafe.Pointer(slot.blockedThreadPtr))
	if t == nil || t.State != ThreadBlockedSoftIRQ {
		atomic.AddUint32(&dbgWakeSlotStale, 1)
		slot.blockedTID = -1
		slot.blockedThreadPtr = 0
		schedulerLock.Unlock()
		RestoreIRQs(savedDAIF)
		return
	}

	atomic.AddUint32(&dbgWakeSlotWoke, 1)
	slot.blockedTID = -1
	slot.blockedThreadPtr = 0
	wakeOrPark(t, WakeKindRewind) // MAZ-204
	asm.Dsb()

	schedulerLock.Unlock()
	RestoreIRQs(savedDAIF)
}

// BlockOnSlot blocks the current thread waiting for events on the given slot.
// Returns the context pointer of the next thread to switch to, or 0.
// Called from the syscall handler (normal Go context).
//
//go:nosplit
//go:noinline
func BlockOnSlot(slotNum int32) uintptr {
	atomic.AddUint32(&dbgBlockOnSlotCalls, 1)
	savedDAIF := NormalSchedulerFunc.DisableAndSaveDAIF()
	schedulerLock.Lock()

	t := GetCurrentThread()
	if t == nil {
		schedulerLock.Unlock()
		NormalSchedulerFunc.EnableAndRestoreDAIF(savedDAIF)
		return 0
	}

	next := findNextThreadForBlockSchedLockHeld(t)
	if next == nil {
		atomic.AddUint32(&dbgBlockOnSlotNoNext, 1)
		schedulerLock.Unlock()
		NormalSchedulerFunc.EnableAndRestoreDAIF(savedDAIF)
		return 0
	}
	atomic.AddUint32(&dbgBlockOnSlotBlocked, 1)

	// If another thread was previously blocked on this slot (orphaned by
	// Go runtime M migration), unblock it so its thread slot is reclaimed.
	// The Go runtime will exit the old M once it sees the goroutine moved.
	prev := (*Thread)(unsafe.Pointer(softIRQSlotData[slotNum].blockedThreadPtr))
	if prev != nil && prev.State == ThreadBlockedSoftIRQ {
		wakeOrPark(prev, WakeKindNoMutate) // MAZ-204
		asm.Dsb()
	}

	// Commit: block current thread, record in slot
	t.State = ThreadBlockedSoftIRQ
	atomic.StoreUint32(&t.ContextSaved, 0) // MAZ-204
	t.SoftIRQSlotArg = uint64(slotNum)     // Save for RewindToSyscall arg restore
	t.SoftIRQSyscallNum = 0x100A           // sysWaitSoftIRQ — for x86_64 RAX restore
	softIRQSlotData[slotNum].blockedTID = t.TID
	softIRQSlotData[slotNum].blockedThreadPtr = uintptr(unsafe.Pointer(t))

	schedulerLock.Unlock()
	NormalSchedulerFunc.EnableAndRestoreDAIF(savedDAIF)

	return uintptr(unsafe.Pointer(&next.Context))
}

// DrainSoftIRQSlotEvents drains events from the ring buffer associated with a slot.
// Called from ksyscall via linkname.
func DrainSoftIRQSlotEvents(slotNum int32, buf []hid.HIDEvent, max int) int {
	if slotNum < 0 || slotNum >= maxSoftIRQSlots {
		return 0
	}
	slot := &softIRQSlotData[slotNum]
	if atomic.LoadUint32(&slot.active) == 0 {
		return 0
	}
	n := RingDrain(&topHalfUartRing, buf, max)
	if n > 0 {
		atomic.AddUint32(&dbgDrainTotal, uint32(n))
		atomic.AddUint32(&dbgDrainCalls, 1)
		if slotNum < maxSoftIRQSlots {
			atomic.AddUint32(&dbgDrainPerSlot[slotNum], uint32(n))
		}
		// Ring space just freed up — wake any kernel pusher parked on
		// ThreadBlockedKernelRingPush. Mirrors WakeSenderAfterDrain in
		// uring_ipc.go.
		WakeKernelRingPusher()
	}
	return n
}

// WakeKernelRingPusher wakes the kernel pusher (typically thread 0) that is
// parked on ThreadBlockedKernelRingPush waiting for topHalfUartRing space.
// Symmetric to WakeSenderAfterDrain; called from the consumer's pop path
// (DrainSoftIRQSlotEvents on the UART slot) after a successful drain.
//
//go:noinline
func WakeKernelRingPusher() {
	if atomic.LoadInt32(&kernelRingPushBlockerTID) == 0 {
		return // fast path — no pusher parked
	}
	savedDAIF := SaveAndDisableIRQs()
	schedulerLock.Lock()
	tid := atomic.LoadInt32(&kernelRingPushBlockerTID)
	if tid == 0 {
		schedulerLock.Unlock()
		RestoreIRQs(savedDAIF)
		return
	}
	t := (*Thread)(unsafe.Pointer(pushBlockerThreadPtr))
	if t == nil || t.State != ThreadBlockedKernelRingPush {
		// Stale publish, or a deadline-expiry handler already woke it.
		// Clear the pointer/TID to prevent future wake attempts.
		atomic.StoreInt32(&kernelRingPushBlockerTID, 0)
		pushBlockerThreadPtr = 0
		schedulerLock.Unlock()
		RestoreIRQs(savedDAIF)
		return
	}
	atomic.StoreInt32(&kernelRingPushBlockerTID, 0)
	pushBlockerThreadPtr = 0
	atomic.StoreUint32(&pushBlockerDeadlineExpired, 0)
	staticDeadlineQueue.Remove(int16(t.TID))
	wakeOrPark(t, WakeKindNoMutate) // MAZ-204
	asm.Dsb()
	schedulerLock.Unlock()
	RestoreIRQs(savedDAIF)
}

// GetUartSlotShepherdID returns the shepherd ID that owns the UART serial slot.
// Returns -1 if no shepherd has registered on the UART slot.
//
//go:nosplit
func GetUartSlotShepherdID() int16 {
	if uartIRQNum == 0 || uartIRQNum >= 256 {
		return -1
	}
	slotIdx := irqToSlot[uartIRQNum]
	if slotIdx < 0 || slotIdx >= maxSoftIRQSlots {
		return -1
	}
	if atomic.LoadUint32(&softIRQSlotData[slotIdx].active) == 0 {
		return -1
	}
	return softIRQSlotData[slotIdx].shepherdID
}

// CleanupSoftIRQSlotsForShepherd deactivates all soft IRQ slots belonging to the
// given shepherd. For each matching slot:
//   - Deactivates the slot (atomic store active=0)
//   - Removes IRQ→slot mapping
//   - Wakes any blocked thread (marks ready, enqueues)
//   - Clears slot fields
//
// Every slot is a UART serial slot, so this also reverts the kernel console to
// direct UART output by nilling softIRQConsole and clearing suppressSerial.
//
// NOT nosplit — breaks the nosplit chain in TerminateShepherd (same pattern as
// terminateShepherdDelegateCleanup). Acquires schedulerLock internally for
// thread wake operations.
func CleanupSoftIRQSlotsForShepherd(shepherdID int16) {
	// Disable IRQs + acquire scheduler lock for thread wake safety.
	savedDAIF := SaveAndDisableIRQs()
	schedulerLock.Lock()

	for i := 0; i < maxSoftIRQSlots; i++ {
		if !softIRQSlotInUse[i] {
			continue
		}
		slot := &softIRQSlotData[i]
		if slot.shepherdID != shepherdID {
			continue
		}

		// Deactivate
		atomic.StoreUint32(&slot.active, 0)

		// Remove IRQ→slot mapping
		if slot.irqNum < 256 {
			atomic.StoreInt32(&irqToSlot[slot.irqNum], -1)
		}

		// Revert the console to direct UART
		if softIRQConsole != nil {
			softIRQConsole = nil
			console.Set(nil)
			atomic.StoreUint32(&suppressSerial, 0)
		}

		// Wake any blocked thread on this slot
		if slot.blockedTID >= 0 {
			t := (*Thread)(unsafe.Pointer(slot.blockedThreadPtr))
			if t != nil && t.State == ThreadBlockedSoftIRQ {
				wakeOrPark(t, WakeKindNoMutate) // MAZ-204
			}
		}

		// Clear slot fields
		slot.blockedTID = -1
		slot.blockedThreadPtr = 0
		slot.irqNum = 0
		slot.shepherdID = 0
		softIRQSlotInUse[i] = false

	}

	schedulerLock.Unlock()
	RestoreIRQs(savedDAIF)
}

// QueryInputDevicesKernel fills device info from discovered input devices.
// Called from ksyscall via linkname.
//
// ALLOCATION-FREE (MAZ-136): this runs as part of the SyscallQueryInputDevices
// user-syscall handler, under the kernel's borrowed g0/m0 identity, so it must
// never heap-allocate — see the ALLOCATION-FREE CONTRACT on that handler
// (kmazarin/ksyscall/softirq.go). input.AllDevices() returns a package-level
// slice (no allocation) and this function only writes the caller-provided
// `infos` slice in place. Keep it that way: no append/make/new, no escaping
// locals, no interface boxing. VERIFY after any change: no call to
// runtime.newobject / runtime.mallocgc in the final ELF.
func QueryInputDevicesKernel(infos []hid.InputDeviceInfo, max int) int {
	devices := input.AllDevices()
	n := 0
	for _, dev := range devices {
		if n >= max || n >= len(infos) {
			break
		}
		if dev == nil {
			continue
		}
		kind := hid.KeyboardInterrupt
		if dev.DevType == hid.DeviceTypeMouse {
			kind = hid.MouseInterrupt
		}
		infos[n] = hid.InputDeviceInfo{
			IRQNum:        dev.IRQNum,
			DeviceType:    dev.DevType,
			InterruptKind: kind,
		}
		n++
	}
	// Also report the UART as a serial device
	if uartIRQNum != 0 && n < max && n < len(infos) {
		infos[n] = hid.InputDeviceInfo{
			IRQNum:        uartIRQNum,
			DeviceType:    hid.DeviceTypeSerial,
			InterruptKind: hid.SerialInterrupt,
		}
		n++
	}
	// Report the timer as a virtual device
	if n < max && n < len(infos) {
		infos[n] = hid.InputDeviceInfo{
			IRQNum:        hid.TimerVirtualIRQ,
			DeviceType:    hid.DeviceTypeTimer,
			InterruptKind: hid.TimerInterrupt,
		}
		n++
	}
	// Report the block device as a virtual device (for disk shepherd ownership)
	if n < max && n < len(infos) {
		infos[n] = hid.InputDeviceInfo{
			IRQNum:        hid.BlockVirtualIRQ,
			DeviceType:    hid.DeviceTypeBlock,
			InterruptKind: hid.DiskInterrupt,
		}
		n++
	}
	return n
}
