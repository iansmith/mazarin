// Package deviceapi defines device interfaces without importing any driver packages.
// This breaks import cycles between device and driver packages.
package deviceapi

import "mazzy/kmazarin/dtb"

// Discoverable handles DTB matching and device initialization.
// All device drivers implement this interface.
type Discoverable interface {
	// Compatible returns DTB compatible strings this driver handles.
	// Example: []string{"arm,pl011", "arm,primecell"}
	Compatible() []string

	// Probe checks if this driver can handle the given DTB node.
	// Use this for additional validation beyond compatible string matching.
	// Return true if the driver can handle this node.
	Probe(node *dtb.Node) bool

	// Init initializes the device from the DTB node.
	// Returns a Closable that manages the device lifecycle.
	// Return error if initialization fails.
	Init(node *dtb.Node) (Closable, error)
}

// Closable represents an initialized device with lifecycle management.
// All devices returned by Init() must implement this interface.
type Closable interface {
	// Name returns a human-readable device name.
	// Used for device lookup and debugging.
	// Example: "pl011-uart", "gicv2"
	Name() string

	// Close shuts down the device and releases resources.
	// Called during system shutdown or device removal.
	Close() error
}

// ByteStream is for devices that provide byte-oriented I/O.
// Examples: UART, serial console, pipes
type ByteStream interface {
	Closable

	// Read reads up to len(p) bytes into p.
	// Returns number of bytes read and any error.
	// May block if no data available.
	Read(p []byte) (n int, err error)

	// Write writes len(p) bytes from p to the device.
	// Returns number of bytes written and any error.
	// May block if device buffer is full.
	Write(p []byte) (n int, err error)
}

// BlockDevice is for block storage devices.
// Examples: Hard disks, SSDs, SD cards, NVMe
type BlockDevice interface {
	Closable

	// BlockSize returns the size of a single block in bytes.
	// Typically 512 or 4096.
	BlockSize() uint64

	// NumBlocks returns the total number of blocks on the device.
	NumBlocks() uint64
}

// Clock is for time sources.
// Examples: RTC, VirtIO RTC, platform timers
type Clock interface {
	Closable

	// Now returns the current time in seconds and nanoseconds since epoch.
	Now() (seconds, nanoseconds uint64)

	// SetTime sets the clock to the given time.
	// May return error if clock is read-only.
	SetTime(seconds, nanoseconds uint64) error
}

// InterruptController manages hardware interrupts.
// Examples: ARM GIC, RISC-V PLIC, x86 APIC
type InterruptController interface {
	Closable

	// RegisterHandler registers an interrupt handler for the given IRQ.
	// handler will be called when the interrupt fires.
	// handler must be nosplit and very fast.
	RegisterHandler(irq uint32, handler func())

	// EnableIRQ enables the given IRQ.
	EnableIRQ(irq uint32)

	// DisableIRQ disables the given IRQ.
	DisableIRQ(irq uint32)

	// SetIRQPriority sets the priority for the given IRQ.
	// Lower values = higher priority. The exact meaning is platform-specific.
	SetIRQPriority(irq uint32, priority uint8)

	// SetIRQTarget routes the IRQ to the specified CPU(s).
	// cpuMask is a bitmask of target CPUs (e.g., 0x01 = CPU 0).
	SetIRQTarget(irq uint32, cpuMask uint8)

	// SetIRQEdgeTriggered configures the IRQ as edge-triggered
	// (as opposed to level-triggered). Used for MSI-X and similar interrupts.
	SetIRQEdgeTriggered(irq uint32)

	// SetIRQLevelTriggered configures the IRQ as level-triggered, active-low.
	// Used for PCI INTx interrupts. No-op on platforms where trigger mode
	// is determined by the source device (PLIC) or where level-triggered
	// is the default.
	SetIRQLevelTriggered(irq uint32)
}

// InterruptUser is implemented by devices that use interrupts.
// After device discovery, the device manager calls WireInterrupts()
// to connect these devices to the InterruptController.
type InterruptUser interface {
	Closable

	// WireInterrupts registers this device's interrupt handler(s) with the
	// interrupt controller and enables the IRQ(s).
	// Called after both the device and interrupt controller are initialized.
	WireInterrupts(ic InterruptController) error
}
