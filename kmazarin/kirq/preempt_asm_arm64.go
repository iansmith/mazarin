package kirq

// TimerIRQHandlerAsm is the pure assembly timer IRQ handler.
// Implemented in preempt_arm64.s. Does NOT call any Go functions.
// Sets NeedsThreadPreempt when a thread has exceeded its time quantum.
func TimerIRQHandlerAsm()
