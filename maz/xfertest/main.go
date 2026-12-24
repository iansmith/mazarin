// xfertest is the MAZ-29 Phase 1 boot-time smoke test for the two new
// ownership-primitive syscalls:
//
//	SysTransferDMAClump        — client→target page handoff (one whole DMA clump)
//	SysShareNetPageWithClient  — caller-owned page mapped RW into a client
//
// It is launched once per boot via /xfertest.maz and prints PASS/FAIL lines to
// the UART, ending with one `[xfertest] PASS all checks done` or
// `[xfertest] FAIL checks failed` line. `go tool boot-grade` reads the serial
// log: it requires the PASS lines listed in config/boot-markers.arm64.txt and
// fails the boot on any FAIL line (the run-arm64 tasks call it).
//
// The test uses the linux shepherd as the transfer target (guaranteed to be
// running before user programs start). Pages transferred to linux remain
// mapped at high VAs that linux's allocators never touch; the per-boot 8KB
// leak is acceptable for a boot smoke test.
package main

import (
	"bytes"
	"os"
	"runtime"
	"sync/atomic"
	"syscall"
	"time"
	"unsafe"

	"mazzy/mazarin/httpclient"
	"mazzy/mazarin/mazhost"
	"mazzy/mazarin/mem"
	"mazzy/mazarin/netclient"
	"mazzy/mazarin/sys"
	"mazzy/mazarin/transfer"
	"mazzy/mazarin/uring"
	"mazzy/shared/ipc"
	"mazzy/shared/netproto"
)

// loopbackV4 matches gvisor's IPv4Loopback; declared here so xfertest
// doesn't need the gvisor import path.
var loopbackV4 = [4]byte{127, 0, 0, 1}

// exampleComV4 is the Cloudflare anycast IP for example.com as of
// 2026-05-21. Shared between realTcpExample (plaintext HTTP) and
// httpsExample (HTTPS via protocol-http) so they can't drift —
// refresh with `dig example.com` and update this one constant if
// either stage starts FAILing.
var exampleComV4 = [4]byte{172, 66, 147, 243}

// stageSendDgramDst aims at a known-unbound port so gvisor accepts the
// Write and discards at the local UDP demux — keeps the next stage's
// recv queue free of unsolicited deliveries from this stage's send.
var stageSendDgramDst = netproto.Addr{IP4: loopbackV4, Port: 9999}

func init() { mazhost.PinEntry(MazarinMain, nil) }

const (
	tag       = "[xfertest] "
	patternA  = byte(0xAB)
	patternB  = byte(0xCD)
	targetSym = "linux" // resolvable via sys.GetShepherdByName

	// nonDefaultElfFlags is what the two flag-preserve stages pass as the
	// target's flags: it differs from the caller's own R+W, so a rollback
	// that restores the wrong set shows.
	nonDefaultElfFlags uint32 = 0x7 // PF_R | PF_W | PF_X
)

//go:noinline
func MazarinMain() {
	sys.UartWriteString(tag + "start\n")
	if runSmokeTests() {
		sys.UartWriteString(tag + "PASS all checks done\n")
	} else {
		sys.UartWriteString(tag + "FAIL checks failed; staying alive\n")
	}
	// MUST reach this unconditionally. xfertest can have live clump
	// entries in linux's address space (post-TransferDMAClump) or pages
	// shared into linux (post-ShareNetPageWithClient) at this point. The
	// kernel's CleanupShepherdDMAClumps BuddyFreeTyped's clump pages
	// without consulting PageDescriptor.RefCount, so exiting would yank
	// linux's mappings (use-after-free). Tracked as a separate ticket.
	sys.SetReady(true)
	select {}
}

// runSmokeTests runs every stage and returns true only if every stage passed.
// MazarinMain's keep-alive runs whatever the outcome.
//
// The rule for stages:
//   - every stage is a `func testXxx(...) bool` that prints its own PASS or
//     FAIL line and returns its result;
//   - results are combined as `ok = testXxx() && ok`. A failed stage does not
//     stop the stages after it, and it always turns the final line into FAIL.
//     Do not write `ok = ok && testXxx()`: that skips every stage after the
//     first failure;
//   - do not add a stage without a result: its FAIL line would not reach the
//     final line.
//
// The only early return is the target lookup below: no stage can run without
// the target's SID. It returns false, so the final line is still FAIL.
func runSmokeTests() bool {
	// Wait for the target shepherd to be ready. Without this the smoke test
	// races the launcher; targetSym is a key shepherd brought up early but
	// the user-program group may still beat it on a fast boot.
	if err := sys.WaitForShepherdReady(targetSym, 5); err != nil {
		sys.UartWriteString(tag + "FAIL: " + targetSym + " not ready: " + err.Error() + "\n")
		return false
	}
	targetSID, err := sys.GetShepherdByName(targetSym)
	if err != nil {
		sys.UartWriteString(tag + "FAIL: GetShepherdByName(" + targetSym + "): " + err.Error() + "\n")
		return false
	}
	sys.UartWriteString(tag + "target " + targetSym + " sid=" + sys.Itoa(int64(targetSID)) + "\n")

	// --- Test 0: pipe2 guest round-trip (MAZ-121) ---
	// Proves DoD items 1-3 from the guest side: os.Pipe() -> pipe2(O_CLOEXEC)
	// delegated to the linux shepherd, a byte round-trip through the shared
	// pipe data plane, EOF after the write end closes, and the close-on-exec
	// flag reported on both ends. Prints its own [pipe2test] PASS/FAIL marker.
	ok := testPipe2()

	// --- Test 0b: chdir errno contract through the delegate path (MAZ-206) ---
	// Prints its own [chdirtest] PASS/FAIL marker.
	ok = testChdir() && ok

	// --- MAZ-226 stage: FP/SIMD registers survive preemption, page faults,
	// system calls and signals. Prints its own [fpregs] PASS/FAIL lines. It
	// runs early so that a hang in a later stage cannot hide it.
	ok = testFPRegs() && ok

	// --- MAZ-279 stage: a thread that waits on a deadline is woken. Prints
	// its own [schedtest] PASS/FAIL lines. Early for the same reason.
	ok = testSched(targetSID) && ok

	ok = testTransferDMAClump(targetSID) && ok
	ok = testTransferDMAClumpRollback(targetSID) && ok
	ok = testTransferDMAClumpFlags(targetSID) && ok
	ok = testShareNetPage(targetSID) && ok

	// --- Test 3: NetIPC round-trip against net.elf via NetClient ---
	ok = testNetClient() && ok

	// MAZ-49 end-to-end: GET / against example.com via the protocol-http
	// shepherd. Uses its own mazarin/httpclient (it does not share
	// testNetClient's NetClient) on a dedicated response ring, so it runs
	// even when the NetClient could not be set up.
	ok = testHttpsExample() && ok

	ok = testTransferPagesRollback(targetSID) && ok
	ok = testTransferPagesMultiChunk(targetSID) && ok
	ok = testTransferPagesFlags(targetSID) && ok

	// --- MAZ-204 stage: block/wake stress ---
	// Drive thousands of delegate block/wake cycles from two goroutines, each
	// on its own kernel thread. Each pipe write or read is a delegate
	// round-trip that blocks the calling thread. On the one CPU the machine
	// runs on, the two threads never run at the same moment; see the stage
	// for what that leaves untested.
	ok = testBlockWakeStress() && ok

	// --- Final stage: console-backpressure survival (MAZ-193) ---
	// Runs LAST so a machine wedge here cannot mask the stages above.
	// A live FAIL (hdrops==0, short-circuited flood) turns the final line
	// into FAIL like any other stage. Its other failure is machine death:
	// then neither this stage's PASS nor the final line prints, and
	// boot-grade reports both markers missing (plus E:00 in serial).
	ok = testConsoleBackpressure() && ok
	return ok
}

// testTransferDMAClump is Test 1: SyscallTransferDMAClump hands one clump to
// the target.
func testTransferDMAClump(targetSID int) bool {
	clump1, err := mem.AllocContiguous(4096)
	if err != nil {
		sys.UartWriteString(tag + "FAIL: AllocContiguous#1: " + err.Error() + "\n")
		return false
	}
	for i := range clump1.Buf {
		clump1.Buf[i] = patternA
	}
	dstVA, err := sys.TransferDMAClump(targetSID, clump1.Addr, 0)
	if err != nil {
		sys.UartWriteString(tag + "FAIL: TransferDMAClump: " + err.Error() + "\n")
		return false
	}
	if dstVA == 0 {
		sys.UartWriteString(tag + "FAIL: TransferDMAClump returned VA=0\n")
		return false
	}
	sys.UartWriteString(tag + "PASS TransferDMAClump dstVA=0x" + sys.Hex64(uint64(dstVA)) + "\n")
	return true
}

// testTransferDMAClumpRollback is Test 1b: TransferDMAClump rollback on
// MapPageInProcess failure.
func testTransferDMAClumpRollback(targetSID int) bool {
	// Arm a one-shot MapPageInProcess failure via the kernel debug knob,
	// then attempt a transfer that must fail mid-Pass-2 and roll back. The
	// rollback restores caller ownership + mapping; the source clump entry
	// stays intact, so CleanupShepherdDMAClumps remains safe on caller exit.
	clumpRB, err := mem.AllocContiguous(4096)
	if err != nil {
		sys.UartWriteString(tag + "FAIL: AllocContiguous#1b: " + err.Error() + "\n")
		return false
	}
	for i := range clumpRB.Buf {
		clumpRB.Buf[i] = patternA
	}
	sys.SetMapFailInjection(true)
	_, rbErr := sys.TransferDMAClump(targetSID, clumpRB.Addr, 0)
	sys.SetMapFailInjection(false)
	if rbErr == nil {
		sys.UartWriteString(tag + "FAIL: rollback test — TransferDMAClump should have returned ENOMEM (got nil)\n")
		return false
	}
	if rbErr != syscall.ENOMEM {
		sys.UartWriteString(tag + "FAIL: rollback test — expected ENOMEM, got: " + rbErr.Error() + "\n")
		return false
	}
	// Caller-side rollback verification: clump page is remapped and readable,
	// and the pattern we wrote pre-transfer is intact (page wasn't zeroed or
	// replaced during the transfer→rollback round-trip).
	if clumpRB.Buf[0] != patternA {
		sys.UartWriteString(tag + "FAIL: rollback test — source page content corrupted (got 0x" +
			sys.Hex64(uint64(clumpRB.Buf[0])) + ")\n")
		return false
	}
	sys.UartWriteString(tag + "PASS TransferDMAClump rollback on MapPageInProcess failure\n")
	return true
}

// testTransferDMAClumpFlags is Test 1c: TransferDMAClump rollback preserves
// the caller's PTE flags (MAZ-39).
func testTransferDMAClumpFlags(targetSID int) bool {
	// Pass a non-default elfFlags to the syscall (R+W+X = 7). With the buggy
	// rollback this would restore the caller's mapping using elfFlags=7
	// (mismatch with the caller's pre-transfer R+W = 6). With the fix, rollback
	// uses origFlags captured in Pass 1 and the caller's mapping comes back
	// with exactly its pre-transfer flags.
	clumpFlags, err := mem.AllocContiguous(4096)
	if err != nil {
		sys.UartWriteString(tag + "FAIL: AllocContiguous#1c: " + err.Error() + "\n")
		return false
	}
	for i := range clumpFlags.Buf {
		clumpFlags.Buf[i] = patternA
	}
	flagsBefore := sys.GetPTEFlags(clumpFlags.Addr)
	if flagsBefore == 0 {
		sys.UartWriteString(tag + "FAIL: flag-preserve test — caller page unmapped before transfer\n")
		return false
	}
	sys.SetMapFailInjection(true)
	_, fpErr := sys.TransferDMAClump(targetSID, clumpFlags.Addr, nonDefaultElfFlags)
	sys.SetMapFailInjection(false)
	if fpErr == nil {
		sys.UartWriteString(tag + "FAIL: flag-preserve test — TransferDMAClump should have returned ENOMEM (got nil)\n")
		return false
	}
	if fpErr != syscall.ENOMEM {
		sys.UartWriteString(tag + "FAIL: flag-preserve test — expected ENOMEM, got: " + fpErr.Error() + "\n")
		return false
	}
	flagsAfter := sys.GetPTEFlags(clumpFlags.Addr)
	if flagsAfter != flagsBefore {
		sys.UartWriteString(tag + "FAIL: flag-preserve test — caller flags drifted: before=0x" +
			sys.Hex64(uint64(flagsBefore)) + " after=0x" + sys.Hex64(uint64(flagsAfter)) +
			" (expected rollback to restore pre-transfer flags, not elfFlags=0x7)\n")
		return false
	}
	if clumpFlags.Buf[0] != patternA {
		sys.UartWriteString(tag + "FAIL: flag-preserve test — page contents corrupted (got 0x" +
			sys.Hex64(uint64(clumpFlags.Buf[0])) + ")\n")
		return false
	}
	sys.UartWriteString(tag + "PASS TransferDMAClump rollback preserves caller PTE flags (flags=0x" +
		sys.Hex64(uint64(flagsBefore)) + ")\n")
	return true
}

// testShareNetPage is Test 2: SyscallShareNetPageWithClient.
func testShareNetPage(targetSID int) bool {
	clump2, err := mem.AllocContiguous(4096)
	if err != nil {
		sys.UartWriteString(tag + "FAIL: AllocContiguous#2: " + err.Error() + "\n")
		return false
	}
	for i := range clump2.Buf {
		clump2.Buf[i] = patternB
	}
	clientVA, err := sys.ShareNetPageWithClient(targetSID, clump2.Addr, 0)
	if err != nil {
		sys.UartWriteString(tag + "FAIL: ShareNetPageWithClient: " + err.Error() + "\n")
		return false
	}
	if clientVA == 0 {
		sys.UartWriteString(tag + "FAIL: ShareNetPageWithClient returned VA=0\n")
		return false
	}
	sys.UartWriteString(tag + "PASS ShareNetPageWithClient clientVA=0x" + sys.Hex64(uint64(clientVA)) + "\n")
	return true
}

// testTransferPagesRollback is Test 4: TransferPages partial-failure rollback
// (MAZ-37).
func testTransferPagesRollback(targetSID int) bool {
	// Allocate caller-owned pages, arm a one-shot MapPageInProcess failure,
	// call sys.TransferPages, expect ENOMEM, then VERIFY THE SOURCE PAGES ARE
	// STILL READABLE post-call. Without rollback, the forward Pass-2 unmap
	// drops the caller's mapping before the failing map call, so reading
	// pagesTP[0] page-faults xfertest and the PASS line never prints.
	pagesTP, allocErr := mem.AllocPagesSlice(2, mem.PageShared)
	if allocErr != nil {
		sys.UartWriteString(tag + "FAIL: AllocPagesSlice#TP: " + allocErr.Error() + "\n")
		return false
	}
	for i := range pagesTP {
		pagesTP[i] = patternA
	}
	tpSourceVA := uintptr(unsafe.Pointer(&pagesTP[0]))
	sys.SetMapFailInjection(true)
	_, tpErr := sys.TransferPages(int(targetSID), tpSourceVA, 2, 0)
	sys.SetMapFailInjection(false)
	if tpErr == nil {
		sys.UartWriteString(tag + "FAIL: TransferPages rollback — should have returned ENOMEM (got nil)\n")
		return false
	}
	if tpErr != syscall.ENOMEM {
		sys.UartWriteString(tag + "FAIL: TransferPages rollback — expected ENOMEM, got: " + tpErr.Error() + "\n")
		return false
	}
	// Without rollback the next read crashes xfertest; with it the mapping
	// is back and the pattern survives.
	if pagesTP[0] != patternA {
		sys.UartWriteString(tag + "FAIL: TransferPages rollback — source page contents corrupted (got 0x" +
			sys.Hex64(uint64(pagesTP[0])) + ")\n")
		return false
	}
	sys.UartWriteString(tag + "PASS TransferPages rollback on MapPageInProcess failure\n")
	return true
}

// testTransferPagesMultiChunk is Test 4b: TransferPages MULTI-CHUNK rollback.
func testTransferPagesMultiChunk(targetSID int) bool {
	// Allocate transferChunkPages+8 = 4104 caller-owned pages (slightly larger
	// than one kernel chunk so we exercise cross-chunk rollback). Arm
	// SetMapFailAfter(4097) so the first 4096 forward maps (all of chunk 0)
	// succeed, then call #4097 — chunk 1's first map — fails. Verify ENOMEM
	// AND that EVERY page survived the rollback (cross-chunk walk-back must
	// restore caller mappings for chunk 0's entire contents in addition to
	// chunk 1's prefix).
	//
	// 4097 is hardcoded against kmazarin/ksyscall/share_pages.go's
	// transferChunkPages = 4096. If that constant changes, this number must
	// change too. Documented here so the linkage is discoverable.
	const tpMultiPages = 4104
	pagesTP2, allocErr2 := mem.AllocPagesSlice(tpMultiPages, mem.PageShared)
	if allocErr2 != nil {
		sys.UartWriteString(tag + "FAIL: AllocPagesSlice#TP2: " + allocErr2.Error() + "\n")
		return false
	}
	for i := range pagesTP2 {
		pagesTP2[i] = patternB
	}
	tpSourceVA2 := uintptr(unsafe.Pointer(&pagesTP2[0]))
	sys.SetMapFailAfter(4097)
	_, tpErr2 := sys.TransferPages(int(targetSID), tpSourceVA2, tpMultiPages, 0)
	sys.SetMapFailAfter(-1) // explicit disarm (also clears any residual)
	if tpErr2 == nil {
		sys.UartWriteString(tag + "FAIL: TransferPages multi-chunk rollback — should have returned ENOMEM (got nil)\n")
		return false
	}
	if tpErr2 != syscall.ENOMEM {
		sys.UartWriteString(tag + "FAIL: TransferPages multi-chunk rollback — expected ENOMEM, got: " + tpErr2.Error() + "\n")
		return false
	}
	// Spot-check the first byte of every page. If cross-chunk rollback worked,
	// every page should still show patternB. A FAIL here would mean either a
	// chunk-0 page wasn't rolled back (cross-chunk walk-back broken) or a
	// chunk-1 prefix page wasn't restored (per-chunk-prefix rollback broken).
	for i := 0; i < tpMultiPages; i++ {
		if pagesTP2[i*4096] != patternB {
			sys.UartWriteString(tag + "FAIL: TransferPages multi-chunk rollback — page " +
				sys.Itoa(int64(i)) + " corrupted (got 0x" + sys.Hex64(uint64(pagesTP2[i*4096])) + ")\n")
			return false
		}
	}
	sys.UartWriteString(tag + "PASS TransferPages multi-chunk rollback (chunks restored)\n")
	return true
}

// testTransferPagesFlags is Test 4c: TransferPages rollback preserves the
// caller's PTE flags (MAZ-39).
func testTransferPagesFlags(targetSID int) bool {
	// Sibling to Test 1c, exercising SyscallTransferPages's two rollback paths
	// (transferPagesChunkInner Pass-2 prefix rollback AND
	// rollbackPagesChunkInner cross-chunk rollback). Same shape: pass a
	// non-default elfFlags to the syscall, arm injection, expect ENOMEM,
	// verify caller's PTE flags are restored to their pre-transfer value (R+W)
	// rather than the target's elfFlags (R+W+X).
	//
	// Use 2 pages: one-chunk rollback. tpMultiPages would also work but adds
	// cost without testing anything new about the flag-preservation contract
	// — the same origFlags slice feeds both rollback walks.
	pagesFP, allocErrFP := mem.AllocPagesSlice(2, mem.PageShared)
	if allocErrFP != nil {
		sys.UartWriteString(tag + "FAIL: AllocPagesSlice#FP: " + allocErrFP.Error() + "\n")
		return false
	}
	for i := range pagesFP {
		pagesFP[i] = patternA
	}
	fpSourceVA := uintptr(unsafe.Pointer(&pagesFP[0]))
	fpFlagsBefore := sys.GetPTEFlags(fpSourceVA)
	if fpFlagsBefore == 0 {
		sys.UartWriteString(tag + "FAIL: TransferPages flag-preserve — caller page unmapped before transfer\n")
		return false
	}
	sys.SetMapFailInjection(true)
	_, fpTpErr := sys.TransferPages(int(targetSID), fpSourceVA, 2, nonDefaultElfFlags)
	sys.SetMapFailInjection(false)
	if fpTpErr == nil {
		sys.UartWriteString(tag + "FAIL: TransferPages flag-preserve — should have returned ENOMEM (got nil)\n")
		return false
	}
	if fpTpErr != syscall.ENOMEM {
		sys.UartWriteString(tag + "FAIL: TransferPages flag-preserve — expected ENOMEM, got: " + fpTpErr.Error() + "\n")
		return false
	}
	fpFlagsAfter := sys.GetPTEFlags(fpSourceVA)
	if fpFlagsAfter != fpFlagsBefore {
		sys.UartWriteString(tag + "FAIL: TransferPages flag-preserve — caller flags drifted: before=0x" +
			sys.Hex64(uint64(fpFlagsBefore)) + " after=0x" + sys.Hex64(uint64(fpFlagsAfter)) +
			" (expected rollback to restore pre-transfer flags, not elfFlags=0x7)\n")
		return false
	}
	if pagesFP[0] != patternA {
		sys.UartWriteString(tag + "FAIL: TransferPages flag-preserve — page contents corrupted (got 0x" +
			sys.Hex64(uint64(pagesFP[0])) + ")\n")
		return false
	}
	sys.UartWriteString(tag + "PASS TransferPages rollback preserves caller PTE flags (flags=0x" +
		sys.Hex64(uint64(fpFlagsBefore)) + ")\n")
	return true
}

func main() { MazarinMain() }

// consTag is the marker prefix for the console-backpressure stage.
const consTag = "[constest] "

// floodCalls × floodPerCall sizes the console flood: each call makes the
// kernel klog.Errf ~800 bytes from inside the SVC handler — more than
// topHalfUartRing holds (508 one-byte events) — so once the linux
// shepherd's drain lags, pushStringFull hits ring-full IN HANDLER CONTEXT
// and parks via YieldToReadyThread. 150 calls × up to 10ms park budget
// bounds the stage at ~1.5s worst case.
const (
	floodCalls   = 150
	floodPerCall = 8
)

// testConsoleBackpressure forces the kernel console into sustained
// backpressure from syscall-handler context (MAZ-193 red test).
//
// Pre-MAZ-193, a ring-full push from handler context PARKED via
// YieldToReadyThread with a hardcoded SPSR/SP: the mislabeled resume
// landed handler code at EL1t on an SP_EL0 alias of the exception stack
// and the machine died with `E:00 EL=1` (so this stage's PASS never
// printed — 3/3 boots in the red run). With only the truthful-PSTATE
// half of the fix, the park instead strands the calling thread forever
// (this stage hangs after "start" — observed 3/3 in the first green
// attempt), because a suspended mid-handler frame on the shared
// exception stack cannot be legally resumed. The complete fix refuses
// to park from handler context and DROPS instead, so a fixed kernel
// survives the flood with a nonzero handler-context drop count.
//
// PASS therefore requires the drop path to have actually been ENTERED
// (handler-drop delta > 0, via sys.HandlerCtxDropCount) — survival alone
// is not proof the path under test ran (the drain could outpace the
// flood). Park count is reported for visibility but not asserted:
// legitimate thread-0 (EL1t) parks may or may not occur during the run.
func testConsoleBackpressure() bool {
	// ARM64-only: the hdrops>0 assertion is unsatisfiable on amd64 by
	// construction (inHandlerContextASM returns 0 there — handler chains
	// are resumable via the MAZ-136 rotation cursors, so the drop branch
	// never runs). Skip rather than fail if this binary is ever bundled
	// into an amd64 image.
	if runtime.GOARCH != "arm64" {
		sys.UartWriteString(consTag + "SKIP: handler-context drops are arm64-only\n")
		return true
	}
	sys.UartWriteString(consTag + "start\n")
	parks0 := sys.RingPushParkCount()
	hdrops0 := sys.HandlerCtxDropCount()
	lines := int64(0)
	for i := 0; i < floodCalls; i++ {
		lines += sys.ConsoleFloodTest(floodPerCall)
	}
	if lines != floodCalls*floodPerCall {
		sys.UartWriteString(consTag + "FAIL: flood short-circuited: lines=" +
			sys.Itoa(lines) + " want=" + sys.Itoa(floodCalls*floodPerCall) + "\n")
		return false
	}
	hdrops := sys.HandlerCtxDropCount() - hdrops0
	if hdrops == 0 {
		sys.UartWriteString(consTag + "FAIL: handler-context backpressure path never exercised\n")
		return false
	}
	// Liveness probe: a syscall that must round-trip if the kernel is sane.
	if _, err := sys.GetShepherdByName(targetSym); err != nil {
		sys.UartWriteString(consTag + "FAIL: post-flood liveness: " + err.Error() + "\n")
		return false
	}
	parks := sys.RingPushParkCount() - parks0
	sys.UartWriteString(consTag + "PASS survived console backpressure (hdrops=" +
		sys.Itoa(int64(hdrops)) + " parks=" + sys.Itoa(int64(parks)) + ")\n")
	return true
}

// bwTag is the marker prefix for the MAZ-204 block/wake stress stage.
const bwTag = "[bwstress] "

// bwRounds is the number of write+read delegate round-trips per goroutine.
const bwRounds = 5000

// bwStallLimit is how long the stage waits without either side completing a
// round before it gives up. It is a limit on NO PROGRESS, not on the whole
// stage: a loaded machine that is still moving bytes is not failed, and a
// lost wake (MAZ-279), which stops both sides for good, is.
const bwStallLimit = 15 * time.Second

// testBlockWakeStress drives thousands of delegate block/wake cycles from
// two concurrent goroutines. Each pipe write or read is a full delegate
// round-trip that blocks the calling thread (ThreadBlockedDelegate → wake →
// save context). Each goroutine is locked to its own kernel thread.
//
// What it proves today: 10,000 blocking delegate calls from two threads all
// return (no lost wake, no hang).
//
// What it was written for and does NOT reach today is the publish→save race
// (MAZ-204): a thread marks itself blocked, and its wake arrives before its
// context has been saved. The kernel parks such a wake, applies it after the
// save and counts it (applyParkedWake). The machine runs on one CPU
// (secondary CPUs are never started), and the window lies inside the
// system-call handler, where the timer does not preempt. The wake of a
// delegate call comes from the linux shepherd, which cannot run on that CPU
// before this thread has switched away, that is, after the save. So no wake
// can land in the window. Measured for MAZ-277: the count for this shepherd
// rose by 0 during this stage in every boot looked at (10 on ARM64, 3 on
// amd64), while [schedtest]'s short sleeps, whose own deadline can expire
// inside the window, raised the machine-wide count by about 800.
//
// The stage therefore prints the count and does not assert on it: requiring
// it to be above 0 would fail every boot, and running more rounds until one
// is seen would never end. When a second CPU runs, the printed value shows
// whether the race is reached, and the assertion can be added then.
//
// The two sides depend on each other: when one stops, the other blocks on
// the pipe (the reader on an empty one, the writer on a full one) and never
// returns. So the stage does not wait for them unconditionally: it watches
// the two round counters and fails when neither has moved for bwStallLimit,
// naming the side that stopped and its round. The stuck goroutines are left
// behind on their locked threads; the stages after this one still run.
//
// What this cannot catch: a stop of the whole Go runtime of this process.
// The watch below is a goroutine like the two sides and needs a P to run. In
// the hang MAZ-279 was opened for, sysmon had gone to sleep for good, the P
// stayed with the reader's blocked read, and no goroutine ran again: this
// loop would not have run either. The [schedtest] stage before this one
// tests that cause directly.
func testBlockWakeStress() bool {
	r, w, err := os.Pipe()
	if err != nil {
		sys.UartWriteString(bwTag + "FAIL: os.Pipe: " + err.Error() + "\n")
		return false
	}
	defer r.Close()
	defer w.Close()

	parked0 := sys.ParkedWakeCount()

	// Rounds completed by each side, and whether it has returned.
	var wRound, rRound atomic.Int64
	var wDone, rDone atomic.Bool

	// Channel to collect goroutine results.
	done := make(chan bool, 2)

	// Writer goroutine: rapid small writes.
	go func() {
		runtime.LockOSThread()
		defer wDone.Store(true)
		buf := []byte{0x42}
		for i := 0; i < bwRounds; i++ {
			if _, err := w.Write(buf); err != nil {
				sys.UartWriteString(bwTag + "FAIL: write round " + sys.Itoa(int64(i)) + ": " + err.Error() + "\n")
				done <- false
				return
			}
			wRound.Store(int64(i + 1))
		}
		done <- true
	}()

	// Reader goroutine: rapid small reads.
	go func() {
		runtime.LockOSThread()
		defer rDone.Store(true)
		buf := make([]byte, 1)
		for i := 0; i < bwRounds; i++ {
			if _, err := r.Read(buf); err != nil {
				sys.UartWriteString(bwTag + "FAIL: read round " + sys.Itoa(int64(i)) + ": " + err.Error() + "\n")
				done <- false
				return
			}
			rRound.Store(int64(i + 1))
		}
		done <- true
	}()

	ok := true
	lastW, lastR := int64(0), int64(0)
	lastMove := time.Now()
	tick := time.NewTicker(time.Second)
	defer tick.Stop()
	for got := 0; got < 2; {
		select {
		case res := <-done:
			ok = res && ok
			got++
		case <-tick.C:
			cw, cr := wRound.Load(), rRound.Load()
			if cw != lastW || cr != lastR {
				lastW, lastR = cw, cr
				lastMove = time.Now()
				continue
			}
			if time.Since(lastMove) < bwStallLimit {
				continue
			}
			sys.UartWriteString(bwTag + "FAIL: no progress for " +
				sys.Itoa(int64(bwStallLimit/time.Second)) + "s: " +
				bwSide("writer", &wDone, cw) + ", " + bwSide("reader", &rDone, cr) + "\n")
			return false
		}
	}
	if !ok {
		return false
	}

	parked := sys.ParkedWakeCount() - parked0
	sys.UartWriteString(bwTag + "PASS " + sys.Itoa(int64(bwRounds)) +
		" write+read delegate round-trips (parked wakes=" + sys.Itoa(int64(parked)) + ")\n")
	return true
}

// bwSide describes one side of the stalled stage for the FAIL line: whether
// it returned, and otherwise the round it is stuck in (rounds count from 0,
// so a side that completed n rounds is stuck in round n).
func bwSide(name string, finished *atomic.Bool, completed int64) string {
	if finished.Load() {
		return name + " finished (" + sys.Itoa(completed) + " rounds)"
	}
	return name + " stopped in round " + sys.Itoa(completed) + " of " + sys.Itoa(int64(bwRounds))
}

// chdirTag is the marker prefix for the MAZ-206 chdir errno stage.
const chdirTag = "[chdirtest] "

// testChdir drives chdir(2) through the kernel delegate path to the linux
// shepherd's sysChdir and checks the stock Linux errno for each shape of
// path: empty → ENOENT, missing → ENOENT, a regular file → ENOTDIR, a real
// directory → success with getcwd reporting it. The expected errnos are the
// Linux ABI contract, not whatever the handler happens to return.
func testChdir() bool {
	dir := "/tmp/xfertest-chdir"
	file := dir + "/file"
	if err := os.MkdirAll(dir, 0o700); err != nil {
		sys.UartWriteString(chdirTag + "FAIL: setup mkdir: " + err.Error() + "\n")
		return false
	}
	if err := os.WriteFile(file, []byte("x"), 0o600); err != nil {
		sys.UartWriteString(chdirTag + "FAIL: setup write: " + err.Error() + "\n")
		return false
	}
	orig, err := os.Getwd()
	if err != nil {
		sys.UartWriteString(chdirTag + "FAIL: getwd: " + err.Error() + "\n")
		return false
	}
	defer syscall.Chdir(orig)

	cases := []struct {
		path string
		want error // nil = success
	}{
		{"", syscall.ENOENT},
		{dir + "/missing", syscall.ENOENT},
		{file, syscall.ENOTDIR},
		{dir, nil},
	}
	ok := true
	for _, c := range cases {
		err := syscall.Chdir(c.path)
		if err != c.want {
			got, want := "ok", "ok"
			if err != nil {
				got = err.Error()
			}
			if c.want != nil {
				want = c.want.Error()
			}
			sys.UartWriteString(chdirTag + "FAIL: chdir(\"" + c.path + "\") = " + got + ", want " + want + "\n")
			ok = false
		}
	}
	if wd, err := os.Getwd(); err != nil || wd != dir {
		sys.UartWriteString(chdirTag + "FAIL: getwd after chdir(" + dir + ") = \"" + wd + "\"\n")
		ok = false
	}
	// chdir(NULL): the kernel sends no data page, which sysChdir must tell
	// apart from "" (a zero-length page) and answer EFAULT.
	if _, _, errno := syscall.Syscall(syscall.SYS_CHDIR, 0, 0, 0); errno != syscall.EFAULT {
		sys.UartWriteString(chdirTag + "FAIL: chdir(NULL) errno=" + sys.Itoa(int64(errno)) + ", want EFAULT\n")
		ok = false
	}
	if ok {
		sys.UartWriteString(chdirTag + "PASS empty/missing/file/dir/NULL errno contract\n")
	}
	return ok
}

// pipeTag is the deterministic marker prefix the pipe2 guest stage prints.
// One [pipe2test] PASS line on success; [pipe2test] FAIL <reason> otherwise.
const pipeTag = "[pipe2test] "

// fdCloexec reports whether F_GETFD says the close-on-exec bit is set on fd.
// fcntl(F_GETFD) is delegated to the linux shepherd (MAZ-119).
func fdCloexec(fd uintptr) (set bool, errno syscall.Errno) {
	r, _, errno := syscall.Syscall(syscall.SYS_FCNTL, fd, uintptr(syscall.F_GETFD), 0)
	if errno != 0 {
		return false, errno
	}
	return r&uintptr(syscall.FD_CLOEXEC) != 0, 0
}

// testPipe2 proves the MAZ-121 DoD from the guest side: os.Pipe() round-trips
// bytes through the linux shepherd's pipe data plane, the read end sees EOF
// once the write end closes, and O_CLOEXEC is reported on both ends.
//
// os.Pipe() emits pipe2(p, O_CLOEXEC) (syscall 59 on arm64 / 293 on amd64),
// which the kernel translates to sysid.Pipe2 and delegates to the linux
// shepherd; the two fds it returns live in this guest's per-SID fd table over
// there, so the subsequent write/read/close on them delegate back to the same
// shepherd and hit the same shared pipe.End. The byte plane uses raw
// syscall.Write/Read on the *os.File fds to stay single-threaded and
// deterministic (write fully before reading; close before the EOF read), which
// avoids the runtime poller and never parks the lone calling thread.
func testPipe2() bool {
	r, w, err := os.Pipe()
	if err != nil {
		sys.UartWriteString(pipeTag + "FAIL os.Pipe: " + err.Error() + "\n")
		return false
	}
	rfd := r.Fd()
	wfd := w.Fd()

	// (DoD 3) O_CLOEXEC is set on both ends — os.Pipe passes O_CLOEXEC. An
	// fcntl(F_GETFD) that fails is a FAIL too: skipping the check then would
	// let a broken F_GETFD delegation remove it without a trace.
	for _, end := range []struct {
		name string
		fd   uintptr
	}{{"read", rfd}, {"write", wfd}} {
		set, errno := fdCloexec(end.fd)
		if errno != 0 {
			sys.UartWriteString(pipeTag + "FAIL fcntl(F_GETFD) on the " + end.name + " end: " + errno.Error() + "\n")
			return false
		}
		if !set {
			sys.UartWriteString(pipeTag + "FAIL cloexec not set on the " + end.name + " end\n")
			return false
		}
	}

	// (DoD 1) Write a known sequence to the write end, read it back from the
	// read end, assert identical bytes in the same order.
	want := []byte("MAZ-121 pipe2 round-trip\x00\x01\x02\xff")
	n, werr := syscall.Write(int(wfd), want)
	if werr != nil {
		sys.UartWriteString(pipeTag + "FAIL write: " + werr.Error() + "\n")
		return false
	}
	if n != len(want) {
		sys.UartWriteString(pipeTag + "FAIL short write: " + sys.Itoa(int64(n)) +
			"/" + sys.Itoa(int64(len(want))) + "\n")
		return false
	}
	got := make([]byte, len(want))
	rn, rerr := syscall.Read(int(rfd), got)
	if rerr != nil {
		sys.UartWriteString(pipeTag + "FAIL read: " + rerr.Error() + "\n")
		return false
	}
	if rn != len(want) || !bytes.Equal(got[:rn], want) {
		sys.UartWriteString(pipeTag + "FAIL bytes mismatch: read " +
			sys.Itoa(int64(rn)) + " of " + sys.Itoa(int64(len(want))) + "\n")
		return false
	}

	// (DoD 2) Close the write end; the next read on the drained pipe must
	// return EOF (0 bytes, no error) — the signal os/exec relies on.
	if cerr := w.Close(); cerr != nil {
		sys.UartWriteString(pipeTag + "FAIL close write end: " + cerr.Error() + "\n")
		return false
	}
	eof := make([]byte, 8)
	en, eerr := syscall.Read(int(rfd), eof)
	if eerr != nil {
		sys.UartWriteString(pipeTag + "FAIL read after close: " + eerr.Error() + "\n")
		return false
	}
	if en != 0 {
		sys.UartWriteString(pipeTag + "FAIL expected EOF (0), got " + sys.Itoa(int64(en)) + " bytes\n")
		return false
	}
	_ = r.Close()

	sys.UartWriteString(pipeTag + "PASS\n")
	return true
}

// testNetClient drives the Phase 4 NetClient against net.elf and prints
// PASS/FAIL per stage. NetClient's pending-map handles ReqID matching;
// stages just call ergonomic methods. If the NetClient cannot be set up, the
// stages that need it do not run and the result is false.
func testNetClient() bool {
	if err := sys.WaitForShepherdReady("net", 5); err != nil {
		sys.UartWriteString(tag + "FAIL: net not ready: " + err.Error() + "\n")
		return false
	}
	netSID, err := sys.GetShepherdByName("net")
	if err != nil {
		sys.UartWriteString(tag + "FAIL: GetShepherdByName(net): " + err.Error() + "\n")
		return false
	}

	nc := netclient.New(netSID)
	disp := uring.NewDispatcher()
	disp.OnFunc(ipc.ProtoNetIPCResp, netclient.DecodeAny, nc.HandleResp)
	disp.Start()

	if err := nc.Connect(0, 0); err != nil {
		sys.UartWriteString(tag + "FAIL: Connect: " + err.Error() + "\n")
		return false
	}
	sys.UartWriteString(tag + "PASS NetIPCConnect netSID=" + sys.Itoa(int64(netSID)) + "\n")

	// The three stages below share nc and its dispatcher: a second
	// NetClient on the same uring races for response delivery and times
	// out on Connect.
	ok := testNetClientUDP(nc)
	ok = testNetClientTCP(nc) && ok
	ok = testRealTCPExample(nc) && ok
	return ok
}

// testNetClientUDP binds three UDP sockets and round-trips datagrams through
// gvisor's loopback and the in-stack echo server. Each step needs the sockets
// of the steps before it, so the first failure ends this stage.
func testNetClientUDP(nc netclient.NetClient) bool {
	connA, portA, err := nc.BindUDP([4]byte{}, 0)
	if err != nil {
		sys.UartWriteString(tag + "FAIL: BindUDP A: " + err.Error() + "\n")
		return false
	}
	sys.UartWriteString(tag + "PASS NetIPCBindUDP connID=" + sys.Itoa(int64(connA)) +
		" port=" + sys.Itoa(int64(portA)) + "\n")

	if err := nc.SendTo(connA, stageSendDgramDst, []byte("xfertest sendto")); err != nil {
		sys.UartWriteString(tag + "FAIL: SendTo (no-listener): " + err.Error() + "\n")
		return false
	}
	sys.UartWriteString(tag + "PASS NetIPCSendDgram connID=" + sys.Itoa(int64(connA)) + "\n")

	connB, portB, err := nc.BindUDP([4]byte{}, 0)
	if err != nil {
		sys.UartWriteString(tag + "FAIL: BindUDP B: " + err.Error() + "\n")
		return false
	}
	sys.UartWriteString(tag + "PASS NetIPCBindUDP connID=" + sys.Itoa(int64(connB)) +
		" port=" + sys.Itoa(int64(portB)) + "\n")

	if !udpRoundTrip(nc, "RecvDgram", connA,
		netproto.Addr{IP4: loopbackV4, Port: portB}, connB, portA, 24, 'R') {
		return false
	}

	connC, _, err := nc.BindUDP([4]byte{}, 0)
	if err != nil {
		sys.UartWriteString(tag + "FAIL: BindUDP C: " + err.Error() + "\n")
		return false
	}
	sys.UartWriteString(tag + "PASS NetIPCBindUDP connID=" + sys.Itoa(int64(connC)) + "\n")
	const echoPort uint16 = 7
	if !udpRoundTrip(nc, "UDPEcho", connC,
		netproto.Addr{IP4: loopbackV4, Port: echoPort}, connC, echoPort, 32, 'E') {
		return false
	}

	for _, c := range []uint32{connA, connB, connC} {
		if err := nc.Close(c); err != nil {
			sys.UartWriteString(tag + "FAIL: Close connID=" + sys.Itoa(int64(c)) + ": " + err.Error() + "\n")
			return false
		}
		sys.UartWriteString(tag + "PASS NetIPCClose connID=" + sys.Itoa(int64(c)) + "\n")
	}
	return true
}

// tcpEchoRoundTrip drives the full TCP echo exchange and EOF half-close
// on a connected stream. Caller owns the Close. On failure logs FAIL
// via UART and returns false (caller bails out without closing —
// leaks acceptable for a boot smoke test).
func tcpEchoRoundTrip(nc netclient.NetClient, connID uint32) bool {
	streamPayload := []byte("hello tcp echo")
	sent, err := nc.StreamSend(connID, streamPayload)
	if err != nil {
		sys.UartWriteString(tag + "FAIL: StreamSend to echo: " + err.Error() + "\n")
		return false
	}
	if sent != len(streamPayload) {
		sys.UartWriteString(tag + "FAIL: StreamSend short write sent=" +
			sys.Itoa(int64(sent)) + " want=" + sys.Itoa(int64(len(streamPayload))) + "\n")
		return false
	}
	sys.UartWriteString(tag + "PASS NetIPCStreamSend connID=" + sys.Itoa(int64(connID)) +
		" sent=" + sys.Itoa(int64(sent)) + "\n")

	// Drain echo bytes — gvisor on loopback typically delivers the
	// full 14 bytes in one chunk, but loop in case it fragments.
	gotBytes := 0
	for gotBytes < len(streamPayload) {
		chunk, err := nc.ReadStream(connID)
		if err != nil {
			sys.UartWriteString(tag + "FAIL: ReadStream: " + err.Error() + "\n")
			return false
		}
		if chunk.EOF {
			sys.UartWriteString(tag + "FAIL: unexpected EOF before all bytes (got=" +
				sys.Itoa(int64(gotBytes)) + ")\n")
			return false
		}
		payload := chunk.Payload()
		// Bounds-check before indexing streamPayload — a malformed/oversized
		// chunk should fail with FAIL, not panic-on-out-of-bounds.
		if gotBytes+len(payload) > len(streamPayload) {
			sys.UartWriteString(tag + "FAIL: echo payload longer than expected (gotBytes=" +
				sys.Itoa(int64(gotBytes)) + " chunk=" + sys.Itoa(int64(len(payload))) +
				" want=" + sys.Itoa(int64(len(streamPayload))) + ")\n")
			return false
		}
		for i, b := range payload {
			if b != streamPayload[gotBytes+i] {
				sys.UartWriteString(tag + "FAIL: echo mismatch at i=" +
					sys.Itoa(int64(gotBytes+i)) + "\n")
				return false
			}
		}
		gotBytes += len(payload)
		if err := nc.ReleaseRX(connID, chunk.Page); err != nil {
			sys.UartWriteString(tag + "FAIL: ReleaseRX: " + err.Error() + "\n")
			return false
		}
	}
	sys.UartWriteString(tag + "PASS NetIPCStreamRx connID=" + sys.Itoa(int64(connID)) +
		" bytes=" + sys.Itoa(int64(gotBytes)) + "\n")

	// Half-close write side — peer's tcpEchoServe will see EOF and
	// drop its end, sending FIN back so the bridge emits StreamRx EOF.
	if err := nc.Shutdown(connID, netproto.ShutdownWrite); err != nil {
		sys.UartWriteString(tag + "FAIL: Shutdown(Write): " + err.Error() + "\n")
		return false
	}
	sys.UartWriteString(tag + "PASS NetIPCStreamShutdown connID=" + sys.Itoa(int64(connID)) + "\n")

	eof, err := nc.ReadStream(connID)
	if err != nil {
		sys.UartWriteString(tag + "FAIL: ReadStream EOF: " + err.Error() + "\n")
		return false
	}
	if !eof.EOF {
		sys.UartWriteString(tag + "FAIL: expected EOF, got Length=" +
			sys.Itoa(int64(eof.Length)) + "\n")
		return false
	}
	sys.UartWriteString(tag + "PASS NetIPCStreamRx EOF connID=" + sys.Itoa(int64(connID)) + "\n")
	return true
}

// testNetClientTCP exercises the Phase 6 step-3 TCP handshake surface:
// BindTCP+Listen, TCPConnect to the in-stack echo server, and an
// Accept against a self-bound listener (using a goroutine to drive the
// inbound TCPConnect). No data flow yet — that lands in step 4-5.
func testNetClientTCP(nc netclient.NetClient) bool {
	const echoPort uint16 = 7
	const tcpBacklog uint16 = 4

	// Stage A: BindTCP + Listen + Close (listener plumbing).
	listenA, listenPortA, err := nc.BindTCP([4]byte{}, 0)
	if err != nil {
		sys.UartWriteString(tag + "FAIL: BindTCP A: " + err.Error() + "\n")
		return false
	}
	sys.UartWriteString(tag + "PASS NetIPCBindTCP connID=" + sys.Itoa(int64(listenA)) +
		" port=" + sys.Itoa(int64(listenPortA)) + "\n")
	if err := nc.Listen(listenA, tcpBacklog); err != nil {
		sys.UartWriteString(tag + "FAIL: Listen A: " + err.Error() + "\n")
		return false
	}
	sys.UartWriteString(tag + "PASS NetIPCListen connID=" + sys.Itoa(int64(listenA)) + "\n")
	if err := nc.Close(listenA); err != nil {
		sys.UartWriteString(tag + "FAIL: Close listener A: " + err.Error() + "\n")
		return false
	}
	sys.UartWriteString(tag + "PASS NetIPCClose listener connID=" + sys.Itoa(int64(listenA)) + "\n")

	// Stage B: TCPConnect to the in-stack echo server, send a payload,
	// confirm the per-stream send page round-trip lands the bytes in
	// gvisor's send queue (BytesWritten == len(payload)). RX side is
	// not yet exercised here — see the StreamRx round-trip stage.
	echoDst := netproto.Addr{IP4: loopbackV4, Port: echoPort}
	streamB, localPortB, err := nc.TCPConnect([4]byte{}, 0, echoDst)
	if err != nil {
		sys.UartWriteString(tag + "FAIL: TCPConnect to echo: " + err.Error() + "\n")
		return false
	}
	sys.UartWriteString(tag + "PASS NetIPCTCPConnect connID=" + sys.Itoa(int64(streamB)) +
		" localPort=" + sys.Itoa(int64(localPortB)) + "\n")

	if !tcpEchoRoundTrip(nc, streamB) {
		return false
	}

	if err := nc.Close(streamB); err != nil {
		sys.UartWriteString(tag + "FAIL: Close stream B: " + err.Error() + "\n")
		return false
	}
	sys.UartWriteString(tag + "PASS NetIPCClose stream connID=" + sys.Itoa(int64(streamB)) + "\n")

	// Stage C: BindTCP + Listen + concurrent TCPConnect-to-self + Accept.
	listenC, listenPortC, err := nc.BindTCP([4]byte{}, 0)
	if err != nil {
		sys.UartWriteString(tag + "FAIL: BindTCP C: " + err.Error() + "\n")
		return false
	}
	if err := nc.Listen(listenC, tcpBacklog); err != nil {
		sys.UartWriteString(tag + "FAIL: Listen C: " + err.Error() + "\n")
		return false
	}
	sys.UartWriteString(tag + "PASS NetIPCBindTCP+Listen self connID=" + sys.Itoa(int64(listenC)) +
		" port=" + sys.Itoa(int64(listenPortC)) + "\n")

	// Connector goroutine drives the inbound TCPConnect; main path Accepts.
	type connectResult struct {
		connID uint32
		err    error
	}
	resCh := make(chan connectResult, 1)
	go func() {
		dst := netproto.Addr{IP4: loopbackV4, Port: listenPortC}
		cid, _, cerr := nc.TCPConnect([4]byte{}, 0, dst)
		resCh <- connectResult{connID: cid, err: cerr}
	}()

	acceptedID, peer, err := nc.Accept(listenC)
	if err != nil {
		sys.UartWriteString(tag + "FAIL: Accept C: " + err.Error() + "\n")
		return false
	}
	// Bound the wait on the connector goroutine — a wedged TCPConnect
	// would otherwise hang the boot since xfertest is a serial smoke
	// test with no other path to surface failure.
	var cres connectResult
	select {
	case cres = <-resCh:
	case <-time.After(5 * time.Second):
		sys.UartWriteString(tag + "FAIL: connector TCPConnect timeout\n")
		return false
	}
	if cres.err != nil {
		sys.UartWriteString(tag + "FAIL: connector TCPConnect: " + cres.err.Error() + "\n")
		return false
	}
	sys.UartWriteString(tag + "PASS NetIPCAccept connID=" + sys.Itoa(int64(acceptedID)) +
		" peer.port=" + sys.Itoa(int64(peer.Port)) +
		" connector.connID=" + sys.Itoa(int64(cres.connID)) + "\n")

	for _, c := range []uint32{listenC, acceptedID, cres.connID} {
		if err := nc.Close(c); err != nil {
			sys.UartWriteString(tag + "FAIL: Close TCP connID=" + sys.Itoa(int64(c)) + ": " + err.Error() + "\n")
			return false
		}
	}
	sys.UartWriteString(tag + "PASS NetIPC TCP self-accept teardown\n")
	return true
}

// udpRoundTrip sends a patterned payload via nc.SendTo and asserts the
// matching RecvDgram arrives on expectRecvConn from expectSrcPort.
// Verifies length, src port, and the byte pattern; releases the loaned
// RX page before returning. ok is the named return so the ReleaseRX
// defer can flip it to false if the release itself errors.
func udpRoundTrip(nc netclient.NetClient, label string, senderConn uint32,
	dst netproto.Addr, expectRecvConn uint32, expectSrcPort uint16,
	payloadSz int, pattern byte) (ok bool) {

	payload := make([]byte, payloadSz)
	for i := range payload {
		payload[i] = pattern + byte(i)
	}
	if err := nc.SendTo(senderConn, dst, payload); err != nil {
		sys.UartWriteString(tag + "FAIL: " + label + " SendTo: " + err.Error() + "\n")
		return false
	}
	rx, err := nc.RecvFrom(expectRecvConn)
	if err != nil {
		sys.UartWriteString(tag + "FAIL: " + label + " RecvFrom: " + err.Error() + "\n")
		return false
	}
	defer func() {
		if relErr := nc.ReleaseRX(expectRecvConn, rx.Page); relErr != nil {
			sys.UartWriteString(tag + "FAIL: " + label + " ReleaseRX: " + relErr.Error() + "\n")
			ok = false
		}
	}()

	if int(rx.Length) != payloadSz {
		sys.UartWriteString(tag + "FAIL: " + label + " wrong Length=" +
			sys.Itoa(int64(rx.Length)) + "\n")
		return false
	}
	if rx.Src.Port != expectSrcPort {
		sys.UartWriteString(tag + "FAIL: " + label + " wrong Src.Port=" +
			sys.Itoa(int64(rx.Src.Port)) + " want=" + sys.Itoa(int64(expectSrcPort)) + "\n")
		return false
	}
	for i, b := range rx.Payload() {
		if b != pattern+byte(i) {
			sys.UartWriteString(tag + "FAIL: " + label + " payload mismatch at i=" +
				sys.Itoa(int64(i)) + " got=" + sys.Itoa(int64(b)) + "\n")
			return false
		}
	}
	sys.UartWriteString(tag + "PASS NetIPC" + label +
		" connID=" + sys.Itoa(int64(expectRecvConn)) +
		" len=" + sys.Itoa(int64(rx.Length)) +
		" srcPort=" + sys.Itoa(int64(rx.Src.Port)) +
		" pageVA=0x" + sys.Hex64(rx.Page) + "\n")
	return true
}

// testRealTCPExample is the MAZ-38 boot-time smoke test for the actual outbound
// data path: NetClient → net.elf → gvisor TX → virtio-net-pci → QEMU SLIRP NAT
// → host network. All other xfertest stages terminate inside gvisor's local
// demux (loopbackV4 = 127.0.0.1); this stage is the only one that exercises
// the device-boundary crossing.
//
// Reuses the caller's NetClient + dispatcher rather than creating its own —
// a second dispatcher on the same uring races for response delivery.
// Returns false on any FAIL, including the timeout.
//
// Wraps the body in a 10-second timeout. If the peer is unreachable (caught
// earlier by netclient's 5s TCPConnect timeout) or hangs mid-response
// (caught here), the FAIL line surfaces and boot continues. The inner
// goroutine is allowed to leak per the package comment's "leaks acceptable
// for a boot smoke test" rule.
//
// TODO: a leaked goroutine could still emit a delayed PASS/FAIL after the
// wrapper has already printed "timed out", causing log-order confusion.
// If this ever surfaces in practice, gate inner emissions on an atomic.Bool
// the wrapper flips when it gives up.
func testRealTCPExample(nc netclient.NetClient) bool {
	done := make(chan bool, 1)
	go func() { done <- runRealTCPExample(nc) }()
	select {
	case ok := <-done:
		return ok
	case <-time.After(10 * time.Second):
		sys.UartWriteString(tag + "FAIL: realTcpExample timed out after 10s (peer hung or SLIRP unreachable)\n")
		return false
	}
}

// runRealTCPExample performs an HTTP/1.1 GET against example.com, validates
// the response (status, body marker, size), prints PASS/FAIL via UART and
// returns whether it passed.
// Invoked inside the goroutine spawned by testRealTCPExample; the parent
// wrapper handles the 10s deadline.
func runRealTCPExample(nc netclient.NetClient) bool {
	// exampleComV4 (declared at top of file) is the Cloudflare anycast
	// pin; example.com moved from Edgecast (93.184.215.14, static) to
	// Cloudflare in early 2026 — IPs rotate more frequently now.
	target := netproto.Addr{IP4: exampleComV4, Port: 80}
	connID, _, err := nc.TCPConnect([4]byte{}, 0, target)
	if err != nil {
		sys.UartWriteString(tag + "FAIL: realTcpExample TCPConnect to example.com: " +
			err.Error() + " — SLIRP unwired, peer unreachable, or IP stale?\n")
		return false
	}

	req := []byte("GET / HTTP/1.1\r\nHost: example.com\r\nConnection: close\r\n\r\n")
	sent, err := nc.StreamSend(connID, req)
	if err != nil {
		sys.UartWriteString(tag + "FAIL: realTcpExample StreamSend: " + err.Error() + "\n")
		return false
	}
	if sent != len(req) {
		sys.UartWriteString(tag + "FAIL: realTcpExample StreamSend short write sent=" +
			sys.Itoa(int64(sent)) + " want=" + sys.Itoa(int64(len(req))) + "\n")
		return false
	}

	// Do NOT half-close the write side. Cloudflare-fronted servers treat the
	// FIN as "client gave up" and may close without responding (verified
	// against example.com 2026-05-21). Connection: close in the request
	// header is contract enough: the server sends the response and then
	// closes, surfacing as a StreamRx EOF on our side.

	// Accumulate response in a fixed-size buffer. example.com is ~830 bytes
	// (Cloudflare-hosted as of 2026-05); 8KB cap bounds boot-time memory and
	// catches a runaway peer.
	const maxResp = 8192
	var buf [maxResp]byte
	n := 0
	for {
		chunk, err := nc.ReadStream(connID)
		if err != nil {
			sys.UartWriteString(tag + "FAIL: realTcpExample ReadStream: " + err.Error() + "\n")
			return false
		}
		if chunk.Length > 0 {
			payload := chunk.Payload()
			cp := len(payload)
			if n+cp > maxResp {
				cp = maxResp - n
			}
			copy(buf[n:n+cp], payload[:cp])
			n += cp
			if err := nc.ReleaseRX(connID, chunk.Page); err != nil {
				sys.UartWriteString(tag + "FAIL: realTcpExample ReleaseRX: " + err.Error() + "\n")
				return false
			}
		}
		if chunk.EOF {
			break
		}
		if n >= maxResp {
			sys.UartWriteString(tag + "FAIL: realTcpExample response exceeded " +
				sys.Itoa(int64(maxResp)) + " bytes (cap reached before EOF)\n")
			return false
		}
	}

	resp := buf[:n]
	httpVersion := ""
	switch {
	case bytes.HasPrefix(resp, []byte("HTTP/1.1 200 ")):
		httpVersion = "HTTP/1.1"
	case bytes.HasPrefix(resp, []byte("HTTP/1.0 200 ")):
		httpVersion = "HTTP/1.0"
	default:
		end := 16
		if end > n {
			end = n
		}
		sys.UartWriteString(tag + "FAIL: realTcpExample response prefix mismatch (got: " +
			string(resp[:end]) + ")\n")
		return false
	}
	if !bytes.Contains(resp, []byte("Example Domain")) {
		sys.UartWriteString(tag + "FAIL: realTcpExample response missing 'Example Domain' marker (bytes=" +
			sys.Itoa(int64(n)) + ")\n")
		return false
	}
	if n < 500 {
		sys.UartWriteString(tag + "FAIL: realTcpExample response too small bytes=" +
			sys.Itoa(int64(n)) + " (want >=500)\n")
		return false
	}

	if err := nc.Close(connID); err != nil {
		sys.UartWriteString(tag + "FAIL: realTcpExample Close: " + err.Error() + "\n")
		return false
	}

	sys.UartWriteString(tag + "PASS realTcpExample bytes=" + sys.Itoa(int64(n)) +
		" httpVersion=" + httpVersion + " status=200\n")
	return true
}

// testHttpsExample is the MAZ-49 boot-time smoke test for end-to-end
// HTTPS through the protocol-http shepherd via mazarin/httpclient.
// Wrapped in a 30s timeout (TLS handshake + RTT to example.com can run
// 1–3s on a healthy link). Prints PASS/FAIL via UART; returns false on any
// FAIL, including the timeout.
func testHttpsExample() bool {
	done := make(chan bool, 1)
	go func() { done <- runHttpsExample() }()
	select {
	case ok := <-done:
		return ok
	case <-time.After(30 * time.Second):
		sys.UartWriteString(tag + "FAIL: httpsExample timed out after 30s (protocol-http hung, peer unreachable, or IP stale?)\n")
		return false
	}
}

// runHttpsExample issues a GET / against example.com over HTTPS via the
// protocol-http shepherd. Validates StatusCode==200 and that the
// response body contains "Example Domain".
//
// example.com is currently Cloudflare-fronted; the IP must match
// realTcpExample's pin (refresh both together with `dig example.com`
// if either stage starts failing).
func runHttpsExample() bool {
	if err := sys.WaitForShepherdReady("protocol-http", 5); err != nil {
		sys.UartWriteString(tag + "FAIL: httpsExample WaitForShepherdReady(protocol-http): " + err.Error() + "\n")
		return false
	}

	// Build the client. v1 doesn't actually use WithRootCAs on the
	// client side (protocol-http has its own pool) but we pass an empty
	// pool to exercise the option-application path. The endpoint pin
	// matches realTcpExample's example.com IP (Cloudflare anycast).
	client, err := httpclient.New(
		httpclient.WithEndpointIP("example.com", exampleComV4),
	)
	if err != nil {
		sys.UartWriteString(tag + "FAIL: httpsExample httpclient.New: " + err.Error() + "\n")
		return false
	}

	// Allocate the request Slab: 1 page = 4096 bytes of headers-prefix
	// space, 0 bytes of body (GET has no body). HeadersMax == slab size
	// puts the body's first byte exactly at the slab boundary, which
	// our validator accepts for an empty body.
	reqSlab, err := transfer.Allocate(4096, 0)
	if err != nil {
		sys.UartWriteString(tag + "FAIL: httpsExample Allocate(req): " + err.Error() + "\n")
		return false
	}
	defer reqSlab.Release()

	// Response Slab: 4 pages = 16 KiB. example.com is ~830 bytes today
	// (Cloudflare-hosted as of 2026-05); 16 KiB gives plenty of room
	// for headers + body.
	respSlab, err := transfer.Allocate(16384, 0)
	if err != nil {
		sys.UartWriteString(tag + "FAIL: httpsExample Allocate(resp): " + err.Error() + "\n")
		return false
	}
	defer respSlab.Release()

	req := &httpclient.Request{
		Method:     "GET",
		URL:        "https://example.com/",
		Body:       reqSlab,
		HeadersMax: 4096, // entire slab is prefix region for the GET
		BodyLen:    0,
	}
	resp, err := client.Do(req, respSlab)
	if err != nil {
		sys.UartWriteString(tag + "FAIL: httpsExample client.Do: " + err.Error() + "\n")
		return false
	}
	if resp.StatusCode != 200 {
		sys.UartWriteString(tag + "FAIL: httpsExample StatusCode=" + sys.Itoa(int64(resp.StatusCode)) + " want 200\n")
		return false
	}
	// Body lives in respSlab at [HeaderEnd : HeaderEnd+BodyLen].
	respBytes := respSlab.Bytes()
	if resp.HeaderEnd+resp.BodyLen > len(respBytes) {
		sys.UartWriteString(tag + "FAIL: httpsExample body offsets out of range\n")
		return false
	}
	body := respBytes[resp.HeaderEnd : resp.HeaderEnd+resp.BodyLen]
	if !bytes.Contains(body, []byte("Example Domain")) {
		sys.UartWriteString(tag + "FAIL: httpsExample response missing 'Example Domain' marker (bodyLen=" +
			sys.Itoa(int64(resp.BodyLen)) + ")\n")
		return false
	}
	sys.UartWriteString(tag + "PASS httpsExample status=200 bodyLen=" +
		sys.Itoa(int64(resp.BodyLen)) + "\n")
	return true
}
