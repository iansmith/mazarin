// sharetest is the SENDER side of the MAZ-53 boot-time smoke for the
// mazarin/transfer Mode 2 (Share) IPC path.
//
// Stages run sequentially against shareprobe (the consumer). Each stage
// shares pages, waits for the Release IPC from shareprobe (signalled via
// transfer.SetReleaseHook → releaseDone channel), then validates the
// post-release state of the Slab.
//
// Expected output in serial log:
//
//	[sharetest] PASS basic share
//	[sharetest] PASS sub-range share
//	[sharetest] PASS multi-share isolation
//	[sharetest] PASS chain share (A→B→C)
//	[sharetest] all stages PASS
//
// Any failure prints `[sharetest] FAIL ...`, and the last line is then
// `[sharetest] FAIL one or more stages failed`. `go tool boot-grade` requires
// the PASS lines (config/boot-markers.<arch>.txt) and fails the boot on any
// FAIL line.
//
// Every stage runs under a time limit (maz/internal/teststage): a Share or a
// Release that never arrives ends the stage with `FAIL <stage> timed out`,
// and the stages after it still run.
package main

import (
	"os"
	"time"

	"mazzy/maz/internal/sharepayload"
	"mazzy/maz/internal/teststage"
	"mazzy/mazarin/mazhost"
	"mazzy/mazarin/sys"
	"mazzy/mazarin/transfer"
	"mazzy/mazarin/uring"
	"mazzy/shared/ipc"
)

const tag = "[sharetest] "

// stageLimit is the limit of one stage. A stage is one to three IPC round
// trips with shareprobe or test-fixture-http. Measured under software
// emulation (TCG, five boots at once): all four stages together print within
// 1 to 2 s.
const stageLimit = 60 * time.Second

// peerReadySeconds is how long to wait for each of the two peers to be
// ready. Both are launched right before or after this program; measured,
// the waits end within 1 s. Before this wait, 2 of 13 boots failed because
// test-fixture-http was looked up without any wait.
const peerReadySeconds = 30

var stages = teststage.New(tag, func(line string) { sys.UartWriteString(line) })

// releaseDone is signalled by the SetReleaseHook callback after each Release
// is fully processed (UnshareFromTarget complete). Buffered so the dispatcher
// goroutine never blocks.
var releaseDone = make(chan transfer.ShareID, 16)

func init() { mazhost.PinEntry(MazarinMain, nil) }

//go:noinline
func MazarinMain() {
	stages.Say("start (sender)")

	transfer.SetReleaseHook(func(id transfer.ShareID) {
		select {
		case releaseDone <- id:
		default:
		}
	})

	disp := uring.NewDispatcher()
	transfer.RegisterShareRelease(disp)
	// RegisterShareConsumer is needed for the chain stage: sharetest acts as
	// the B-node and receives a Share IPC from test-fixture-http (A).
	transfer.RegisterShareConsumer(disp)
	disp.Start()

	sys.SetReady(true)

	// Both peers are needed before any stage can run. Without one of them
	// the program stops here; its last line is then that FAIL line.
	consumer, ok := lookupPeer("shareprobe")
	if !ok {
		select {}
	}
	fixture, ok := lookupPeer("test-fixture-http")
	if !ok {
		select {}
	}

	all := stages.Run("basic share", stageLimit, func(st *teststage.Stage) bool {
		return testBasicShare(st, consumer)
	})
	all = stages.Run("sub-range share", stageLimit, func(st *teststage.Stage) bool {
		return testSubRangeShare(st, consumer)
	}) && all
	all = stages.Run("multi-share isolation", stageLimit, func(st *teststage.Stage) bool {
		return testMultiShareIsolation(st, consumer)
	}) && all
	all = stages.Run("chain share", stageLimit, func(st *teststage.Stage) bool {
		return testChainShare(st, fixture, consumer)
	}) && all

	if all {
		stages.Say("all stages PASS")
	} else {
		stages.Say("FAIL one or more stages failed")
	}
	select {}
}

// lookupPeer waits for the named shepherd to be ready and returns its ID. On
// failure it prints the FAIL line and returns false.
func lookupPeer(name string) (transfer.ShepherdID, bool) {
	if err := sys.WaitForShepherdReady(name, peerReadySeconds); err != nil {
		stages.Say("FAIL " + name + " not ready: " + err.Error())
		return 0, false
	}
	sid, err := sys.GetShepherdByName(name)
	if err != nil {
		stages.Say("FAIL GetShepherdByName(" + name + "): " + err.Error())
		return 0, false
	}
	return transfer.ShepherdID(sid), true
}

// waitRelease blocks until the Release for the given ShareID arrives and
// returns true, or until the stage is given up and returns false. It has no
// limit of its own: every caller is a stage under Runner.Run. A Release for
// another ShareID came too late for a stage that was given up; it is dropped.
func waitRelease(st *teststage.Stage, id transfer.ShareID) bool {
	for {
		select {
		case got := <-releaseDone:
			if got == id {
				return true
			}
		case <-st.GivenUp():
			return false
		}
	}
}

// fillSlab fills all bytes of the Slab with pattern.
func fillSlab(slab *transfer.Slab, pattern byte) {
	b := slab.Bytes()
	for i := range b {
		b[i] = pattern
	}
}

// --- Stage 1: basic whole-slab share ----------------------------------------

func testBasicShare(st *teststage.Stage, consumer transfer.ShepherdID) bool {
	slab, err := transfer.Allocate(transfer.PageSize, 0)
	if err != nil {
		st.Say("FAIL basic share: Allocate: " + err.Error())
		return false
	}
	defer slab.Release()
	fillSlab(slab, sharepayload.PatternA)

	id, err := slab.Share(consumer)
	if err != nil {
		st.Say("FAIL basic share: Share: " + err.Error())
		return false
	}
	if !waitRelease(st, id) {
		return false
	}

	// shareprobe writes PatternB before releasing — verify bidirectional mapping.
	b := slab.Bytes()
	for i, v := range b {
		if v != sharepayload.PatternB {
			st.Say("FAIL basic share: byte[" + sys.Itoa(int64(i)) +
				"]=0x" + sys.Hex64(uint64(v)) + " want PatternB")
			return false
		}
	}
	st.Say("PASS basic share")
	return true
}

// --- Stage 2: sub-range share -----------------------------------------------

func testSubRangeShare(st *teststage.Stage, consumer transfer.ShepherdID) bool {
	slab, err := transfer.Allocate(2*transfer.PageSize, 0)
	if err != nil {
		st.Say("FAIL sub-range share: Allocate: " + err.Error())
		return false
	}
	defer slab.Release()
	fillSlab(slab, sharepayload.PatternA)

	id, err := slab.ShareRange(consumer, sharepayload.SubRangeOffset, sharepayload.SubRangeLength)
	if err != nil {
		st.Say("FAIL sub-range share: ShareRange: " + err.Error())
		return false
	}
	if !waitRelease(st, id) {
		return false
	}

	// The consumer overwrites every byte of the view it was given. Its
	// writes must cover the sub-range and nothing else: a view that is too
	// long shows here as PatternB outside the range. (shareprobe cannot see
	// that itself: it compares the view's length with the Bytes field of the
	// same message.)
	b := slab.Bytes()
	lo, hi := sharepayload.SubRangeOffset, sharepayload.SubRangeOffset+sharepayload.SubRangeLength
	for i, v := range b {
		want, name := sharepayload.PatternA, "PatternA (outside the shared range)"
		if i >= lo && i < hi {
			want, name = sharepayload.PatternB, "PatternB"
		}
		if v != want {
			st.Say("FAIL sub-range share: slab[" + sys.Itoa(int64(i)) +
				"]=0x" + sys.Hex64(uint64(v)) + " want " + name)
			return false
		}
	}
	st.Say("PASS sub-range share")
	return true
}

// --- Stage 3: multi-share isolation -----------------------------------------

// testMultiShareIsolation shares two non-overlapping page-sized ranges of the
// same Slab with shareprobe. The shares are issued sequentially — share2 is
// only sent after share1 has been released and the isolation invariant verified.
// This prevents shareprobe from writing PatternB to page2 before sharetest can
// observe page2 still containing PatternA.
//
// Sequence:
//
//  1. Share page0 → shareprobe writes PatternB to page0 → releases share1.
//  2. Verify page1 still PatternA (share1's scope was page0 only).
//  3. Share page1 → shareprobe writes PatternB to page1 → releases share2.
//  4. Verify page1 is now PatternB.
func testMultiShareIsolation(st *teststage.Stage, consumer transfer.ShepherdID) bool {
	slab, err := transfer.Allocate(2*transfer.PageSize, 0)
	if err != nil {
		st.Say("FAIL multi-share: Allocate: " + err.Error())
		return false
	}
	defer slab.Release()
	fillSlab(slab, sharepayload.PatternA)

	// Phase 1: share only page0.
	id1, err := slab.ShareRange(consumer, 0, transfer.PageSize)
	if err != nil {
		st.Say("FAIL multi-share: ShareRange#1: " + err.Error())
		return false
	}
	if !waitRelease(st, id1) {
		return false
	}

	// After share1 is released, page1 must still be PatternA (isolation).
	b := slab.Bytes()
	for i := transfer.PageSize; i < 2*transfer.PageSize; i++ {
		if b[i] != sharepayload.PatternA {
			st.Say("FAIL multi-share: page1[" + sys.Itoa(int64(i)) +
				"] corrupted after page0 Release: 0x" + sys.Hex64(uint64(b[i])))
			return false
		}
	}

	// Phase 2: now share page1.
	id2, err := slab.ShareRange(consumer, transfer.PageSize, transfer.PageSize)
	if err != nil {
		st.Say("FAIL multi-share: ShareRange#2: " + err.Error())
		return false
	}
	if !waitRelease(st, id2) {
		return false
	}

	for i := transfer.PageSize; i < 2*transfer.PageSize; i++ {
		if b[i] != sharepayload.PatternB {
			st.Say("FAIL multi-share: page1[" + sys.Itoa(int64(i)) +
				"] not PatternB after share2 Release: 0x" + sys.Hex64(uint64(b[i])))
			return false
		}
	}
	st.Say("PASS multi-share isolation")
	return true
}

// --- Stage 4: chained share (A → B → C) ------------------------------------

// testChainShare exercises the DoD §4 chained-share path end-to-end.
//
// test-fixture-http (A) allocates a Slab, fills PatternA, and shares it with
// sharetest (B, this shepherd). Sharetest reshares the pages to shareprobe (C)
// via Share.Reshare. Shareprobe verifies PatternA, writes PatternB, and
// releases. Sharetest confirms the reshare release arrives, then releases back
// to test-fixture-http. test-fixture-http verifies PatternB and prints its
// own PASS line; sharetest prints its PASS line once the Release is sent.
//
// Expected serial log:
//
//	[sharetest] PASS chain share (A→B→C)
//	[test-fixture-http] PASS chain A→B→C
func testChainShare(st *teststage.Stage, fixtureSID, probeSID transfer.ShepherdID) bool {
	// Trigger test-fixture-http (A) to allocate + share pages back to us.
	chainMsg := ipc.EncodeChainReq(int16(os.Getpid()))
	if err := uring.Send(int(fixtureSID), &chainMsg); err != nil {
		st.Say("FAIL chain: SendChainReq: " + err.Error())
		return false
	}

	// Receive the Share from test-fixture-http. Blocks until A's dispatcher
	// processes the ChainReq and calls slab.Share(us).
	sh, err := transfer.ReceiveShare(fixtureSID)
	if err != nil {
		st.Say("FAIL chain: ReceiveShare: " + err.Error())
		return false
	}

	// Verify PatternA is intact before resharing.
	inb := sh.AsBytes()
	for i, v := range inb {
		if v != sharepayload.PatternA {
			st.Say("FAIL chain: incoming byte[" + sys.Itoa(int64(i)) +
				"]=0x" + sys.Hex64(uint64(v)) + " want PatternA")
			_ = sh.Release()
			return false
		}
	}

	// Reshare to shareprobe (C) using the same physical frames.
	reshareID, err := sh.Reshare(probeSID)
	if err != nil {
		st.Say("FAIL chain: Reshare: " + err.Error())
		_ = sh.Release()
		return false
	}

	// Wait for shareprobe (C) to write PatternB and release.
	if !waitRelease(st, reshareID) {
		_ = sh.Release()
		return false
	}

	// Release back to test-fixture-http (A). Its releaseHook verifies PatternB.
	if err := sh.Release(); err != nil {
		st.Say("FAIL chain: Release: " + err.Error())
		return false
	}

	st.Say("PASS chain share (A→B→C)")
	return true
}

func main() { MazarinMain() }
