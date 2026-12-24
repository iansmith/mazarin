package ksyscall

import (
	"mazzy/shared/hid"
	_ "unsafe" // for go:linkname
)

// Forward declarations for soft IRQ functions provided via go:linkname.

// RegisterSoftIRQSlotKsyscall registers an IRQ on a soft IRQ slot for a shepherd.
//
//go:linkname RegisterSoftIRQSlotKsyscall main.RegisterSoftIRQSlotKsyscall
func RegisterSoftIRQSlotKsyscall(irqNum uint32, slotNum int32, shepherdID int16) int64

// DrainSoftIRQSlotEvents drains events from a soft IRQ slot.
//
//go:linkname DrainSoftIRQSlotEvents main.DrainSoftIRQSlotEvents
func DrainSoftIRQSlotEvents(slotNum int32, buf []hid.HIDEvent, max int) int

// QueryInputDevicesKernel fills device info from discovered input devices.
//
//go:linkname QueryInputDevicesKernel main.QueryInputDevicesKernel
func QueryInputDevicesKernel(infos []hid.InputDeviceInfo, max int) int

// BlockOnSlot blocks current thread on a soft IRQ slot.
// Returns context pointer of next thread, or 0.
//
//go:linkname BlockOnSlot main.BlockOnSlot
func BlockOnSlot(slotNum int32) uintptr

// enableIRQsAndWait atomically enables interrupts and halts until next interrupt.
// On AMD64: STI+HLT+CLI (STI shadow makes this atomic).
// On ARM64: WFI, then DAIFClr so the pending interrupt is taken, then DAIFSet.
//
//go:linkname enableIRQsAndWait main.EnableIRQsAndWait
func enableIRQsAndWait()
