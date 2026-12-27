// xfertest is the boot-time smoke test that began with the two MAZ-29
// ownership-primitive syscalls:
//
//	SysTransferDMAClump        — client→target page handoff (one whole DMA clump)
//	SysShareNetPageWithClient  — caller-owned page mapped RW into a client
//
// and has since collected the other kernel and network stages listed in
// runSmokeTests. It is launched once per boot via /xfertest.maz and prints
// PASS/FAIL lines to the UART, ending with one `[xfertest] PASS all checks
// done` or `[xfertest] FAIL checks failed` line. `go tool boot-grade` reads
// the serial log: it requires the PASS lines listed in
// config/boot-markers.<arch>.txt and fails the boot on any FAIL line.
//
// Two shepherds receive pages from this test, and both keep them for good
// (a few pages per boot, acceptable for a boot smoke test):
//
//   - test-fixture-http is the target of the two stages that complete a
//     hand-over (TransferDMAClump and ShareNetPageWithClient). It reads the
//     page in its own address space and reports what it saw (ProtoPageCheckReq).
//   - the linux shepherd is the target of the rollback stages, where the
//     kernel is made to fail half-way and nothing must arrive.
//
// Every stage that waits for another shepherd, the network or a delegated
// syscall runs under a time limit (maz/internal/teststage), so a lost
// message ends in a `FAIL <stage> timed out` line and the stages after it
// still run.
package main

import (
	"bytes"
	"os"
	"runtime"
	"sync/atomic"
	"syscall"
	"time"
	"unsafe"

	"mazzy/maz/internal/teststage"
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
	targetSym = "linux" // target of the rollback stages; resolvable via sys.GetShepherdByName
	// peerSym is the shepherd that receives the pages of the two stages that
	// complete a hand-over, and checks them from its side.
	peerSym = "test-fixture-http"

	// nonDefaultElfFlags is what the two flag-preserve stages pass as the
	// target's flags: it differs from the caller's own R+W, so a rollback
	// that restores the wrong set shows.
	nonDefaultElfFlags uint32 = 0x7 // PF_R | PF_W | PF_X
)

// Stage limits. A limit ends a stage that is stuck; it must never end one that
// is only slow, so each is many times the longest time measured for the
// stage. The measurements are from this ticket's boots under software
// emulation (TCG, five boots at once on eleven cores), which is the slowest
// way the system is run; serial-log times have a resolution of 1 s.
const (
	// pipe2, chdir: a handful of delegated syscalls. Measured: under 1 s each
	// on ARM64, up to 2 s on amd64.
	limitDelegated = 60 * time.Second
	// The wait for test-fixture-http to be ready. It is launched after
	// xfertest, but xfertest's first stages take far longer than its launch:
	// measured, it was ready before xfertest asked in every boot (0 s).
	peerReadySeconds = 60
	// One kernel page-transfer syscall and at most one round trip to the
	// peer. Measured: under 1 s; the 4104-page rollback stage up to 2 s.
	limitTransfer = 60 * time.Second
	// The wait for net, which may still be loading gvisor.maz (see
	// netReadySeconds in maz/protocol-http). NetIPCConnect waits inside
	// limitNetLocal, which leaves 30 s for its connect (5 s at most).
	netReadySeconds = 60
	// The wait for protocol-http. It must be longer than protocol-http's own
	// waits: 5 s for fs, 60 s for net and 5 s for its connect to net.
	httpReadySeconds = 90
	// The NetIPC stages against net.elf's own stack (loopback): connect,
	// UDP, TCP. Measured: 1 to 3 s each.
	limitNetLocal = 90 * time.Second
	// The plain TCP stage that reaches example.com. Measured: 1 to 3 s with
	// the host online. An unreachable peer is reported by netclient's own 5 s
	// connect timeout, well inside this.
	limitNetExample = 120 * time.Second
	// The HTTPS stage that reaches example.com. Measured: 2 to 4 s. It is
	// above httpReadySeconds plus httpclient's own 30 s limit for a request,
	// so that either of them prints its own FAIL line first.
	limitHTTPSExample = 150 * time.Second
)

// One Runner for each tag that stages under a limit print with.
var (
	stages      = teststage.New(tag, uart)
	pipeStages  = teststage.New(pipeTag, uart)
	chdirStages = teststage.New(chdirTag, uart)
)

func uart(line string) { sys.UartWriteString(line) }

//go:noinline
func MazarinMain() {
	stages.Say("start")
	if runSmokeTests() {
		stages.Say("PASS all checks done")
	} else {
		stages.Say("FAIL checks failed; staying alive")
	}
	// MUST reach this unconditionally. xfertest can have pages shared into
	// test-fixture-http (post-ShareNetPageWithClient) at this point, and
	// goroutines of stages that were given up may still be blocked. Exiting
	// would take the shared pages from under the peer.
	sys.SetReady(true)
	select {}
}

// runSmokeTests runs every stage and returns true only if every stage passed.
// MazarinMain's keep-alive runs whatever the outcome.
//
// The rule for stages:
//   - every stage prints its own PASS or FAIL line and returns its result;
//   - results are combined as `ok = stage(...) && ok`. A failed stage does not
//     stop the stages after it, and it always turns the final line into FAIL.
//     Do not write `ok = ok && stage(...)`: that skips every stage after the
//     first failure;
//   - do not add a stage without a result: its FAIL line would not reach the
//     final line;
//   - a stage that waits for anything outside this process runs under
//     Runner.Run with a limit and prints through its *teststage.Stage, so
//     that a wait that never ends becomes a FAIL line. The stages that watch
//     their own progress ([fpregs], [schedtest], [bwstress]) do not: a limit
//     on the whole stage would fail them on a machine that is only slow.
//
// The only early return is the lookup of the linux shepherd below: the first
// stage already needs it (pipe2 is delegated to it). It returns false, so the
// final line is still FAIL.
func runSmokeTests() bool {
	// Wait for the linux shepherd to be ready. It is a key shepherd brought
	// up before the user programs, but on a fast boot the user-program group
	// may still beat it.
	targetSID, haveTarget := lookupShepherd(targetSym, 5)
	if !haveTarget {
		return false
	}

	// One dispatcher for ring 0, started before any stage: its routes are
	// fixed at Start, and a second reader on the same ring would race the
	// first for every response.
	peer := &pagePeer{resp: make(chan ipc.PageCheckRespPayload, 4)}
	disp := uring.NewDispatcher()
	disp.OnFunc(ipc.ProtoPageCheckResp, decodePageCheckResp, peer.deliver)
	disp.OnFunc(ipc.ProtoNetIPCResp, netclient.DecodeAny, deliverNetResp)
	disp.Start()

	// --- Test 0: pipe2 guest round-trip (MAZ-121) ---
	// Proves DoD items 1-3 from the guest side: os.Pipe() -> pipe2(O_CLOEXEC)
	// delegated to the linux shepherd, a byte round-trip through the shared
	// pipe data plane, EOF after the write end closes, and the close-on-exec
	// flag reported on both ends. Prints its own [pipe2test] PASS/FAIL marker.
	ok := pipeStages.Run("pipe2", limitDelegated, testPipe2)

	// --- Test 0b: chdir errno contract through the delegate path (MAZ-206) ---
	// Prints its own [chdirtest] PASS/FAIL marker.
	ok = chdirStages.Run("chdir", limitDelegated, testChdir) && ok

	// --- MAZ-260 stage: what the file system calls answer. Prints one
	// [filetest] PASS/FAIL line per case.
	ok = testFiles() && ok

	// --- MAZ-226 stage: FP/SIMD registers survive preemption, page faults,
	// system calls and signals. Prints its own [fpregs] PASS/FAIL lines. It
	// runs early so that a hang in a later stage cannot hide it.
	ok = testFPRegs() && ok

	// --- MAZ-231 stage: signal frames and signal system calls. Prints one
	// [sigtest] PASS/FAIL line per case.
	ok = testSignals() && ok

	// --- MAZ-287 stage (x86_64): a program moves its thread-local area.
	// Prints a [tlstest] PASS/FAIL line.
	ok = testTLSBase() && ok

	// --- MAZ-279 stage: a thread that waits on a deadline is woken. Prints
	// its own [schedtest] PASS/FAIL lines. Early for the same reason.
	ok = testSched(targetSID) && ok

	// The two stages that complete a hand-over need the peer. Without it
	// they do not run, and the lookup's FAIL line stands for them.
	var havePeer bool
	peer.sid, havePeer = lookupShepherd(peerSym, peerReadySeconds)
	ok = havePeer && ok

	if havePeer {
		ok = stages.Run("TransferDMAClump", limitTransfer, func(st *teststage.Stage) bool {
			return testTransferDMAClump(st, peer)
		}) && ok
	}
	ok = stages.Run("TransferDMAClump rollback", limitTransfer, func(st *teststage.Stage) bool {
		return testTransferDMAClumpRollback(st, targetSID)
	}) && ok
	ok = stages.Run("TransferDMAClump flag-preserve", limitTransfer, func(st *teststage.Stage) bool {
		return testTransferDMAClumpFlags(st, targetSID)
	}) && ok
	if havePeer {
		ok = stages.Run("ShareNetPageWithClient", limitTransfer, func(st *teststage.Stage) bool {
			return testShareNetPage(st, peer)
		}) && ok
	}

	// --- Test 3: NetIPC round-trip against net.elf via NetClient ---
	ok = testNetClient() && ok

	// MAZ-49 end-to-end: GET / against example.com via the protocol-http
	// shepherd. Uses its own mazarin/httpclient (it does not share
	// testNetClient's NetClient) on a dedicated response ring, so it runs
	// even when the NetClient could not be set up.
	ok = stages.Run("httpsExample", limitHTTPSExample, testHttpsExample) && ok

	ok = stages.Run("TransferPages rollback", limitTransfer, func(st *teststage.Stage) bool {
		return testTransferPagesRollback(st, targetSID)
	}) && ok
	ok = stages.Run("TransferPages multi-chunk rollback", limitTransfer, func(st *teststage.Stage) bool {
		return testTransferPagesMultiChunk(st, targetSID)
	}) && ok
	ok = stages.Run("TransferPages flag-preserve", limitTransfer, func(st *teststage.Stage) bool {
		return testTransferPagesFlags(st, targetSID)
	}) && ok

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

// lookupShepherd waits up to maxWaitSeconds for the named shepherd to be
// ready and returns its SID. On failure it prints the FAIL line and returns
// false. The wait is WaitForShepherdReady's own, which is bounded.
func lookupShepherd(name string, maxWaitSeconds int) (int, bool) {
	if err := sys.WaitForShepherdReady(name, maxWaitSeconds); err != nil {
		stages.Say("FAIL: " + name + " not ready: " + err.Error())
		return 0, false
	}
	sid, err := sys.GetShepherdByName(name)
	if err != nil {
		stages.Say("FAIL: GetShepherdByName(" + name + "): " + err.Error())
		return 0, false
	}
	stages.Say("target " + name + " sid=" + sys.Itoa(int64(sid)))
	return sid, true
}

// pagePeer is test-fixture-http as xfertest uses it: a process that reads a
// range of its own address space on request and says what it found.
type pagePeer struct {
	sid    int
	nextID atomic.Uint32
	// resp receives the peer's answers from the dispatcher goroutine.
	resp chan ipc.PageCheckRespPayload
}

func decodePageCheckResp(msg *ipc.UringIPCMsg) any { return *ipc.DecodePageCheckResp(msg) }

// deliver runs on the dispatcher goroutine and must not block: an answer
// nobody is waiting for any more (its stage was given up) is dropped when the
// channel is full.
func (p *pagePeer) deliver(v any) {
	select {
	case p.resp <- v.(ipc.PageCheckRespPayload):
	default:
	}
}

// check sends req to the peer, which compares a range of its own address
// space with req.Want (and then overwrites it, if req.Flags says so). It
// returns whether every byte was right; if not, it prints the FAIL line of the
// system call named what. The wait for the answer has no limit of its own: the
// caller is a stage under Runner.Run, and the wait ends when that stage is
// given up. Answers to earlier requests are skipped.
func (p *pagePeer) check(st *teststage.Stage, what string, req ipc.PageCheckReqPayload) bool {
	req.ReqID = p.nextID.Add(1)
	msg := ipc.EncodePageCheckReq(&req, int16(os.Getpid()))
	if err := uring.Send(p.sid, &msg); err != nil {
		st.Say("FAIL: " + what + ": page check request to " + peerSym + ": " + err.Error())
		return false
	}
	for {
		select {
		case resp := <-p.resp:
			if resp.ReqID != req.ReqID {
				continue
			}
			if resp.Wrong != 0 {
				st.Say("FAIL: " + what + ": the target reads " + sys.Itoa(int64(resp.Wrong)) + " of " +
					sys.Itoa(int64(req.Length)) + " bytes wrong, first at offset " + sys.Itoa(int64(resp.FirstBad)))
				return false
			}
			return true
		case <-st.GivenUp():
			return false
		}
	}
}

// testTransferDMAClump is Test 1: SyscallTransferDMAClump hands one clump to
// the peer. A hand-over means three things, and each is checked: the call
// succeeds, the source no longer has the page, and the target has it with the
// bytes the source wrote. The target's side is read by the target.
func testTransferDMAClump(st *teststage.Stage, peer *pagePeer) bool {
	clump1, err := mem.AllocContiguous(4096)
	if err != nil {
		st.Say("FAIL: AllocContiguous#1: " + err.Error())
		return false
	}
	for i := range clump1.Buf {
		clump1.Buf[i] = patternA
	}
	size := len(clump1.Buf)
	dstVA, err := sys.TransferDMAClump(peer.sid, clump1.Addr, 0)
	if err != nil {
		st.Say("FAIL: TransferDMAClump: " + err.Error())
		return false
	}
	if dstVA == 0 {
		st.Say("FAIL: TransferDMAClump returned VA=0")
		return false
	}
	// The page is the peer's now. clump1.Buf must not be touched from here
	// on: on a correct kernel that is a fault.
	if flags := sys.GetPTEFlags(clump1.Addr); flags != 0 {
		st.Say("FAIL: TransferDMAClump left the page mapped in the source (PTE flags=0x" +
			sys.Hex64(uint64(flags)) + "): it is in both address spaces")
		return false
	}
	if !peer.check(st, "TransferDMAClump", ipc.PageCheckReqPayload{
		VA: uint64(dstVA), Length: uint32(size), Want: patternA,
	}) {
		return false
	}
	st.Say("PASS TransferDMAClump dstVA=0x" + sys.Hex64(uint64(dstVA)) +
		" (source unmapped, target read " + sys.Itoa(int64(size)) + " bytes)")
	return true
}

// testTransferDMAClumpRollback is Test 1b: TransferDMAClump rollback on
// MapPageInProcess failure.
func testTransferDMAClumpRollback(st *teststage.Stage, targetSID int) bool {
	// Arm a one-shot MapPageInProcess failure via the kernel debug knob,
	// then attempt a transfer that must fail mid-Pass-2 and roll back. The
	// rollback restores caller ownership + mapping; the source clump entry
	// stays intact, so CleanupShepherdDMAClumps remains safe on caller exit.
	clumpRB, err := mem.AllocContiguous(4096)
	if err != nil {
		st.Say("FAIL: AllocContiguous#1b: " + err.Error())
		return false
	}
	for i := range clumpRB.Buf {
		clumpRB.Buf[i] = patternA
	}
	sys.SetMapFailInjection(true)
	_, rbErr := sys.TransferDMAClump(targetSID, clumpRB.Addr, 0)
	sys.SetMapFailInjection(false)
	if rbErr == nil {
		st.Say("FAIL: rollback test — TransferDMAClump should have returned ENOMEM (got nil)")
		return false
	}
	if rbErr != syscall.ENOMEM {
		st.Say("FAIL: rollback test — expected ENOMEM, got: " + rbErr.Error())
		return false
	}
	// Caller-side rollback verification: clump page is remapped and readable,
	// and the pattern we wrote pre-transfer is intact (page wasn't zeroed or
	// replaced during the transfer→rollback round-trip).
	if clumpRB.Buf[0] != patternA {
		st.Say("FAIL: rollback test — source page content corrupted (got 0x" +
			sys.Hex64(uint64(clumpRB.Buf[0])) + ")")
		return false
	}
	st.Say("PASS TransferDMAClump rollback on MapPageInProcess failure")
	return true
}

// testTransferDMAClumpFlags is Test 1c: TransferDMAClump rollback preserves
// the caller's PTE flags (MAZ-39).
func testTransferDMAClumpFlags(st *teststage.Stage, targetSID int) bool {
	// Pass a non-default elfFlags to the syscall (R+W+X = 7). With the buggy
	// rollback this would restore the caller's mapping using elfFlags=7
	// (mismatch with the caller's pre-transfer R+W = 6). With the fix, rollback
	// uses origFlags captured in Pass 1 and the caller's mapping comes back
	// with exactly its pre-transfer flags.
	clumpFlags, err := mem.AllocContiguous(4096)
	if err != nil {
		st.Say("FAIL: AllocContiguous#1c: " + err.Error())
		return false
	}
	for i := range clumpFlags.Buf {
		clumpFlags.Buf[i] = patternA
	}
	flagsBefore := sys.GetPTEFlags(clumpFlags.Addr)
	if flagsBefore == 0 {
		st.Say("FAIL: flag-preserve test — caller page unmapped before transfer")
		return false
	}
	sys.SetMapFailInjection(true)
	_, fpErr := sys.TransferDMAClump(targetSID, clumpFlags.Addr, nonDefaultElfFlags)
	sys.SetMapFailInjection(false)
	if fpErr == nil {
		st.Say("FAIL: flag-preserve test — TransferDMAClump should have returned ENOMEM (got nil)")
		return false
	}
	if fpErr != syscall.ENOMEM {
		st.Say("FAIL: flag-preserve test — expected ENOMEM, got: " + fpErr.Error())
		return false
	}
	flagsAfter := sys.GetPTEFlags(clumpFlags.Addr)
	if flagsAfter != flagsBefore {
		st.Say("FAIL: flag-preserve test — caller flags drifted: before=0x" +
			sys.Hex64(uint64(flagsBefore)) + " after=0x" + sys.Hex64(uint64(flagsAfter)) +
			" (expected rollback to restore pre-transfer flags, not elfFlags=0x7)")
		return false
	}
	if clumpFlags.Buf[0] != patternA {
		st.Say("FAIL: flag-preserve test — page contents corrupted (got 0x" +
			sys.Hex64(uint64(clumpFlags.Buf[0])) + ")")
		return false
	}
	st.Say("PASS TransferDMAClump rollback preserves caller PTE flags (flags=0x" +
		sys.Hex64(uint64(flagsBefore)) + ")")
	return true
}

// testShareNetPage is Test 2: SyscallShareNetPageWithClient maps a page of
// the caller into the peer as well. Checked: the call succeeds, the peer
// reads the caller's bytes, the caller keeps its mapping, and the two
// mappings are one page: the peer then writes the other pattern through its
// mapping and the caller must see every byte of it. A kernel that gave the
// peer a copy passes the first three.
func testShareNetPage(st *teststage.Stage, peer *pagePeer) bool {
	clump2, err := mem.AllocContiguous(4096)
	if err != nil {
		st.Say("FAIL: AllocContiguous#2: " + err.Error())
		return false
	}
	for i := range clump2.Buf {
		clump2.Buf[i] = patternB
	}
	clientVA, err := sys.ShareNetPageWithClient(peer.sid, clump2.Addr, 0)
	if err != nil {
		st.Say("FAIL: ShareNetPageWithClient: " + err.Error())
		return false
	}
	if clientVA == 0 {
		st.Say("FAIL: ShareNetPageWithClient returned VA=0")
		return false
	}
	if sys.GetPTEFlags(clump2.Addr) == 0 {
		st.Say("FAIL: ShareNetPageWithClient took the page from the owner (no mapping left at the owner's VA)")
		return false
	}
	if !peer.check(st, "ShareNetPageWithClient", ipc.PageCheckReqPayload{
		VA: uint64(clientVA), Length: uint32(len(clump2.Buf)), Want: patternB,
		Flags: ipc.PageCheckFill, Fill: patternA,
	}) {
		return false
	}
	if wrong, first := ipc.CheckPattern(clump2.Buf, patternA); wrong != 0 {
		st.Say("FAIL: ShareNetPageWithClient: the client's write is not visible to the owner (" +
			sys.Itoa(int64(wrong)) + " bytes, first at offset " + sys.Itoa(int64(first)) +
			"): the client has a copy, not the page")
		return false
	}
	st.Say("PASS ShareNetPageWithClient clientVA=0x" + sys.Hex64(uint64(clientVA)) +
		" (client read " + sys.Itoa(int64(len(clump2.Buf))) + " bytes, owner sees the client's write)")
	return true
}

// testTransferPagesRollback is Test 4: TransferPages partial-failure rollback
// (MAZ-37).
func testTransferPagesRollback(st *teststage.Stage, targetSID int) bool {
	// Allocate caller-owned pages, arm a one-shot MapPageInProcess failure,
	// call sys.TransferPages, expect ENOMEM, then VERIFY THE SOURCE PAGES ARE
	// STILL READABLE post-call. Without rollback, the forward Pass-2 unmap
	// drops the caller's mapping before the failing map call, so reading
	// pagesTP[0] page-faults xfertest and the PASS line never prints.
	pagesTP, allocErr := mem.AllocPagesSlice(2, mem.PageShared)
	if allocErr != nil {
		st.Say("FAIL: AllocPagesSlice#TP: " + allocErr.Error())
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
		st.Say("FAIL: TransferPages rollback — should have returned ENOMEM (got nil)")
		return false
	}
	if tpErr != syscall.ENOMEM {
		st.Say("FAIL: TransferPages rollback — expected ENOMEM, got: " + tpErr.Error())
		return false
	}
	// Without rollback the next read crashes xfertest; with it the mapping
	// is back and the pattern survives.
	if pagesTP[0] != patternA {
		st.Say("FAIL: TransferPages rollback — source page contents corrupted (got 0x" +
			sys.Hex64(uint64(pagesTP[0])) + ")")
		return false
	}
	st.Say("PASS TransferPages rollback on MapPageInProcess failure")
	return true
}

// testTransferPagesMultiChunk is Test 4b: TransferPages MULTI-CHUNK rollback.
func testTransferPagesMultiChunk(st *teststage.Stage, targetSID int) bool {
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
		st.Say("FAIL: AllocPagesSlice#TP2: " + allocErr2.Error())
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
		st.Say("FAIL: TransferPages multi-chunk rollback — should have returned ENOMEM (got nil)")
		return false
	}
	if tpErr2 != syscall.ENOMEM {
		st.Say("FAIL: TransferPages multi-chunk rollback — expected ENOMEM, got: " + tpErr2.Error())
		return false
	}
	// Spot-check the first byte of every page. If cross-chunk rollback worked,
	// every page should still show patternB. A FAIL here would mean either a
	// chunk-0 page wasn't rolled back (cross-chunk walk-back broken) or a
	// chunk-1 prefix page wasn't restored (per-chunk-prefix rollback broken).
	for i := 0; i < tpMultiPages; i++ {
		if pagesTP2[i*4096] != patternB {
			st.Say("FAIL: TransferPages multi-chunk rollback — page " +
				sys.Itoa(int64(i)) + " corrupted (got 0x" + sys.Hex64(uint64(pagesTP2[i*4096])) + ")")
			return false
		}
	}
	st.Say("PASS TransferPages multi-chunk rollback (chunks restored)")
	return true
}

// testTransferPagesFlags is Test 4c: TransferPages rollback preserves the
// caller's PTE flags (MAZ-39).
func testTransferPagesFlags(st *teststage.Stage, targetSID int) bool {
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
		st.Say("FAIL: AllocPagesSlice#FP: " + allocErrFP.Error())
		return false
	}
	for i := range pagesFP {
		pagesFP[i] = patternA
	}
	fpSourceVA := uintptr(unsafe.Pointer(&pagesFP[0]))
	fpFlagsBefore := sys.GetPTEFlags(fpSourceVA)
	if fpFlagsBefore == 0 {
		st.Say("FAIL: TransferPages flag-preserve — caller page unmapped before transfer")
		return false
	}
	sys.SetMapFailInjection(true)
	_, fpTpErr := sys.TransferPages(int(targetSID), fpSourceVA, 2, nonDefaultElfFlags)
	sys.SetMapFailInjection(false)
	if fpTpErr == nil {
		st.Say("FAIL: TransferPages flag-preserve — should have returned ENOMEM (got nil)")
		return false
	}
	if fpTpErr != syscall.ENOMEM {
		st.Say("FAIL: TransferPages flag-preserve — expected ENOMEM, got: " + fpTpErr.Error())
		return false
	}
	fpFlagsAfter := sys.GetPTEFlags(fpSourceVA)
	if fpFlagsAfter != fpFlagsBefore {
		st.Say("FAIL: TransferPages flag-preserve — caller flags drifted: before=0x" +
			sys.Hex64(uint64(fpFlagsBefore)) + " after=0x" + sys.Hex64(uint64(fpFlagsAfter)) +
			" (expected rollback to restore pre-transfer flags, not elfFlags=0x7)")
		return false
	}
	if pagesFP[0] != patternA {
		st.Say("FAIL: TransferPages flag-preserve — page contents corrupted (got 0x" +
			sys.Hex64(uint64(pagesFP[0])) + ")")
		return false
	}
	st.Say("PASS TransferPages rollback preserves caller PTE flags (flags=0x" +
		sys.Hex64(uint64(fpFlagsBefore)) + ")")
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
	// never runs). The amd64 image launches this program too, so skip there.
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
// can land in the window, and the count does not rise during this stage. It is
// printed and not asserted: when a second CPU runs, the printed value shows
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
func testChdir(st *teststage.Stage) bool {
	dir := "/tmp/xfertest-chdir"
	file := dir + "/file"
	if err := os.MkdirAll(dir, 0o700); err != nil {
		st.Say("FAIL: setup mkdir: " + err.Error())
		return false
	}
	if err := os.WriteFile(file, []byte("x"), 0o600); err != nil {
		st.Say("FAIL: setup write: " + err.Error())
		return false
	}
	orig, err := os.Getwd()
	if err != nil {
		st.Say("FAIL: getwd: " + err.Error())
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
			st.Say("FAIL: chdir(\"" + c.path + "\") = " + got + ", want " + want)
			ok = false
		}
	}
	if wd, err := os.Getwd(); err != nil || wd != dir {
		st.Say("FAIL: getwd after chdir(" + dir + ") = \"" + wd + "\"")
		ok = false
	}
	// chdir(NULL): the kernel sends no data page, which sysChdir must tell
	// apart from "" (a zero-length page) and answer EFAULT.
	if _, _, errno := syscall.Syscall(syscall.SYS_CHDIR, 0, 0, 0); errno != syscall.EFAULT {
		st.Say("FAIL: chdir(NULL) errno=" + sys.Itoa(int64(errno)) + ", want EFAULT")
		ok = false
	}
	if ok {
		st.Say("PASS empty/missing/file/dir/NULL errno contract")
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
func testPipe2(st *teststage.Stage) bool {
	r, w, err := os.Pipe()
	if err != nil {
		st.Say("FAIL os.Pipe: " + err.Error())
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
			st.Say("FAIL fcntl(F_GETFD) on the " + end.name + " end: " + errno.Error())
			return false
		}
		if !set {
			st.Say("FAIL cloexec not set on the " + end.name + " end")
			return false
		}
	}

	// (DoD 1) Write a known sequence to the write end, read it back from the
	// read end, assert identical bytes in the same order.
	want := []byte("MAZ-121 pipe2 round-trip\x00\x01\x02\xff")
	n, werr := syscall.Write(int(wfd), want)
	if werr != nil {
		st.Say("FAIL write: " + werr.Error())
		return false
	}
	if n != len(want) {
		st.Say("FAIL short write: " + sys.Itoa(int64(n)) +
			"/" + sys.Itoa(int64(len(want))))
		return false
	}
	got := make([]byte, len(want))
	rn, rerr := syscall.Read(int(rfd), got)
	if rerr != nil {
		st.Say("FAIL read: " + rerr.Error())
		return false
	}
	if rn != len(want) || !bytes.Equal(got[:rn], want) {
		st.Say("FAIL bytes mismatch: read " +
			sys.Itoa(int64(rn)) + " of " + sys.Itoa(int64(len(want))))
		return false
	}

	// (DoD 2) Close the write end; the next read on the drained pipe must
	// return EOF (0 bytes, no error) — the signal os/exec relies on.
	if cerr := w.Close(); cerr != nil {
		st.Say("FAIL close write end: " + cerr.Error())
		return false
	}
	eof := make([]byte, 8)
	en, eerr := syscall.Read(int(rfd), eof)
	if eerr != nil {
		st.Say("FAIL read after close: " + eerr.Error())
		return false
	}
	if en != 0 {
		st.Say("FAIL expected EOF (0), got " + sys.Itoa(int64(en)) + " bytes")
		return false
	}
	_ = r.Close()

	st.Say("PASS")
	return true
}

// netClient is the NetClient of the NetIPC stages, nil until testNetClient
// has made it. The dispatcher is started before that (see runSmokeTests), so
// its NetIPC route goes through this pointer.
var netClient atomic.Pointer[netclient.NetClient]

// deliverNetResp is the dispatcher's ProtoNetIPCResp route.
func deliverNetResp(v any) {
	if nc := netClient.Load(); nc != nil {
		(*nc).HandleResp(v)
	}
}

// testNetClient drives the Phase 4 NetClient against net.elf and prints
// PASS/FAIL per stage. NetClient's pending-map handles ReqID matching;
// stages just call ergonomic methods. If the NetClient cannot be set up, the
// stages that need it do not run and the result is false.
//
// Each of the four parts is a stage with its own limit. RecvFrom and
// ReadStream wait without one; a datagram or a segment that never comes used
// to leave xfertest silent for the rest of the boot.
func testNetClient() bool {
	var nc netclient.NetClient
	if !stages.Run("NetIPCConnect", limitNetLocal, func(st *teststage.Stage) bool {
		if err := sys.WaitForShepherdReady("net", netReadySeconds); err != nil {
			st.Say("FAIL: net not ready: " + err.Error())
			return false
		}
		netSID, err := sys.GetShepherdByName("net")
		if err != nil {
			st.Say("FAIL: GetShepherdByName(net): " + err.Error())
			return false
		}
		c := netclient.New(netSID)
		netClient.Store(&c)
		if err := c.Connect(0, 0); err != nil {
			st.Say("FAIL: Connect: " + err.Error())
			return false
		}
		nc = c
		st.Say("PASS NetIPCConnect netSID=" + sys.Itoa(int64(netSID)))
		return true
	}) {
		return false
	}

	// The three stages below share nc and the one dispatcher: a second
	// NetClient on the same uring races for response delivery and times
	// out on Connect.
	ok := stages.Run("NetIPC UDP", limitNetLocal, func(st *teststage.Stage) bool {
		return testNetClientUDP(st, nc)
	})
	ok = stages.Run("NetIPC TCP", limitNetLocal, func(st *teststage.Stage) bool {
		return testNetClientTCP(st, nc)
	}) && ok
	ok = stages.Run("realTcpExample", limitNetExample, func(st *teststage.Stage) bool {
		return testRealTCPExample(st, nc)
	}) && ok
	return ok
}

// testNetClientUDP binds three UDP sockets and round-trips datagrams through
// gvisor's loopback and the in-stack echo server. Each step needs the sockets
// of the steps before it, so the first failure ends this stage.
func testNetClientUDP(st *teststage.Stage, nc netclient.NetClient) bool {
	connA, portA, err := nc.BindUDP([4]byte{}, 0)
	if err != nil {
		st.Say("FAIL: BindUDP A: " + err.Error())
		return false
	}
	st.Say("PASS NetIPCBindUDP connID=" + sys.Itoa(int64(connA)) +
		" port=" + sys.Itoa(int64(portA)))

	if err := nc.SendTo(connA, stageSendDgramDst, []byte("xfertest sendto")); err != nil {
		st.Say("FAIL: SendTo (no-listener): " + err.Error())
		return false
	}
	st.Say("PASS NetIPCSendDgram connID=" + sys.Itoa(int64(connA)))

	connB, portB, err := nc.BindUDP([4]byte{}, 0)
	if err != nil {
		st.Say("FAIL: BindUDP B: " + err.Error())
		return false
	}
	st.Say("PASS NetIPCBindUDP connID=" + sys.Itoa(int64(connB)) +
		" port=" + sys.Itoa(int64(portB)))

	if !udpRoundTrip(st, nc, "RecvDgram", connA,
		netproto.Addr{IP4: loopbackV4, Port: portB}, connB, portA, 24, 'R') {
		return false
	}

	connC, _, err := nc.BindUDP([4]byte{}, 0)
	if err != nil {
		st.Say("FAIL: BindUDP C: " + err.Error())
		return false
	}
	st.Say("PASS NetIPCBindUDP connID=" + sys.Itoa(int64(connC)))
	const echoPort uint16 = 7
	if !udpRoundTrip(st, nc, "UDPEcho", connC,
		netproto.Addr{IP4: loopbackV4, Port: echoPort}, connC, echoPort, 32, 'E') {
		return false
	}

	for _, c := range []uint32{connA, connB, connC} {
		if err := nc.Close(c); err != nil {
			st.Say("FAIL: Close connID=" + sys.Itoa(int64(c)) + ": " + err.Error())
			return false
		}
		st.Say("PASS NetIPCClose connID=" + sys.Itoa(int64(c)))
	}
	return true
}

// tcpEchoRoundTrip drives the full TCP echo exchange and EOF half-close
// on a connected stream. Caller owns the Close. On failure logs FAIL
// via UART and returns false (caller bails out without closing —
// leaks acceptable for a boot smoke test).
func tcpEchoRoundTrip(st *teststage.Stage, nc netclient.NetClient, connID uint32) bool {
	streamPayload := []byte("hello tcp echo")
	sent, err := nc.StreamSend(connID, streamPayload)
	if err != nil {
		st.Say("FAIL: StreamSend to echo: " + err.Error())
		return false
	}
	if sent != len(streamPayload) {
		st.Say("FAIL: StreamSend short write sent=" +
			sys.Itoa(int64(sent)) + " want=" + sys.Itoa(int64(len(streamPayload))))
		return false
	}
	st.Say("PASS NetIPCStreamSend connID=" + sys.Itoa(int64(connID)) +
		" sent=" + sys.Itoa(int64(sent)))

	// Drain echo bytes — gvisor on loopback typically delivers the
	// full 14 bytes in one chunk, but loop in case it fragments.
	gotBytes := 0
	for gotBytes < len(streamPayload) {
		chunk, err := nc.ReadStream(connID)
		if err != nil {
			st.Say("FAIL: ReadStream: " + err.Error())
			return false
		}
		if chunk.EOF {
			st.Say("FAIL: unexpected EOF before all bytes (got=" +
				sys.Itoa(int64(gotBytes)) + ")")
			return false
		}
		payload := chunk.Payload()
		// Bounds-check before indexing streamPayload — a malformed/oversized
		// chunk should fail with FAIL, not panic-on-out-of-bounds.
		if gotBytes+len(payload) > len(streamPayload) {
			st.Say("FAIL: echo payload longer than expected (gotBytes=" +
				sys.Itoa(int64(gotBytes)) + " chunk=" + sys.Itoa(int64(len(payload))) +
				" want=" + sys.Itoa(int64(len(streamPayload))) + ")")
			return false
		}
		for i, b := range payload {
			if b != streamPayload[gotBytes+i] {
				st.Say("FAIL: echo mismatch at i=" +
					sys.Itoa(int64(gotBytes+i)))
				return false
			}
		}
		gotBytes += len(payload)
		if err := nc.ReleaseRX(connID, chunk.Page); err != nil {
			st.Say("FAIL: ReleaseRX: " + err.Error())
			return false
		}
	}
	st.Say("PASS NetIPCStreamRx connID=" + sys.Itoa(int64(connID)) +
		" bytes=" + sys.Itoa(int64(gotBytes)))

	// Half-close write side — peer's tcpEchoServe will see EOF and
	// drop its end, sending FIN back so the bridge emits StreamRx EOF.
	if err := nc.Shutdown(connID, netproto.ShutdownWrite); err != nil {
		st.Say("FAIL: Shutdown(Write): " + err.Error())
		return false
	}
	st.Say("PASS NetIPCStreamShutdown connID=" + sys.Itoa(int64(connID)))

	eof, err := nc.ReadStream(connID)
	if err != nil {
		st.Say("FAIL: ReadStream EOF: " + err.Error())
		return false
	}
	if !eof.EOF {
		st.Say("FAIL: expected EOF, got Length=" +
			sys.Itoa(int64(eof.Length)))
		return false
	}
	st.Say("PASS NetIPCStreamRx EOF connID=" + sys.Itoa(int64(connID)))
	return true
}

// testNetClientTCP exercises the TCP surface of NetIPC: BindTCP+Listen,
// TCPConnect to the in-stack echo server with a full echo round trip and
// half-close (tcpEchoRoundTrip), and an Accept against a self-bound listener
// (using a goroutine to drive the inbound TCPConnect).
func testNetClientTCP(st *teststage.Stage, nc netclient.NetClient) bool {
	const echoPort uint16 = 7
	const tcpBacklog uint16 = 4

	// Stage A: BindTCP + Listen + Close (listener plumbing).
	listenA, listenPortA, err := nc.BindTCP([4]byte{}, 0)
	if err != nil {
		st.Say("FAIL: BindTCP A: " + err.Error())
		return false
	}
	st.Say("PASS NetIPCBindTCP connID=" + sys.Itoa(int64(listenA)) +
		" port=" + sys.Itoa(int64(listenPortA)))
	if err := nc.Listen(listenA, tcpBacklog); err != nil {
		st.Say("FAIL: Listen A: " + err.Error())
		return false
	}
	st.Say("PASS NetIPCListen connID=" + sys.Itoa(int64(listenA)))
	if err := nc.Close(listenA); err != nil {
		st.Say("FAIL: Close listener A: " + err.Error())
		return false
	}
	st.Say("PASS NetIPCClose listener connID=" + sys.Itoa(int64(listenA)))

	// Stage B: TCPConnect to the in-stack echo server, then send a payload,
	// read the echo back and half-close (tcpEchoRoundTrip).
	echoDst := netproto.Addr{IP4: loopbackV4, Port: echoPort}
	streamB, localPortB, err := nc.TCPConnect([4]byte{}, 0, echoDst)
	if err != nil {
		st.Say("FAIL: TCPConnect to echo: " + err.Error())
		return false
	}
	st.Say("PASS NetIPCTCPConnect connID=" + sys.Itoa(int64(streamB)) +
		" localPort=" + sys.Itoa(int64(localPortB)))

	if !tcpEchoRoundTrip(st, nc, streamB) {
		return false
	}

	if err := nc.Close(streamB); err != nil {
		st.Say("FAIL: Close stream B: " + err.Error())
		return false
	}
	st.Say("PASS NetIPCClose stream connID=" + sys.Itoa(int64(streamB)))

	// Stage C: BindTCP + Listen + concurrent TCPConnect-to-self + Accept.
	listenC, listenPortC, err := nc.BindTCP([4]byte{}, 0)
	if err != nil {
		st.Say("FAIL: BindTCP C: " + err.Error())
		return false
	}
	if err := nc.Listen(listenC, tcpBacklog); err != nil {
		st.Say("FAIL: Listen C: " + err.Error())
		return false
	}
	st.Say("PASS NetIPCBindTCP+Listen self connID=" + sys.Itoa(int64(listenC)) +
		" port=" + sys.Itoa(int64(listenPortC)))

	// Connector goroutine drives the inbound TCPConnect; main path Accepts.
	// Both calls time out on their own (netclient's callTimeout). When the
	// connect fails, Accept fails too, because nothing arrives: so wait for
	// both and print the connect's error first.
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
	acceptedID, peer, acceptErr := nc.Accept(listenC)
	cres := <-resCh
	if cres.err != nil {
		st.Say("FAIL: connector TCPConnect: " + cres.err.Error())
		return false
	}
	if acceptErr != nil {
		st.Say("FAIL: Accept C: " + acceptErr.Error())
		return false
	}
	st.Say("PASS NetIPCAccept connID=" + sys.Itoa(int64(acceptedID)) +
		" peer.port=" + sys.Itoa(int64(peer.Port)) +
		" connector.connID=" + sys.Itoa(int64(cres.connID)))

	for _, c := range []uint32{listenC, acceptedID, cres.connID} {
		if err := nc.Close(c); err != nil {
			st.Say("FAIL: Close TCP connID=" + sys.Itoa(int64(c)) + ": " + err.Error())
			return false
		}
	}
	st.Say("PASS NetIPC TCP self-accept teardown")
	return true
}

// udpRoundTrip sends a patterned payload via nc.SendTo and asserts the
// matching RecvDgram arrives on expectRecvConn from expectSrcPort.
// Verifies length, src port, and the byte pattern; releases the loaned
// RX page before returning. ok is the named return so the ReleaseRX
// defer can flip it to false if the release itself errors.
func udpRoundTrip(st *teststage.Stage, nc netclient.NetClient, label string, senderConn uint32,
	dst netproto.Addr, expectRecvConn uint32, expectSrcPort uint16,
	payloadSz int, pattern byte) (ok bool) {

	payload := make([]byte, payloadSz)
	for i := range payload {
		payload[i] = pattern + byte(i)
	}
	if err := nc.SendTo(senderConn, dst, payload); err != nil {
		st.Say("FAIL: " + label + " SendTo: " + err.Error())
		return false
	}
	rx, err := nc.RecvFrom(expectRecvConn)
	if err != nil {
		st.Say("FAIL: " + label + " RecvFrom: " + err.Error())
		return false
	}
	defer func() {
		if relErr := nc.ReleaseRX(expectRecvConn, rx.Page); relErr != nil {
			st.Say("FAIL: " + label + " ReleaseRX: " + relErr.Error())
			ok = false
		}
	}()

	if int(rx.Length) != payloadSz {
		st.Say("FAIL: " + label + " wrong Length=" +
			sys.Itoa(int64(rx.Length)))
		return false
	}
	if rx.Src.Port != expectSrcPort {
		st.Say("FAIL: " + label + " wrong Src.Port=" +
			sys.Itoa(int64(rx.Src.Port)) + " want=" + sys.Itoa(int64(expectSrcPort)))
		return false
	}
	for i, b := range rx.Payload() {
		if b != pattern+byte(i) {
			st.Say("FAIL: " + label + " payload mismatch at i=" +
				sys.Itoa(int64(i)) + " got=" + sys.Itoa(int64(b)))
			return false
		}
	}
	st.Say("PASS NetIPC" + label +
		" connID=" + sys.Itoa(int64(expectRecvConn)) +
		" len=" + sys.Itoa(int64(rx.Length)) +
		" srcPort=" + sys.Itoa(int64(rx.Src.Port)) +
		" pageVA=0x" + sys.Hex64(rx.Page))
	return true
}

// testRealTCPExample is the MAZ-38 boot-time smoke test for the actual outbound
// data path: NetClient → net.elf → gvisor TX → virtio-net-pci → QEMU SLIRP NAT
// → host network. The NetIPC stages before it end inside gvisor's local demux
// (loopbackV4 = 127.0.0.1); this stage and httpsExample are the only ones
// that cross the network device.
//
// It performs an HTTP/1.1 GET against example.com and validates the response
// (status, body marker, size). It reuses the caller's NetClient: a second
// dispatcher on the same uring races for response delivery.
//
// The caller runs it under limitNetExample. An unreachable peer is reported
// earlier by netclient's 5 s TCPConnect timeout; a peer that stops in the
// middle of the response is what the limit is for.
func testRealTCPExample(st *teststage.Stage, nc netclient.NetClient) bool {
	// exampleComV4 (declared at top of file) is the Cloudflare anycast
	// pin; example.com moved from Edgecast (93.184.215.14, static) to
	// Cloudflare in early 2026 — IPs rotate more frequently now.
	target := netproto.Addr{IP4: exampleComV4, Port: 80}
	connID, _, err := nc.TCPConnect([4]byte{}, 0, target)
	if err != nil {
		st.Say("FAIL: realTcpExample TCPConnect to example.com: " +
			err.Error() + " — SLIRP unwired, peer unreachable, or IP stale?")
		return false
	}

	req := []byte("GET / HTTP/1.1\r\nHost: example.com\r\nConnection: close\r\n\r\n")
	sent, err := nc.StreamSend(connID, req)
	if err != nil {
		st.Say("FAIL: realTcpExample StreamSend: " + err.Error())
		return false
	}
	if sent != len(req) {
		st.Say("FAIL: realTcpExample StreamSend short write sent=" +
			sys.Itoa(int64(sent)) + " want=" + sys.Itoa(int64(len(req))))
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
			st.Say("FAIL: realTcpExample ReadStream: " + err.Error())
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
				st.Say("FAIL: realTcpExample ReleaseRX: " + err.Error())
				return false
			}
		}
		if chunk.EOF {
			break
		}
		if n >= maxResp {
			st.Say("FAIL: realTcpExample response exceeded " +
				sys.Itoa(int64(maxResp)) + " bytes (cap reached before EOF)")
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
		st.Say("FAIL: realTcpExample response prefix mismatch (got: " +
			string(resp[:end]) + ")")
		return false
	}
	if !bytes.Contains(resp, []byte("Example Domain")) {
		st.Say("FAIL: realTcpExample response missing 'Example Domain' marker (bytes=" +
			sys.Itoa(int64(n)) + ")")
		return false
	}
	if n < 500 {
		st.Say("FAIL: realTcpExample response too small bytes=" +
			sys.Itoa(int64(n)) + " (want >=500)")
		return false
	}

	if err := nc.Close(connID); err != nil {
		st.Say("FAIL: realTcpExample Close: " + err.Error())
		return false
	}

	st.Say("PASS realTcpExample bytes=" + sys.Itoa(int64(n)) +
		" httpVersion=" + httpVersion + " status=200")
	return true
}

// testHttpsExample is the MAZ-49 boot-time smoke test for end-to-end HTTPS
// through the protocol-http shepherd via mazarin/httpclient: it issues a
// GET / against example.com and validates StatusCode==200 and that the
// response body contains "Example Domain". The caller runs it under
// limitHTTPSExample.
//
// example.com is currently Cloudflare-fronted; the IP must match
// realTcpExample's pin (refresh both together with `dig example.com`
// if either stage starts failing).
func testHttpsExample(st *teststage.Stage) bool {
	if err := sys.WaitForShepherdReady("protocol-http", httpReadySeconds); err != nil {
		st.Say("FAIL: httpsExample WaitForShepherdReady(protocol-http): " + err.Error())
		return false
	}

	// Build the client. No root CAs are passed: protocol-http verifies with
	// its own pool. The endpoint pin matches realTcpExample's example.com IP
	// (Cloudflare anycast).
	client, err := httpclient.New(
		httpclient.WithEndpointIP("example.com", exampleComV4),
	)
	if err != nil {
		st.Say("FAIL: httpsExample httpclient.New: " + err.Error())
		return false
	}

	// Allocate the request Slab: 1 page = 4096 bytes of headers-prefix
	// space, 0 bytes of body (GET has no body). HeadersMax == slab size
	// puts the body's first byte exactly at the slab boundary, which
	// our validator accepts for an empty body.
	reqSlab, err := transfer.Allocate(4096, 0)
	if err != nil {
		st.Say("FAIL: httpsExample Allocate(req): " + err.Error())
		return false
	}
	defer reqSlab.Release()

	// Response Slab: 4 pages = 16 KiB. example.com is ~830 bytes today
	// (Cloudflare-hosted as of 2026-05); 16 KiB gives plenty of room
	// for headers + body.
	respSlab, err := transfer.Allocate(16384, 0)
	if err != nil {
		st.Say("FAIL: httpsExample Allocate(resp): " + err.Error())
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
		st.Say("FAIL: httpsExample client.Do: " + err.Error())
		return false
	}
	if resp.StatusCode != 200 {
		st.Say("FAIL: httpsExample StatusCode=" + sys.Itoa(int64(resp.StatusCode)) + " want 200")
		return false
	}
	// Body lives in respSlab at [HeaderEnd : HeaderEnd+BodyLen].
	respBytes := respSlab.Bytes()
	if resp.HeaderEnd+resp.BodyLen > len(respBytes) {
		st.Say("FAIL: httpsExample body offsets out of range")
		return false
	}
	body := respBytes[resp.HeaderEnd : resp.HeaderEnd+resp.BodyLen]
	if !bytes.Contains(body, []byte("Example Domain")) {
		st.Say("FAIL: httpsExample response missing 'Example Domain' marker (bodyLen=" +
			sys.Itoa(int64(resp.BodyLen)) + ")")
		return false
	}
	st.Say("PASS httpsExample status=200 bodyLen=" +
		sys.Itoa(int64(resp.BodyLen)))
	return true
}
