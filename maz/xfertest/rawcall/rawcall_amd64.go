// Package rawcall runs code with a stack pointer or processor flags that Go
// code cannot have, to test what the kernel does with them (MAZ-296, MAZ-297).
// Each function puts the stack pointer and the flags back before it returns.
//
// The thread must be locked, and signals that the runtime sends itself must be
// ignored: a handler's return may change the flags.
package rawcall

// Processor flags that a program can set with POPFQ.
const (
	TF = 1 << 8  // trap after each instruction
	DF = 1 << 10 // string instructions go down
	NT = 1 << 14 // nested task
	AC = 1 << 18 // alignment check
)

// Result is the state right after the system call.
type Result struct {
	Ret   int64   // what the system call returned
	Flags uintptr // the processor flags
	SP    uintptr // the stack pointer
	CS    uintptr // the code segment; its low two bits are 3 in user mode
}

// Call makes system call nr with setFlags added to the processor flags and, if
// sp is not 0, with the stack pointer sp. If sp is 0, Result.SP is not useful.
func Call(nr, a0, a1, a2, a3, sp, setFlags uintptr) (r Result) {
	r.Ret, r.Flags, r.SP, r.CS = call(nr, a0, a1, a2, a3, sp, setFlags)
	return r
}

func call(nr, a0, a1, a2, a3, sp, setFlags uintptr) (ret int64, flags, spAfter, cs uintptr)

// Touch runs with setFlags added to the processor flags. It reads the first
// word of n pages, which are step bytes apart, and stores Mark there. It
// returns all the words it read, combined with OR, and the flags at the end.
func Touch(base, n, step, setFlags uintptr) (seen, flags uintptr)

// Mark is what Touch stores.
const Mark = 0x5A

// Spin counts down from n, which must not be 0, with setFlags added to the
// processor flags. It returns the flags at the end.
func Spin(n, setFlags uintptr) (flags uintptr)
