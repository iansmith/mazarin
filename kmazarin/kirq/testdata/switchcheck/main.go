// Command switchcheck runs the kernel's runtime.KernelSwitchRefusal, from
// runtime-patches/preempt.go, against its own code and stack, and prints one
// line "name reason..." per case. TestKernelSwitchRefusal builds it with that
// file in place of the stock runtime/preempt.go and checks the lines.
//
// The main goroutine is locked to its thread in init, so it runs on m0, the M
// the function looks at.
package main

import (
	"encoding/binary"
	"fmt"
	"reflect"
	"runtime"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"unsafe"
)

//go:linkname kernelSwitchRefusal runtime.KernelSwitchRefusal
func kernelSwitchRefusal(pc, sp uintptr) uint32

//go:linkname procPin runtime.procPin
func procPin() int

//go:linkname procUnpin runtime.procUnpin
func procUnpin()

func WaitForInterrupt()
func otherAssembly()

func init() { runtime.LockOSThread() }

var (
	sink   *int
	number int
)

// plain has no write barrier and is not nosplit.
//
//go:noinline
func plain(n int) int {
	for i := range n {
		number += i * n
	}
	return number
}

// storePointer has a write barrier: a call of runtime.gcWriteBarrierN and then
// the stores that fill the slots it returned.
//
//go:noinline
func storePointer(p *int) { sink = p }

func entry(fn any) uintptr { return reflect.ValueOf(fn).Pointer() }

// pcs returns every instruction address of the function that starts at start
// (every byte address on amd64, where instructions have no fixed length).
func pcs(start uintptr) []uintptr {
	step := uintptr(1)
	if runtime.GOARCH == "arm64" {
		step = 4
	}
	var out []uintptr
	for pc := start; ; pc += step {
		if f := runtime.FuncForPC(pc); f == nil || f.Entry() != start {
			return out
		}
		out = append(out, pc)
	}
}

// call is a call instruction, or the jump of a wrapper that ends with its
// call: the start of the function it goes to and the address behind it.
type call struct{ target, ret uintptr }

// callsTo returns the calls that the function at start makes to functions
// whose name begins with callee.
func callsTo(start uintptr, callee string) []call {
	var out []call
	for _, pc := range pcs(start) {
		var c call
		if runtime.GOARCH == "arm64" {
			w := *(*uint32)(unsafe.Pointer(pc))
			if op := w >> 26; op != 0x25 && op != 0x05 { // BL, B
				continue
			}
			c = call{pc + uintptr(int64(int32(w<<6)>>6)*4), pc + 4}
		} else {
			b := (*[5]byte)(unsafe.Pointer(pc))
			if b[0] != 0xE8 && b[0] != 0xE9 { // CALL, JMP rel32
				continue
			}
			c.ret = pc + 5
			c.target = c.ret + uintptr(int64(int32(binary.LittleEndian.Uint32(b[1:]))))
		}
		if f := runtime.FuncForPC(c.target); f != nil && f.Entry() == c.target && strings.HasPrefix(f.Name(), callee) {
			out = append(out, c)
		}
	}
	return out
}

// wrapped returns the assembly function behind the compiler's wrapper fn.
func wrapped(fn any, name string) uintptr {
	calls := callsTo(entry(fn), name)
	if len(calls) != 1 {
		panic(fmt.Sprint(name, ": want one call in the wrapper, found ", len(calls)))
	}
	return calls[0].target
}

// report prints the distinct answers for the given addresses.
func report(name string, sp uintptr, at ...uintptr) {
	var reasons []uint32
	for _, pc := range at {
		reasons = append(reasons, kernelSwitchRefusal(pc, sp))
	}
	slices.Sort(reasons)
	fmt.Println(name, strings.Trim(fmt.Sprint(slices.Compact(reasons)), "[]"))
}

func main() {
	var local int
	sp := uintptr(unsafe.Pointer(&local))
	work := entry(plain)

	report("plain", sp, pcs(work)...)
	var slots []uintptr
	for _, c := range callsTo(entry(storePointer), "runtime.gcWriteBarrier") {
		slots = append(slots, c.ret)
	}
	report("after-write-barrier-call", sp, slots...)
	report("runtime-function", sp, pcs(entry(runtime.GC))...)
	report("sync-function", sp, pcs(entry((*sync.Pool).Get))...)
	report("atomic-function", sp, pcs(entry((*atomic.Value).Load))...)
	report("no-function", sp, 8)
	report("assembly", sp, pcs(wrapped(otherAssembly, "main.otherAssembly"))...)
	report("wait-for-interrupt", sp, pcs(wrapped(WaitForInterrupt, "main.WaitForInterrupt"))...)
	report("wait-for-interrupt-wrapper", sp, pcs(entry(WaitForInterrupt))...)
	// The goroutine stack is far smaller than this distance.
	report("stack-below", sp-1<<30, work)
	report("stack-above", sp+1<<30, work)
	procPin()
	pinned := kernelSwitchRefusal(work, sp)
	procUnpin()
	fmt.Println("locks-held", pinned)
	report("locks-released", sp, work)
}
