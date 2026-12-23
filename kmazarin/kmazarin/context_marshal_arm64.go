//go:build arm64

package main

import (
	"reflect"
	"unsafe"

	"mazzy/kmazarin/klog"
)

// ctxTestThread is scratch state used ONLY by runContextMarshalSelfTest.
var ctxTestThread Thread

const ctxFrameSentinel = 0x5A5A5A5A_00000010 // base for synthetic exception-frame slots

// runContextMarshalSelfTest is the arm64 counterpart of the amd64 context-marshal
// boot selftest (MAZ-135 parity). It is NON-INVASIVE: it builds a synthetic
// exception frame with a distinct nonzero sentinel per slot, swaps the current
// thread to a scratch, and calls the REAL SaveContextFromFrame, then asserts every
// ThreadContext field was populated — the value-flow complement to the build-time
// cmd/frameaudit gate. arm64 has a single g home (X28), so there is no dual-home
// hazard to check. Runs IRQ-masked at a quiescent boot point (only thread 0),
// restoring the current thread before the reflection assertions (which allocate).
// Gated by kernel.toml ctx_marshal_test.
func runContextMarshalSelfTest() {
	// Synthetic ARM64 exception frame: x0-x30 at [0:30], ELR at [32], SPSR at
	// [33], SP at [36], FPSR at [40], FPCR at [41], V0-V31 at [42:106] (see
	// SaveContextFromFrame). Every slot distinct + nonzero.
	var frame [excFrameWords]uint64
	for i := range frame {
		frame[i] = ctxFrameSentinel + uint64(i)
	}

	daif := SaveAndDisableIRQs()
	old := GetCurrentThread()
	ctxTestThread.Context = ThreadContext{} // zero ⇒ "unwritten stays zero"
	SetCurrentThreadGlobal(&ctxTestThread)
	SaveContextFromFrame(uintptr(unsafe.Pointer(&frame[0])))
	SetCurrentThreadGlobal(old)
	ctx := ctxTestThread.Context
	RestoreIRQs(daif)

	// Spot-check the frame→field mapping for the special regs and the g register.
	if ctx.X[28] != frame[28] || ctx.ELR != frame[32] || ctx.SPSR != frame[33] || ctx.SP != frame[36] {
		klog.Errf("[ctx-selftest] FAIL: arm64 frame mapping wrong (X28/ELR/SPSR/SP)\n")
		panic("runContextMarshalSelfTest: arm64 exception-frame slot mapping incorrect")
	}

	// MAZ-226: the FP/SIMD state comes from its own slots, word for word.
	if ctx.FPSR != frame[excFrameFPSR/8] || ctx.FPCR != frame[excFrameFPCR/8] {
		klog.Errf("[ctx-selftest] FAIL: arm64 frame mapping wrong (FPSR/FPCR)\n")
		panic("runContextMarshalSelfTest: arm64 exception-frame FPSR/FPCR mapping incorrect")
	}
	for i := range ctx.V {
		if ctx.V[i] != frame[excFrameV/8+i] {
			klog.Errf("[ctx-selftest] FAIL: arm64 frame mapping wrong: V word %d = %#x, want %#x\n", i, ctx.V[i], frame[excFrameV/8+i])
			panic("runContextMarshalSelfTest: arm64 exception-frame V mapping incorrect")
		}
	}
	for i := range ctx.X {
		if ctx.X[i] != frame[i] {
			klog.Errf("[ctx-selftest] FAIL: arm64 frame mapping wrong: X%d = %#x, want %#x\n", i, ctx.X[i], frame[i])
			panic("runContextMarshalSelfTest: arm64 exception-frame X mapping incorrect")
		}
	}

	// Completeness: every field nonzero ⇒ the save wrote it (every source is nonzero).
	cv := reflect.ValueOf(ctx)
	ct := cv.Type()
	for i := range ct.NumField() {
		f := cv.Field(i)
		name := ct.Field(i).Name
		var zero bool
		switch f.Kind() {
		case reflect.Uint64:
			zero = f.Uint() == 0
		case reflect.Array: // X [31]uint64, V [64]uint64: every element
			for j := range f.Len() {
				if f.Index(j).Uint() == 0 {
					zero = true
					break
				}
			}
		default:
			klog.Errf("[ctx-selftest] FAIL: ThreadContext.%s has unhandled kind %s\n", name, f.Kind())
			panic("runContextMarshalSelfTest: unhandled ThreadContext field kind")
		}
		if zero {
			klog.Errf("[ctx-selftest] FAIL: SaveContextFromFrame left ThreadContext.%s unwritten (zero)\n", name)
			panic("runContextMarshalSelfTest: a context field was not populated by the save")
		}
	}

	klog.Criticalf("[CTX]", "[ctx-selftest] OK — arm64 SaveContextFromFrame populates all %d ThreadContext fields\n", ct.NumField())

	runFPStateMacroSelfTest()

	// MAZ-147: deterministic RED→GREEN for the m.locks checkpoint (arch-neutral
	// save/re-arm contract + non-g0 gate). The arm64 asm restore (mlockRearmFromFrame)
	// is covered by objdump + the icount TCG sweep.
	runMLockCheckpointSelfTest()
}

// fpStateArea is the layout the FP/SIMD self-test helpers use with FP_SAVE and
// FP_RESTORE: FPSR, FPCR, then V0-V31 as two words each.
type fpStateArea struct {
	FPSR uint64
	FPCR uint64
	V    [64]uint64
}

// runFPStateMacroSelfTest checks FP_SAVE and FP_RESTORE (frame_dsl_arm64.h),
// the one macro pair that moves V0-V31, FPSR and FPCR at every save and
// restore site (MAZ-226), on the real registers:
//
//   - a round trip: load a state in which every word is different, store it
//     again, and compare all 66 words;
//   - a peek: load it, and read V0, V1, V30, V31, FPSR and FPCR with other
//     instructions, to see that the first and last slots are those registers.
//
// It does not run an exception or a thread switch; the [fpregs] stage of
// xfertest does that from userspace.
func runFPStateMacroSelfTest() {
	var src, dst fpStateArea
	// Values every ARMv8 CPU keeps: the five cumulative exception flags and
	// the saturation flag in FPSR; round-towards-zero and flush-to-zero in
	// FPCR. No trap is enabled.
	src.FPSR = 1<<27 | 0x1F
	src.FPCR = 3<<22 | 1<<24
	for i := range src.V {
		src.V[i] = 0xF5F5F5F5_00000000 | uint64(i+1)<<8 | 0xA7
	}

	fpStateRoundTrip(&src, &dst)
	if dst != src {
		for i := range src.V {
			if dst.V[i] != src.V[i] {
				klog.Errf("[ctx-selftest] FAIL: FP round trip: V%d word %d = %#x, want %#x\n", i/2, i%2, dst.V[i], src.V[i])
				break
			}
		}
		klog.Errf("[ctx-selftest] FAIL: FP round trip: FPSR %#x want %#x, FPCR %#x want %#x\n", dst.FPSR, src.FPSR, dst.FPCR, src.FPCR)
		panic("runFPStateMacroSelfTest: FP_RESTORE then FP_SAVE did not give the state back")
	}

	var got [6]uint64
	fpStateLoadAndPeek(&src, &got)
	want := [6]uint64{src.V[0], src.V[3], src.V[60], src.V[63], src.FPSR, src.FPCR}
	if got != want {
		klog.Errf("[ctx-selftest] FAIL: FP peek (V0.lo V1.hi V30.lo V31.hi FPSR FPCR) = %#x, want %#x\n", got, want)
		panic("runFPStateMacroSelfTest: FP_RESTORE loaded a register from the wrong slot")
	}

	klog.Criticalf("[CTX]", "[ctx-selftest] OK — arm64 FP_SAVE/FP_RESTORE round-trip V0-V31, FPSR, FPCR\n")
}
