// Package hid defines shared HID (Human Interface Device) types
// used by both kernel and userspace for soft IRQ event delivery.
package hid

// InterruptType identifies the kind of interrupt source.
type InterruptType uint64

const (
	KeyboardInterrupt InterruptType = 1
	MouseInterrupt    InterruptType = 2
	DiskInterrupt     InterruptType = 3
	SerialInterrupt   InterruptType = 4
)

// HIDEvent matches the virtio_input_event layout (8 bytes).
// Fields correspond to Linux evdev event types.
type HIDEvent struct {
	Type  uint16 // EV_SYN=0, EV_KEY=1, EV_REL=2, EV_ABS=3
	Code  uint16 // Key code, REL_X/REL_Y, ABS_X/ABS_Y, etc.
	Value uint32 // 1=press, 0=release, or axis value
}

// Linux evdev event type constants.
const (
	EvSyn = 0 // Synchronization event
	EvKey = 1 // Key press/release
	EvRel = 2 // Relative axis (mouse movement)
	EvAbs = 3 // Absolute axis (touchscreen)
)

// MaxHIDEvents is the maximum number of events in a single SoftIRQReturn.
const MaxHIDEvents = 32

// SoftIRQReturn is what WaitSoftIRQ returns.
// Total size: 8 + 4 + 4 + 32*8 = 272 bytes.
type SoftIRQReturn struct {
	Interrupt InterruptType          // SerialInterrupt: only the UART has a soft IRQ slot
	Length    uint32                 // Number of valid events in Events array
	_         uint32                 // Padding for 8-byte alignment
	Events    [MaxHIDEvents]HIDEvent // Events array
}

// InputDeviceInfo describes an available input device.
// Returned by the QueryInputDevices syscall.
type InputDeviceInfo struct {
	IRQNum        uint32 // IRQ number (RegisterSoftIRQ accepts only the UART's)
	DeviceType    uint32 // a DeviceType constant
	InterruptKind InterruptType
}

// Device type constants for InputDeviceInfo.DeviceType.
const (
	DeviceTypeKeyboard = 1
	DeviceTypeMouse    = 2
	DeviceTypeSerial   = 3
	DeviceTypeBlock    = 5
	DeviceTypeTablet   = 6
)

// Linux evdev axis codes for EV_REL and EV_ABS events.
const (
	RelX     = 0x00 // REL_X
	RelY     = 0x01 // REL_Y
	RelWheel = 0x08 // REL_WHEEL

	AbsX = 0x00 // ABS_X
	AbsY = 0x01 // ABS_Y
)

// AbsMax is the maximum absolute axis value reported by virtio-tablet (0-32767).
const AbsMax = 32767

// BlockVirtualIRQ is the virtual IRQ number for the kernel block device.
// QueryInputDevices reports it so that the fs shepherd can find the device.
// It cannot be registered with RegisterSoftIRQ.
const BlockVirtualIRQ uint32 = 201
