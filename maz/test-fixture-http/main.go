// test-fixture-http is a test peer: a shepherd that does what a boot test
// asks of it and reports back. It serves two requests.
//
// ProtoChainReq (MAZ-53, from sharetest): be the A-node (allocator) of the
// chained share A → B → C (test-fixture-http → sharetest → shareprobe).
// Allocate a 2-page Slab, fill it with PatternA and share the whole Slab
// back to the requester. When the requester returns a Release (after having
// reshared with shareprobe and confirmed PatternB propagation), verify
// PatternB is visible in the Slab and print
//
//	[test-fixture-http] PASS chain A→B→C
//
// ProtoPageCheckReq (MAZ-277, from xfertest): read a range of this process's
// own address space, count the bytes that differ from the expected one,
// optionally overwrite the range, and answer with a ProtoPageCheckResp. This
// is how xfertest learns what the target of a page transfer or share really
// sees. Nothing is printed for it here; xfertest prints the verdict. The
// address comes from the requester and is not validated: if the kernel
// mapped nothing there, this process faults and the kernel's kill report is
// the failure.
//
// Any failure of its own prints `[test-fixture-http] FAIL ...`.
//
// It serves for as long as the system runs, so it has no time limit of its
// own. A request that never arrives shows at the requester: sharetest's
// chain stage and xfertest's two hand-over stages run under limits and print
// `FAIL ... timed out`, and the PASS chain line above is then missing from
// the serial log (it is in config/boot-markers.<arch>.txt).
package main

import (
	"os"
	"sync"
	"unsafe"

	"mazzy/maz/internal/sharepayload"
	"mazzy/mazarin/mazhost"
	"mazzy/mazarin/sys"
	"mazzy/mazarin/transfer"
	"mazzy/mazarin/uring"
	"mazzy/shared/ipc"
)

const tag = "[test-fixture-http] "

// pendingSlabs maps the ShareID (assigned by slab.Share) to the Slab still
// owned by test-fixture-http. The releaseHook looks up and verifies PatternB.
var (
	pendingMu    sync.Mutex
	pendingSlabs = make(map[transfer.ShareID]*transfer.Slab)
)

func init() { mazhost.PinEntry(MazarinMain, nil) }

//go:noinline
func MazarinMain() {
	sys.UartWriteString(tag + "start\n")

	disp := uring.NewDispatcher()

	// Sender side: handle ProtoShareRelease IPCs from sharetest (B) after
	// sharetest has finished the B→C leg and releases back to us.
	transfer.RegisterShareRelease(disp)
	transfer.SetReleaseHook(func(id transfer.ShareID) {
		pendingMu.Lock()
		slab, ok := pendingSlabs[id]
		if ok {
			delete(pendingSlabs, id)
		}
		pendingMu.Unlock()
		if !ok {
			sys.UartWriteString(tag + "FAIL: Release for unknown ShareID\n")
			return
		}
		// Verify PatternB — shareprobe (C) wrote it through the chain, and both
		// sharetest's and our mappings point to the same physical frames.
		b := slab.Bytes()
		for i, v := range b {
			if v != sharepayload.PatternB {
				sys.UartWriteString(tag + "FAIL chain A→B→C: byte[" + sys.Itoa(int64(i)) +
					"]=0x" + sys.Hex64(uint64(v)) + " want PatternB\n")
				_ = slab.Release()
				return
			}
		}
		_ = slab.Release()
		sys.UartWriteString(tag + "PASS chain A→B→C\n")
	})

	// Handle ProtoChainReq IPCs from sharetest (B).
	disp.OnFunc(ipc.ProtoChainReq, decodeChainReq, handleChainReq)

	// Handle ProtoPageCheckReq IPCs from xfertest.
	disp.OnFunc(ipc.ProtoPageCheckReq, decodePageCheckReq, handlePageCheckReq)

	disp.Start()
	sys.SetReady(true)
	select {}
}

type chainReqMsg struct {
	senderSID transfer.ShepherdID
}

func decodeChainReq(msg *ipc.UringIPCMsg) any {
	return chainReqMsg{senderSID: transfer.ShepherdID(msg.SenderSID)}
}

// handleChainReq is called by the dispatcher when a ProtoChainReq arrives.
// It allocates a 2-page Slab, fills with PatternA, and shares the whole
// Slab back to the requester (sharetest). The ShareID is stored in
// pendingSlabs so the releaseHook can verify PatternB when sharetest
// returns the pages after the full A→B→C round-trip.
func handleChainReq(v any) {
	req := v.(chainReqMsg)

	slab, err := transfer.Allocate(2*transfer.PageSize, 0)
	if err != nil {
		sys.UartWriteString(tag + "FAIL: Allocate: " + err.Error() + "\n")
		return
	}

	b := slab.Bytes()
	for i := range b {
		b[i] = sharepayload.PatternA
	}

	id, err := slab.Share(req.senderSID)
	if err != nil {
		sys.UartWriteString(tag + "FAIL: Share: " + err.Error() + "\n")
		_ = slab.Release()
		return
	}

	pendingMu.Lock()
	pendingSlabs[id] = slab
	pendingMu.Unlock()
}

type pageCheckReqMsg struct {
	senderSID int16
	req       ipc.PageCheckReqPayload
}

func decodePageCheckReq(msg *ipc.UringIPCMsg) any {
	return pageCheckReqMsg{senderSID: msg.SenderSID, req: *ipc.DecodePageCheckReq(msg)}
}

// handlePageCheckReq is called by the dispatcher when a ProtoPageCheckReq
// arrives. It reads [VA, VA+Length) in this address space, counts the bytes
// that are not Want, overwrites the range with Fill when asked, and sends
// the counts back to the requester.
func handlePageCheckReq(v any) {
	m := v.(pageCheckReqMsg)
	b := unsafe.Slice((*byte)(unsafe.Pointer(uintptr(m.req.VA))), m.req.Length)
	resp := ipc.PageCheckRespPayload{ReqID: m.req.ReqID}
	resp.Wrong, resp.FirstBad = ipc.CheckPattern(b, m.req.Want)
	if m.req.Flags&ipc.PageCheckFill != 0 {
		for i := range b {
			b[i] = m.req.Fill
		}
	}
	msg := ipc.EncodePageCheckResp(&resp, int16(os.Getpid()))
	if err := uring.Send(int(m.senderSID), &msg); err != nil {
		sys.UartWriteString(tag + "FAIL: page check response: " + err.Error() + "\n")
	}
}

func main() { MazarinMain() }
