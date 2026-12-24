//go:build amd64

package main

import (
	"sync/atomic"
	"unsafe"

	"mazzy/kmazarin/klog"
)

// MAZ-143 — (g,SP)-consistency guard on the raw kernel context switch.
//
// The kernel-worker `morestack on g0` was the raw kmazarin context switch
// (device-IRQ priority-wake / timer CheckThreadPreemption) checkpointing thread
// 0's worker goroutine at an unsafe transient: inside `runtime.morestack`'s own
// g→g0 / SP-switch window, `g` (and the captured kernel TLS-g) is already m0.g0
// but the interrupted `SP` is still on the goroutine HEAP stack. SaveContextFromFrame
// faithfully captures `(g=g0, SP=heap)`; load_context_and_iretq faithfully restores
// it; the next prologue sees `SP < g0.stackguard0` → `morestack on g0`. MAZ-139 made
// the save FAITHFUL, but faithful ≠ safe for this transient. gspUnsafeKernelResume
// skips the switch there.
//
// amd64-only: ARM64 has a single g home (X28) and a per-thread kernel stack
// (SP_EL0), so it cannot manufacture this (g,SP) split — documented divergence,
// see feedback_amd64_arch_divergence.md.

var (
	dbgGSPSkipped uint64 // raw context switches deferred by gspUnsafeKernelResume
	// gspSelftestActive keeps the boot self-test's deliberate skips out of
	// dbgGSPSkipped.
	gspSelftestActive uint32
)

// MAZ-143 EGTLS tripwire — the SILENT `morestack on g0` (design §12), now FIXED + guarded.
// Distinct from the gspUnsafeKernelResume guard (which covers the PREEMPTING raw switch):
// this is the NO-PREEMPT kernel `exception_return` path (eret_kernel_tls,
// exceptions_amd64.s). It used to restore kernel TLS-g from the STALE frame R14 (g0) in the
// ~1-instruction window after a g-clobbering call (before the compiler's `MOVQ FS:-8,R14`
// reload), manufacturing (TLS-g=g0) on a live heap-stack goroutine → the next growth prologue
// threw. §12.4 FIX: eret_kernel_tls now restores TLS-g from the faithful per-frame captured
// slot instead. These counters are the PERMANENT tripwire (like MAZ-139's D2 canary): the asm
// increments egtlsCorruptCount each time it CORRECTS a window (frame R14==g0 AND slot==curg)
// and one-shot-marks the first to COM1. egtlsCorruptCount>0 with NO `morestack on g0` proves
// the fix is live and protecting. asm-mutated with LOCK / plain stores; read with atomics.
var (
	egtlsCorruptCount uint64 // no-preempt eret windows the §12.4 fix corrected (restored curg, not g0)
	egtlsLastSlot     uint64 // last corrected window: the curg we faithfully restored (was → g0)
	egtlsLastRIP      uint64 // last corrected window: interrupted RIP (the `MOVQ FS:-8,R14` reload site)
	egtlsLastRSP      uint64 // last corrected window: interrupted RSP (a heap goroutine stack)
	egtlsMarked       uint64 // one-shot guard for the first-hit serial "EGTLS" marker
)

// dumpEGTLSStats surfaces the MAZ-143 silent-morestack tripwire counters if a window was
// corrected. Called from the shepherd-exit dump (dumpPwakeRing) alongside dumpCanaryStats. The durable live signal is the
// one-shot "EGTLS" serial marker emitted by eret_kernel_tls the first time the fix corrects a
// window — a normal boot need not reach a shepherd-exit dump, and a real crash halts before it.
func dumpEGTLSStats() {
	corrupt := atomic.LoadUint64(&egtlsCorruptCount)
	if corrupt == 0 {
		return
	}
	klog.Criticalf("egtls", "[egtls] silent-morestack detector: corrupt=%d lastSlot=%#x lastRIP=%#x lastRSP=%#x\n",
		corrupt, atomic.LoadUint64(&egtlsLastSlot),
		atomic.LoadUint64(&egtlsLastRIP), atomic.LoadUint64(&egtlsLastRSP))
}

// runGSPGuardSelfTest is a DETERMINISTIC boot check of the MAZ-143 guard. It
// feeds gspUnsafeKernelResume synthetic kernel exception frames with the bug's
// signature — TLS-g == g0 and the saved RSP OUTSIDE g0's stack (the
// runtime.morestack g→g0/SP-switch window, asm_amd64.s:678) — and asserts that
// the switch is skipped, with a control whose RSP is INSIDE g0's stack. For the
// R14-fallback window it also drives the REAL SaveContextFromFrame (same pattern
// and shared scratch as runContextMarshalSelfTest) and checks the Context.TLSG
// the save produces. Gated by the kernel.toml ctx_marshal_test toggle (called
// from runContextMarshalSelfTest).
func runGSPGuardSelfTest() {
	// kmazarinG0Addr is established in InitKernel (threads.go), long before this
	// gated boot point, and a valid kernel g0 always has valid stack bounds — so
	// these are should-never-happen conditions. FAIL loud (matching every other
	// path in this harness) rather than silently skipping, which a reader could
	// mistake for a pass.
	g0 := kmazarinG0Addr
	if g0 == 0 {
		klog.Errf("[gsp-selftest] FAIL: kmazarinG0Addr not set at selftest time\n")
		panic("runGSPGuardSelfTest: kmazarinG0Addr not set")
	}
	lo := *(*uint64)(unsafe.Pointer(uintptr(g0)))
	hi := *(*uint64)(unsafe.Pointer(uintptr(g0) + 8))
	if lo == 0 || hi <= lo {
		klog.Errf("[gsp-selftest] FAIL: implausible g0 stack [%#x,%#x)\n", lo, hi)
		panic("runGSPGuardSelfTest: implausible g0 stack bounds")
	}

	atomic.StoreUint32(&gspSelftestActive, 1)
	defer atomic.StoreUint32(&gspSelftestActive, 0)

	// The guard must SKIP the bad (g0, out-of-stack) frame and PASS the good
	// (g0, in-stack) frame: a thread in the morestack transient is never
	// checkpointed → never resumes into `morestack on g0`.
	badSkip := gspUnsafeKernelResume(gspBuildSyntheticKernelFrame(g0, lo-0x1000, g0))
	goodSkip := gspUnsafeKernelResume(gspBuildSyntheticKernelFrame(g0, lo+0x80, g0))
	if !badSkip || goodSkip {
		klog.Errf("[gsp-selftest] FAIL: guard badSkip=%v (want true), goodSkip=%v (want false)\n", badSkip, goodSkip)
		panic("runGSPGuardSelfTest: (g,SP) guard predicate wrong")
	}

	// Case B — the NATURAL morestack-on-g0 that the first fix missed (MAZ-143
	// reopened; live repro 2026-06-16, 1/12 TCG). A KERNEL goroutine's g is a
	// HIGH kernel VA (0xffff8001…) that gLooksValid REJECTS, so
	// SaveContextFromFrame's kernel branch ALWAYS falls back to Context.TLSG =
	// R14. In runtime.morestack R14 becomes g0 a few instructions before TLS-g
	// does; an IRQ captured there has R14=g0 but the per-frame TLS slot still =
	// the goroutine g (high, !gLooksValid). The save reconstructs Context.TLSG =
	// R14 = g0 → load_context_and_iretq writes TLS-g = g0 → morestack reads
	// TLS-g == m.g0 → throw. A guard checking the RAW slot (high VA ≠ g0) never
	// skips this window.
	const caseBHighVAg = 0xffff800148008000 // mimics a real kernel goroutine g (high VA, !gLooksValid, ≠ g0)
	gspRunSyntheticKernelSave(g0, lo-0x1000, caseBHighVAg)
	caseBTLSG := ctxTestThread.Context.TLSG
	// The R14 fallback reconstructs the crash precondition (Context.TLSG = g0).
	if caseBTLSG != g0 {
		klog.Errf("[gsp-selftest] FAIL: Case-B save TLSG=%#x (want g0=%#x) — mechanism assumption broken\n", caseBTLSG, g0)
		panic("runGSPGuardSelfTest: Case-B save assumption wrong")
	}
	// The guard MUST skip this window: it must use the effective g
	// (gLooksValid(slot)?slot:R14) the save restores.
	caseBSkip := gspUnsafeKernelResume(gspBuildSyntheticKernelFrame(g0, lo-0x1000, caseBHighVAg))
	if !caseBSkip {
		klog.Errf("[gsp-selftest] FAIL (RED): Case-B (R14=g0, !gLooksValid TLS slot, SP off-g0) NOT skipped — guard must use the effective g (gLooksValid(slot)?slot:R14) the save restores, not the raw slot (MAZ-143 fix-C gap)\n")
		panic("runGSPGuardSelfTest: Case-B guard gap — guard must mirror the save's effective g")
	}

	klog.Criticalf("[GSP]", "[gsp-selftest] OK — guard skips g0 out-of-stack SP (valid-slot AND R14-fallback/Case-B windows), passes in-stack SP; Case-B save restores TLS-g=g0\n")
}

// gspUnsafeKernelResume is FIX C — the (g,SP)-consistency guard on the raw kernel
// context switch. It reports whether the exception frame at framePtr captured
// thread 0 inside runtime.morestack's g→g0 / SP-switch transient (asm_amd64.s:678):
// a KERNEL-mode interrupt (CS==kernelCS) whose EFFECTIVE restored g — the same
// gLooksValid(slot)?slot:R14 SaveContextFromFrame will write into Context.TLSG — is the
// kernel g0 (kmazarinG0Addr) but whose saved RSP (frame[19]) is OUTSIDE g0's stack.
// Faithfully checkpointing and later restoring that (g,SP) resumes a prologue with
// SP < g0.stackguard0 → `morestack on g0`. checkThreadPreemptionImpl calls this
// FIRST and skips the switch when it returns true, deferring preemption ~one tick;
// the thread clears the 1-instruction window on resume, so there is no livelock.
//
// Why this IS the morestack-on-g0 root, and why it is amd64-only: amd64 keeps g in
// TWO homes (R14 + TLS [FS_BASE-8]) that the kmazarin save/restore reconstructs
// independently, so checkpointing the morestack window manufactures a both-homes-g0
// / SP-on-goroutine-stack desync on resume → the next prologue enters morestack with
// g==m.g0. ARM64's single g-home (X28) makes the identical window benign (restored
// verbatim, resumes cleanly) — full cross-arch rationale in maz143_gspmm_arm64.go.
//
// SCOPE (SMP): checks the single global kmazarinG0Addr (CPU-0 / m0's g0), so a
// morestack window on a SECONDARY CPU's kernel goroutine (g0 ≠ kmazarinG0Addr) is NOT
// matched. Acceptable today — the kernel-worker loadSegment path is CPU-0 / thread-0
// bound and x86 SMP is not the live path — but a fully-SMP x86 kernel must extend this
// to every per-CPU g0. Tracked under MAZ-142 (x86 SMP per-CPU state), same bucket as
// the single-CPU-assuming pwake ring / counters.
// SAFETY: dereferences only kmazarinG0Addr (always mapped), never the captured g.
//
//go:nosplit
func gspUnsafeKernelResume(framePtr uintptr) bool {
	// effG is the SAME g SaveContextFromFrame will RESTORE (gLooksValid(slot)?slot:R14),
	// not the raw slot — load_context_and_iretq writes it into TLS-g, the home
	// runtime.morestack's badmorestackg0 reads. Kernel goroutine g's are HIGH kernel VAs
	// that gLooksValid REJECTS, so a real kernel goroutine's save ALWAYS falls back to R14;
	// checking only the raw slot (the original fix C) missed the morestack sub-window where
	// R14 has already become g0 but the slot still holds the (high-VA, gLooksValid-false)
	// goroutine g — the surviving natural `morestack on g0` (MAZ-143 reopened: first live
	// repro 2026-06-16, 1/12 TCG on the merged build). kernelModeEffG centralises that rule.
	effG, ok := kernelModeEffG(framePtr)
	if !ok || effG != kmazarinG0Addr {
		return false // user-mode / pre-init, or the restored TLS-g will not be g0 — nothing unsafe to skip
	}
	g0 := kmazarinG0Addr
	lo := *(*uint64)(unsafe.Pointer(uintptr(g0)))     // g0.stack.lo
	hi := *(*uint64)(unsafe.Pointer(uintptr(g0) + 8)) // g0.stack.hi
	sp := (*[21]uint64)(unsafe.Pointer(framePtr))[19] // interrupted RSP
	if sp >= lo && sp < hi {
		return false // SP legitimately on the g0 stack — safe to checkpoint
	}
	if atomic.LoadUint32(&gspSelftestActive) == 0 {
		atomic.AddUint64(&dbgGSPSkipped, 1) // don't let the selftest pollute the live counter
	}
	return true
}

// gspBuildSyntheticKernelFrame populates the shared ctxTestBacking with a synthetic
// KERNEL exception frame whose per-exception-frame TLS-g slot is tlsSlot, whose R14
// (frame[13]) is g0 (the save's gLooksValid-false fallback home), and whose saved RSP
// (frame[19]) is sp; it returns the framePtr. Mirrors saveFromSyntheticKernelFrame's
// layout. Used by the Case-B save check (via SaveContextFromFrame) and the guard
// checks (via gspUnsafeKernelResume). Callers pass tlsSlot=g0 for the original
// valid-TLSG window, or a high-VA !gLooksValid value for the Case-B R14-fallback window.
func gspBuildSyntheticKernelFrame(g0, sp, tlsSlot uint64) uintptr {
	const extWords = excFrameExtSize / 8
	backing := ctxTestBacking[:extWords+21] // stable global buffer — see ctxTestBacking
	frame := backing[extWords:]
	for i := range frame {
		frame[i] = ctxFrameSentinel + uint64(i)
	}
	frame[13] = g0       // R14 — the save's fallback home when the slot is !gLooksValid
	frame[17] = kernelCS // kernel branch
	frame[19] = sp       // RSP — the (g,SP) the detector/guard checks against g0.stack

	framePtr := uintptr(unsafe.Pointer(&frame[0]))
	*(*uint64)(unsafe.Pointer(framePtr - excFrameExtSize + excFrameTLSGOff)) = tlsSlot // per-frame TLS-g slot
	fillXMMSlotSentinel(framePtr)
	return framePtr
}

// gspRunSyntheticKernelSave runs the REAL SaveContextFromFrame against the synthetic
// kernel frame. Reuses ctxTestThread.
func gspRunSyntheticKernelSave(g0, sp, tlsSlot uint64) {
	framePtr := gspBuildSyntheticKernelFrame(g0, sp, tlsSlot)
	daif := SaveAndDisableIRQs()
	oldThread := GetCurrentThread()
	ctxTestThread.Context = ThreadContext{}
	SetCurrentThreadGlobal(&ctxTestThread)
	SaveContextFromFrame(framePtr)
	SetCurrentThreadGlobal(oldThread)
	RestoreIRQs(daif)
}
