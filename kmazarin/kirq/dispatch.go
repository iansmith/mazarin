package kirq

import "mazzy/kmazarin/serial"

// PreemptInfo is kept for interface compatibility but is no longer used for
// goroutine preemption injection. Thread preemption uses NeedsThreadPreempt flag instead.
type PreemptInfo struct {
	NewELR    uint64 // Unused (was asyncPreempt address)
	NewSP     uint64 // Unused (was adjusted stack)
	NewLR     uint64 // Unused (was interrupted PC)
	DoPreempt bool   // Unused (thread preemption uses NeedsThreadPreempt flag)
}

// IRQHandlerSimple is the type for simple interrupt handlers that don't preempt
// Takes the IRQ number and returns nothing
type IRQHandlerSimple func(irqNum uint64)

// IRQHandlerCanPreempt is the type for handlers that can trigger goroutine preemption
// Takes IRQ number, exception frame pointer, and returns preemption info
type IRQHandlerCanPreempt func(irqNum uint64, framePtr uintptr, elr, spEl0 uint64) PreemptInfo

// irqTableSimple is the dispatch table for simple IRQ handlers
var irqTableSimple [1020]IRQHandlerSimple

// irqTableCanPreempt is the dispatch table for IRQ handlers that can preempt goroutines
var irqTableCanPreempt [1020]IRQHandlerCanPreempt

// RegisterHandlers registers all implemented IRQ handlers in the dispatch table
// MUST be called before EnableIRQs() to ensure handlers are ready
//
//go:nosplit
func RegisterHandlers() {
	// Register handlers that can trigger preemption (timer can preempt goroutines)
	irqTableCanPreempt[27] = TimerIRQHandlerCanPreempt

	// Note: Device-specific handlers (like UART) are now registered dynamically
	// via RegisterSimpleHandler when devices call WireInterrupts.
}

// RegisterSimpleHandler registers a simple (non-preempting) IRQ handler.
// Called by device drivers during WireInterrupts to register their handlers.
// The handler will be called from DispatchIRQ when the IRQ fires.
//
// The handler signature func() matches deviceapi.InterruptController.RegisterHandler.
// The IRQ number is not passed since devices know which IRQ they registered for.
//
//go:nosplit
func RegisterSimpleHandler(irq uint32, handler func()) {
	if irq < 1020 {
		// Wrap the device handler to match our table signature
		irqTableSimple[irq] = func(irqNum uint64) {
			_ = irqNum // IRQ number available but most handlers don't need it
			handler()
		}
	}
}

// UnregisterHandler removes a handler for the given IRQ.
// Called when a device is closed.
//
//go:nosplit
func UnregisterHandler(irq uint32) {
	if irq < 1020 {
		irqTableSimple[irq] = nil
		irqTableCanPreempt[irq] = nil
	}
}

// DispatchIRQ runs the handler registered for the interrupt number. Its only
// caller is irqDispatchInternal, which no assembly reaches.
// Returns preemption info if the handler wants to preempt
//
//go:nosplit
//go:noinline
func DispatchIRQ(irqNum uint64, framePtr uintptr, elr, spEl0 uint64) PreemptInfo {
	// Check if IRQ number is in range
	if irqNum >= 1020 {
		irqPanic("Invalid IRQ number", irqNum)
		return PreemptInfo{} // unreachable
	}

	// Try handlers that can preempt first
	handlerCanPreempt := irqTableCanPreempt[irqNum]
	if handlerCanPreempt != nil {
		return handlerCanPreempt(irqNum, framePtr, elr, spEl0)
	}

	// Try simple handler
	handlerSimple := irqTableSimple[irqNum]
	if handlerSimple != nil {
		handlerSimple(irqNum)
		return PreemptInfo{} // No preemption
	}

	// No handler registered
	irqPanic("IRQ not implemented", irqNum)
	return PreemptInfo{} // unreachable
}

// irqPanic handles IRQ-specific panics with the IRQ number
// Uses breadcrumbs (direct UART) to avoid console recursion when console is PL011
//
//go:nosplit
func irqPanic(msg string, irqNum uint64) {
	serial.RawUARTPuts("\r\n*** KERNEL PANIC ***\r\n")
	serial.RawUARTPuts(msg)
	serial.RawUARTPuts(": IRQ #")
	serial.RawUARTPuts("0x")
	serial.RawUARTHex64(irqNum)
	serial.RawUARTPuts("\r\n")

	// Halt using Exit
	Exit()
}
