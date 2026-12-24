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

// afterCallOf returns the return addresses of the calls that the function at
// start makes to functions whose name begins with callee.
func afterCallOf(start uintptr, callee string) []uintptr {
	var out []uintptr
	for _, pc := range pcs(start) {
		var target, ret uintptr
		if runtime.GOARCH == "arm64" {
			w := *(*uint32)(unsafe.Pointer(pc))
			if w>>26 != 0x25 { // BL
				continue
			}
			target, ret = pc+uintptr(int64(int32(w<<6)>>6)*4), pc+4
		} else {
			b := (*[5]byte)(unsafe.Pointer(pc))
			if b[0] != 0xE8 { // CALL rel32
				continue
			}
			target, ret = pc+5+uintptr(int64(int32(binary.LittleEndian.Uint32(b[1:])))), pc+5
		}
		if f := runtime.FuncForPC(target); f != nil && f.Entry() == target && strings.HasPrefix(f.Name(), callee) {
			out = append(out, ret)
		}
	}
	return out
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
	report("after-write-barrier-call", sp, afterCallOf(entry(storePointer), "runtime.gcWriteBarrier")...)
	report("runtime-function", sp, pcs(entry(runtime.GC))...)
	report("no-function", sp, 8)
	report("assembly", sp, pcs(entry(otherAssembly))...)
	report("wait-for-interrupt", sp, pcs(entry(WaitForInterrupt))...)
	// The goroutine stack is far smaller than this distance.
	report("stack-below", sp-1<<30, work)
	report("stack-above", sp+1<<30, work)
	procPin()
	pinned := kernelSwitchRefusal(work, sp)
	procUnpin()
	fmt.Println("locks-held", pinned)
	report("locks-released", sp, work)
}
