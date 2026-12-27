// linux is a userspace shepherd that handles Linux file syscalls (open, read,
// write, close, seek, etc.) via delegation, and owns the serial port soft IRQ.
// Console output lines are forwarded to linux-ui.maz for display.
package main

import (
	"fmt"
	"os"
	"sync"
	"sync/atomic"
	"time"
	"unsafe"

	"mazzy/maz/linux/internal/dispatch"
	"mazzy/mazarin/fsclient"
	"mazzy/mazarin/linuxio"
	"mazzy/mazarin/mazhost"
	"mazzy/mazarin/serial"
	"mazzy/mazarin/sys"
	"mazzy/mazarin/uring"
	"mazzy/shared/ipc"
	"mazzy/shared/queue"
	"mazzy/shared/sysid"
)

// suppressSerialCopy is set via SUPPRESS_SERIAL_STDIO_COPY env var.
var suppressSerialCopy bool

// delegateMsg carries processed delegate data to the line accumulator.
type delegateMsg struct {
	fd   byte
	data []byte
}

// readDataResponse is a pending read(0) request waiting for stdin input.
type readDataResponse struct {
	req       sys.SyscallRequest
	buf       []byte // where the input goes, never empty
	callerSID int16  // tracked for death-cleanup refcounting
}

// deathNotification is a sentinel type sent through delegateCh when a shepherd
// dies. Routing through the delegate channel ensures all state access
// (sidStates map) happens on a single goroutine.
type deathNotification struct {
	deadSID int16
}

// stdinDecRefNotification is sent through delegateCh when fulfillRead completes
// a stdin read. Routes the sidDecRef call to the delegate handler goroutine.
type stdinDecRefNotification struct {
	sid int16
}

// idleFlushNotification is sent through delegateCh when the kernel is about to
// enter WFI (no ready threads). The delegate handler sends the pending writes
// of one file.
type idleFlushNotification struct{}

// processNotification carries a kernel process-lifecycle event (child-exit,
// exec-complete) from the ring-0 reader onto the single delegate-loop
// goroutine. wait4's reaper state and waiter map are NOT goroutine-safe
// against the ring-0 reader, so — like death/idleFlush — the event is funneled
// onto the delegate lane before any shared state is touched (MAZ-80).
type processNotification struct {
	ev ipc.ProcessNotification
}

// shepherdState tracks per-SID refcount for the two-phase death protocol.
// refcount starts at 1 ("alive" baseline). Each in-flight read/write: +1.
// Each completed read/write: -1. When dying && refcount<=1: ACK to kernel.
type shepherdState struct {
	refcount int32
	dying    bool
}

// sidStates maps shepherd SIDs to their refcount state.
// Accessed from both the file-lane and stdout-lane delegate goroutines, so
// every touch goes through sidStatesMu. It's a counter map (plus dying bit),
// not fs state — the lock surface is trivial.
var (
	sidStatesMu sync.Mutex
	sidStates   = make(map[int16]*shepherdState)
)

// globalHandler is the syscall handler, set during main() startup.
// Accessed from the delegate handler goroutine for per-SID cleanup on death.
var globalHandler *syscallHandler

// reqQueue holds outstanding read(0) delegate requests.
// The delegate handler enqueues; the drainer (main goroutine) dequeues.
var reqQueue = queue.New[*readDataResponse]()

// getOrCreateSIDStateLocked returns the shepherdState for the given SID,
// creating one with refcount=1 if it doesn't exist. Caller must hold
// sidStatesMu.
func getOrCreateSIDStateLocked(sid int16) *shepherdState {
	st := sidStates[sid]
	if st == nil {
		st = &shepherdState{refcount: 1}
		sidStates[sid] = st
	}
	return st
}

// sidIncRef increments the refcount for the given SID.
func sidIncRef(sid int16) {
	sidStatesMu.Lock()
	st := getOrCreateSIDStateLocked(sid)
	st.refcount++
	sidStatesMu.Unlock()
}

// sidDecRef decrements the refcount for the given SID. If the shepherd is
// dying and refcount has reached 1 (baseline), all I/O has drained — clean
// up per-SID state and ACK to the kernel.
func sidDecRef(sid int16) {
	sidStatesMu.Lock()
	st := sidStates[sid]
	if st == nil {
		sidStatesMu.Unlock()
		return
	}
	st.refcount--
	drained := st.dying && st.refcount <= 1
	if drained {
		delete(sidStates, sid)
	}
	sidStatesMu.Unlock()
	if drained {
		if globalHandler != nil {
			globalHandler.cleanupShepherd(sid)
		}
		sys.DeathAck(sid)
		fmt.Printf("[linux] DeathAck sent for SID %d\n", sid)
	}
}

// dropStdinReads answers the waiting read(0) requests of a dead sid with 0 and
// returns how many there were. The answer reaches nobody, but the kernel keeps
// the data page of a request until it comes.
func dropStdinReads(sid int16) int {
	stale := reqQueue.RemoveWhere(func(rdr *readDataResponse) bool {
		return rdr.callerSID == sid
	})
	for _, rdr := range stale {
		rdr.req.Reply(0)
	}
	return len(stale)
}

// handleDeathNotification processes a death notification for a shepherd.
// Drains any queued stdin reads for the dead SID (they'll never be fulfilled),
// then checks if all I/O has drained. ACKs immediately if refcount<=1.
func handleDeathNotification(deadSID int16) {
	sidStatesMu.Lock()
	st := getOrCreateSIDStateLocked(deadSID)
	st.dying = true
	sidStatesMu.Unlock()

	// Drain queued stdin reads for the dead SID. These will never be
	// fulfilled since the shepherd is gone. Decrement the refcount for each.
	staleReads := dropStdinReads(deadSID)

	sidStatesMu.Lock()
	st.refcount -= int32(staleReads) // paired with sidIncRef in sysRead stdin branch
	refcount := st.refcount
	drained := refcount <= 1
	if drained {
		delete(sidStates, deadSID)
	}
	sidStatesMu.Unlock()

	if staleReads > 0 {
		fmt.Printf("[linux] drained %d stale stdin reads for SID %d\n", staleReads, deadSID)
	}

	fmt.Printf("[linux] death notification for SID %d, refcount=%d\n", deadSID, refcount)
	if drained {
		// All I/O drained — clean up per-shepherd filesystem state (FDs, flocks).
		if globalHandler != nil {
			globalHandler.cleanupShepherd(deadSID)
		}
		sys.DeathAck(deadSID)
		fmt.Printf("[linux] DeathAck sent immediately for SID %d\n", deadSID)
	}
}

// startUringDelegateHandler spawns two goroutines that consume the delegate
// lanes split in startUringDispatchers:
//
//   - File lane (delegateCh): file-system syscalls (may block on fsclient),
//     stdin reads (async via reqQueue), and notifications (death, idleFlush,
//     stdinDecRef). The reader hands each SyscallRequest to a fixed-size
//     SID-ordered worker pool (dispatch.Pool, fileLaneWorkers wide). Workers
//     serve concurrent requests so a slow handler (e.g., parked inside
//     fsclient.call waiting for fs) cannot starve unrelated requests behind
//     it. Per-shepherd ordering — same-SID FIFO with exclusion — is enforced
//     by the pool itself (MAZ-156: a bare channel pool let a later same-SID
//     request win shep.mu first, so a vfork transient's execve could run
//     before its own dup3/chdir; shep.mu is retained in handle as defense in
//     depth). Notifications (death, idleFlush, stdinDecRef) stay on the
//     reader goroutine — they're cheap and ordering-sensitive relative to
//     the requests they accompany. We use a persistent pool (not
//     `go handler.handle(req)` per request) because the .maz plugin
//     runtime's morestack/copystack/unwinder is unstable under the
//     goroutine-creation rate that unbounded spawning produced (~14k
//     spawns per 180s run reliably crashed the runtime in
//     traceback.go:resolveInternal).
//
//   - Stdout lane (stdoutCh): only CONSOLE Write(fd ≤ 2) — the kernel routes
//     redirected fd 1/2 writes (MAZ-149 redirect mask set) onto the file lane
//     as ordinary blocking delegates, so they never appear here. Runs
//     concurrently with the file lane so fs.maz's fmt.Printf can complete even
//     while the file lane is blocked inside fsclient.call. Fire-and-forget:
//     the kernel already pushed the bytes to the serial TX ring and returned
//     the count to the caller; this lane only feeds the linux-ui display
//     accumulator and releases the data page. It touches only sidStates
//     (mutex-guarded) and dataCh — never fsclient, never shep.mu, so it can
//     never wedge behind a busy handler (the deadlock the first MAZ-149 impl
//     had).
//
// suppressSerialCopy is consulted only in sysWrite's defensive
// console-Kind-under-blocking-delegate branch (mask/table mismatch window,
// MAZ-151); for the normal console path the kernel fast path is the serial
// emitter, as pre-MAZ-149.

// fileLaneWorkers is the number of persistent goroutines that serve
// delegated SyscallRequests in parallel. Per-shepherd serialization in
// dispatch.Pool caps in-flight to 1 per shepherd (MAZ-156), and concurrent
// fsclient calls serialize at fsclient's c.mu — so realistic peak concurrent
// demand is ~30 (one per active shepherd). 32 gives modest headroom
// without the memory waste of the previous 1024 (which was sized as
// "definitely enough" before we measured what's actually needed).
const fileLaneWorkers = 32

// fileLaneWorkItem is what the reader hands to the worker pool.
type fileLaneWorkItem struct {
	req sys.SyscallRequest
	// seq is the per-SID receive-sequence number stamped by the single
	// delegate reader — the arrival order the MAZ-156 inversion canary
	// checks against at service time (see handle).
	seq uint64
}

// serveFileLaneItem is the dispatch.Pool handler: it runs one delegated
// request to completion. The pool guarantees same-SID FIFO with exclusion
// (MAZ-156) and caps concurrency at fileLaneWorkers.
func serveFileLaneItem(handler *syscallHandler, w fileLaneWorkItem) {
	t0 := time.Now()
	handler.handle(w.req, w.seq)
	// Log only genuinely-stuck handler.handle() calls (>3s). The boot storm
	// legitimately drives single syscalls to 1-2s under contention, so a 500ms
	// threshold spammed dozens of low-value lines every boot; 3s keeps the
	// canary for real downstream wedges without the noise.
	if elapsed := time.Since(t0); elapsed > 3*time.Second {
		fmt.Printf("[linux:wkr] SLOW sid=%d sysid=%d tid=%d elapsed=%dms\n",
			w.req.CallerPID, w.req.SysID, w.req.CallerTID, elapsed.Milliseconds())
	}
	sidDecRef(w.req.CallerPID)
}
func startUringDelegateHandler(delegateCh chan any, stdoutCh chan sys.SyscallRequest, handler *syscallHandler) <-chan delegateMsg {
	dataCh := make(chan delegateMsg, 32)
	// feedDisplay is the single non-blocking dataCh feeder (used by the
	// stdout lane below and by sysWrite's defensive console branch via
	// handler.displayFeed). A full display channel DROPS the message;
	// displayDropped latches the loss and the next message that does get
	// through is prefixed with the `@\` breadcrumb so the display shows
	// where output went missing (MAZ-149 item 7 drop-marker policy).
	// Callers hand an owned copy, so forwarding the slice to dataCh is safe.
	var displayDropped atomic.Bool
	feedDisplay := func(fd byte, data []byte) {
		if displayDropped.Load() {
			data = append([]byte("@\\"), data...)
		}
		select {
		case dataCh <- delegateMsg{fd: fd, data: data}:
			displayDropped.Store(false)
		default:
			displayDropped.Store(true)
		}
	}
	handler.displayFeed = feedDisplay
	// MAZ-149: bounded-park timeout sweep for writers parked on full pipes.
	go handler.pipeParkWatchdog()
	// Forward stdin decRef completions to the delegate (file) channel.
	go func() {
		for sid := range stdinDecRefCh {
			delegateCh <- stdinDecRefNotification{sid: sid}
		}
	}()
	// Stdout lane — handles CONSOLE fd≤2 Writes only; never blocks on fsclient
	// and never takes shep.mu (MAZ-149 redesign: redirected fd 1/2 writes ride
	// the file lane as blocking delegates and never reach this ring).
	//
	// Console Write delegation is fire-and-forget (the kernel returned the
	// byte count to the caller at delegate time, after pushing the bytes to
	// the serial TX ring; the caller did not block waiting for us). We consume
	// the bytes, forward them into the line accumulator, and release the
	// shared data page via ReleaseDelegatePage. There is no Reply() call —
	// the caller is not blocked.
	go func() {
		for v := range stdoutCh {
			sid := v.CallerPID
			fd := byte(v.Arg0())
			pageVA := v.DataVA()
			sidIncRef(sid)
			// Copy before releasing the page: the display channel drains
			// asynchronously so feedDisplay must own its bytes. The kernel
			// already pushed the bytes to the PL011 TX ring, so no UART echo.
			var dataCopy []byte
			if data := v.Data(); data != nil {
				dataCopy = make([]byte, len(data))
				copy(dataCopy, data)
			}
			sidDecRef(sid)
			if pageVA != 0 {
				sys.ReleaseDelegatePage(pageVA, 1)
			}
			if dataCopy != nil {
				feedDisplay(fd, dataCopy)
			}
		}
	}()
	// File lane — reader hands each SyscallRequest to the SID-ordered worker
	// pool. Workers serve concurrent requests so a slow handler can't starve
	// unrelated requests behind it; the pool enforces same-SID FIFO with
	// exclusion (MAZ-156 — see the dispatch package for the guarantee).
	pool := dispatch.NewPool(fileLaneWorkers,
		func(w fileLaneWorkItem) int16 { return w.req.CallerPID },
		func(w fileLaneWorkItem) { serveFileLaneItem(handler, w) })
	go func() {
		defer pool.Close()
		// laneSeq stamps each SID's requests with their arrival order.
		// Reader-goroutine-local: this loop is the ONLY enqueuer, so no lock.
		// Entries are never deleted — bounded by the PID space (≤256).
		laneSeq := make(map[int16]uint64)
		for raw := range delegateCh {
			switch v := raw.(type) {
			case deathNotification:
				handleDeathNotification(v.deadSID)

			case stdinDecRefNotification:
				sidDecRef(v.sid)

			case idleFlushNotification:
				handler.pending.FlushOne()

			case processNotification:
				handler.handleProcessNotification(v.ev)

			case sys.SyscallRequest:
				req := v // capture by value for the worker
				sid := req.CallerPID
				// Take a refcount for the dispatch lifetime so concurrent
				// shepherd-death cleanup doesn't tear out state mid-call —
				// UNCONDITIONALLY. Classifying stdin reads here to skip the
				// wrap raced the FDT: a queued dup3 could retarget fd 0 to a
				// pipe before the read executed, and the pipe park then ran
				// with no refcount held, letting DropOwner sweep BEFORE the
				// park registered — a permanent zombie ParkSet entry. Stdin
				// reads keep their own inc/dec pair (sysRead → fulfillRead)
				// for the long-lived queue park on top of this dispatch pair.
				// The matching sidDecRef runs in serveFileLaneItem once
				// handle returns.
				sidIncRef(sid)
				seq := laneSeq[sid]
				laneSeq[sid] = seq + 1
				pool.Enqueue(fileLaneWorkItem{req: req, seq: seq})
			}
		}
	}()
	return dataCh
}

// addCRBeforeLF inserts \r before each \n for serial terminal compatibility.
func addCRBeforeLF(data []byte) []byte {
	n := 0
	for _, b := range data {
		if b == '\n' {
			n++
		}
	}
	if n == 0 {
		return data
	}
	out := make([]byte, len(data)+n)
	j := 0
	for _, b := range data {
		if b == '\n' {
			out[j] = '\r'
			j++
		}
		out[j] = b
		j++
	}
	return out
}

// MAZ-203 ingest probe state. The kernel claims each delegate slot with a
// per-TID generation that only ever increases — across caller incarnations
// too (prepareDelegateSlotForReuse increments, never resets) — so a request
// arriving with a generation at or below one already seen for the same TID is
// a duplicate delivery: the producer of the MAZ-201 stray replies, caught at
// ingest before the worker pool re-executes it. Fixed array (TIDs are
// positive int16), touched only on the ring-2 reader goroutine; mirrors the
// kernel's satellite-array convention rather than a growing map. dupReqCount
// rides each [DLG:dup-req] line so a soak can grade on the cumulative count
// (UART-direct, so it stays serial-visible after the soft-IRQ console takes
// klog).
var (
	lastDelegateGenByTID [1 << 15]uint32
	dupReqCount          uint64
)

// checkDelegateGenIngest applies the MAZ-203 duplicate-delivery check to one
// ring-2 delegate request. Reader-goroutine-only; requests are still
// forwarded by the caller so the downstream evidence ([DLG:gen-mismatch])
// stays correlated.
func checkDelegateGenIngest(req *sys.SyscallRequest) {
	g := req.Generation
	if g == 0 || g == ^uint32(0) || req.CallerTID < 0 {
		return
	}
	// MmapPageFlush continuation rounds deliberately reuse one generation
	// across every round of a single flush claim (mmap_writeback.go: "same
	// claim, same generation across rounds"), so gen equality is legitimate
	// there — a genuine duplicate of a flush round is probe A's job, not
	// this check's.
	if req.SysID == sysid.MmapPageFlush {
		return
	}
	slot := &lastDelegateGenByTID[req.CallerTID]
	if last := *slot; g <= last {
		// A slot generation that wrapped uint32 lands far below the
		// high-water mark; re-prime instead of flagging every subsequent
		// request on this TID forever (same wrap class the kernel-side
		// shadow handles with its 0 sentinel).
		if last-g > 1<<31 {
			*slot = g
			return
		}
		dupReqCount++
		sys.UartWriteString(fmt.Sprintf(
			"[DLG:dup-req] sid=%d tid=%d sysid=%d gen=%d last=%d count=%d\n",
			req.CallerPID, req.CallerTID, uint32(req.SysID), g, last, dupReqCount))
		return
	}
	*slot = g
}

// startUringDispatchers sets up four uring Dispatchers, one per ring,
// each with its own reader goroutine. Splitting traffic by class avoids
// a single-reader bottleneck where slow file-lane operations would
// backpressure pipe-buffered stdio (and vice versa).
//
//   - Ring 0: shepherd IPC (WM, fonts, death notifications, idle-flush
//     hints). Reader feeds the relevant typed channels. FS responses
//     are split out onto Ring 3 to avoid head-of-line blocking from
//     WM/Font traffic.
//   - Ring 2: blocking delegated syscalls (Read, Openat, Close, Mkdirat,
//     Fstat, MmapPageFill, Pwrite64, fd>2 Write, and MAZ-149 REDIRECTED
//     fd 1/2 Writes — capture-pipe routing via the FD table). Reader feeds
//     delegateCh; the file-lane workers drain it.
//   - Ring 3: console stdio Writes only (Write fd<=2, redirect bit clear).
//     Reader feeds stdoutCh; the stdout-lane goroutine consumes the bytes
//     fire-and-forget (display accumulator + SysReleaseDelegatePage — the
//     kernel already emitted to serial and answered the caller).
//   - Ring 1 (from ShepherdInit): fs IPC responses only (ProtoFSIPCResp →
//     fsClient.RespCh). Isolated so a backed-up WM/Font channel on
//     Ring 0 cannot deadlock fsclient callers.
//
// The kernel routes CONSOLE Write fd<=2 to ring 3 because the linux shepherd
// calls SysRegisterStdioWriteRing(3); redirected fd<=2 Writes deliberately
// stay on ring 2 (they are ordinary blocking delegates). All other delegated
// syscalls flow through ring 2 per their RegisterSyscallHandler ringIdx.
func startUringDispatchers(fsClient fsclient.FSClient, delegateCh chan any, stdoutCh chan sys.SyscallRequest, wmCh chan any, fontReplyCh chan any) {
	// Ring 0: shepherd IPC
	ipcDispatcher := uring.NewDispatcher() // ring 0 (default)
	ipcDispatcher.On(ipc.ProtoShepherdNotify, decodeRawPayload, wmCh)
	ipcDispatcher.On(ipc.ProtoFontResponse, decodeRawPayload, fontReplyCh)
	ipcDispatcher.OnDeath(func(deadSID int16) {
		fmt.Printf("[linux] shepherd %d died\n", deadSID)
		// Route through delegateCh so death handling runs on the file lane.
		delegateCh <- deathNotification{deadSID: deadSID}
	})
	// Kernel sends this just before WFI when no threads are ready.
	// Route to delegate handler so flush runs on the same goroutine as writes.
	decodeNoop := func(_ *ipc.UringIPCMsg) any { return nil }
	ipcDispatcher.OnFunc(ipc.ProtoIdleFlushHint, decodeNoop, func(v any) {
		select {
		case delegateCh <- idleFlushNotification{}:
		default: // drop if channel full — shepherd is already busy
		}
	})
	// Kernel-published process-lifecycle events (MAZ-71): child-exit and
	// exec-complete drive wait4's reaper (MAZ-80). Funnel onto the delegate
	// lane so the (non-goroutine-safe-against-ring-0) waiter map and the
	// reaper bookkeeping are only ever touched on the delegate-loop goroutine.
	// SIGCHLD (MAZ-89) hooks the same events in a follow-up.
	ipcDispatcher.OnFunc(ipc.ProtoProcessNotify, decodeProcessNotify, func(v any) {
		ev, ok := v.(ipc.ProcessNotification)
		if !ok {
			return
		}
		// Unconditional send (matches death routing) — the event must not be
		// dropped or a child would never be reaped.
		delegateCh <- processNotification{ev: ev}
	})
	ipcDispatcher.Start()
	fmt.Printf("[linux] uring dispatcher ring=0 started (ipc: WM/Font/Death/IdleHint)\n")

	// Ring 2: blocking delegated syscalls. Includes fd>2 Write and MAZ-149
	// redirected fd 1/2 Writes (the kernel routes only CONSOLE fd<=2 Writes
	// to ring 3 separately).
	delegateDispatcher := uring.NewDispatcherWithRing(2)
	delegateDispatcher.OnFunc(ipc.ProtoFSDelegateReq, sys.DecodeFSDelegateReq, func(v any) {
		req, ok := v.(sys.SyscallRequest)
		if !ok {
			return
		}
		checkDelegateGenIngest(&req)
		delegateCh <- v
	})
	delegateDispatcher.Start()
	fmt.Printf("[linux] uring dispatcher ring=2 started (delegated syscalls)\n")

	// Ring 3: console stdio Writes only (Write fd<=2 with the redirect bit
	// clear, via the SysRegisterStdioWriteRing override). The reader does the
	// minimum amount of work — hand the request to the stdout-lane goroutine
	// over stdoutCh and return — so console stdio can't be backpressured by a
	// busy file lane on ring 2.
	stdioDispatcher := uring.NewDispatcherWithRing(3)
	stdioDispatcher.OnFunc(ipc.ProtoFSDelegateReq, sys.DecodeFSDelegateReq, func(v any) {
		req, ok := v.(sys.SyscallRequest)
		if !ok {
			return
		}
		stdoutCh <- req
	})
	stdioDispatcher.Start()
	fmt.Printf("[linux] uring dispatcher ring=3 started (console stdio writes)\n")

	// Ring 3: fs responses only — isolated from WM/Font traffic on Ring 0
	// so a full WM channel can never deadlock fsclient callers.
	// Ring 1 fs responses are handled by the generic shepherd's dispatcher.
	// We bridge its RespCh above in MazarinMain — no second reader needed.
}

// decodeRawPayload copies the raw UringIPCMsg payload without interpreting it.
// The .maz decodes the font response in its own address space so concrete
// type assertions (wm.OpenFontReply, etc.) match its own type descriptors.
func decodeRawPayload(msg *ipc.UringIPCMsg) any {
	raw := make([]byte, len(msg.Payload))
	copy(raw, msg.Payload[:])
	return raw
}

// decodeProcessNotify decodes the kernel-published ProcessNotification payload
// for ProtoProcessNotify (MAZ-71). Returns the value (not a pointer) so the
// downstream callback can type-assert without aliasing the ring slot.
func decodeProcessNotify(msg *ipc.UringIPCMsg) any {
	return ipc.DecodeProcessNotification(msg)
}

// forceLinuxIOItab ensures the linker includes the LinuxIO interface type
// descriptor and all method wrappers for *LinuxIOInit.
//
//go:noinline
func forceLinuxIOItab(v any) {
	io, ok := v.(linuxio.LinuxIO)
	if !ok {
		return
	}
	_ = io.ReadChannel()
	_ = io.WriteChannel()
	_ = io.WMChannel()
	_ = io.FontReplyChannel()
	_ = io.NotifyChannel()
	io.SetChannels(nil, nil, nil, nil, nil) //nolint:staticcheck
	_ = io.GetRachelSID()
}

// lineAccumulator reads serial bytes and delegate messages, accumulates
// characters, and flushes complete lines (on \n) to the WriteCh.
func lineAccumulator(serialCh <-chan serial.SerialByte, delegateCh <-chan delegateMsg, writeCh chan<- linuxio.LineLine, notifyCh chan<- struct{}) {
	var stdoutBuf, stderrBuf []byte

	flush := func(fd byte) {
		buf := &stdoutBuf
		if fd == 2 {
			buf = &stderrBuf
		}
		if len(*buf) == 0 {
			return
		}
		line := make([]byte, len(*buf))
		copy(line, *buf)
		select {
		case writeCh <- linuxio.LineLine{Fd: fd, Data: line}:
			// Wake the runLoop's select non-blocking; if a poke is
			// already pending, the next drain() will pick up this
			// line along with the previous one.
			select {
			case notifyCh <- struct{}{}:
			default:
			}
		default:
			// WriteCh full — drop oldest line if channel is backed up.
		}
		*buf = nil
	}

	accum := func(b byte, fd byte) {
		buf := &stdoutBuf
		if fd == 2 {
			buf = &stderrBuf
		}
		*buf = append(*buf, b)
		if b == '\n' {
			flush(fd)
		}
	}

	for {
		select {
		case sb := <-serialCh:
			accum(sb.B, sb.Fd)

		case msg := <-delegateCh:
			for _, b := range msg.data {
				accum(b, msg.fd)
			}
		}
	}
}

func init() { mazhost.PinEntry(MazarinMain, MazarinShepherd) }

// shepherdInit holds the injection from the generic shepherd.
var shepherdInit mazhost.ShepherdInjector

// MazarinShepherd receives ring and fsclient info from the generic shepherd.
//
//go:noinline
func MazarinShepherd(injected any) error {
	init, ok := injected.(mazhost.ShepherdInjector)
	if !ok {
		return fmt.Errorf("linux: expected mazhost.ShepherdInjector, got %T", injected)
	}
	shepherdInit = init
	fmt.Printf("[linux] MazarinShepherd: ring0=%d ring1=%d sid=%d fsClient=%v\n",
		init.GetRing0().Number, init.GetRing1().Number, init.GetSID(), init.GetFSClient() != nil)
	return nil
}

func MazarinMain() {
	sys.MarkShepherdStart("linux")
	fmt.Printf("[linux] MazarinMain() entered\n")

	// Use the fsclient passed by the generic shepherd (already connected,
	// dispatcher on ring 1 feeding responses).
	fsClient := shepherdInit.GetFSClient()
	if fsClient == nil {
		panic("[linux] FATAL: FSClient is nil — ShepherdInit not received")
	}

	// 1. Wait for fs (needed by syscallHandler for file operations).
	if err := sys.WaitForShepherdReady("fs", sys.DependencyWaitSeconds); err != nil {
		panic(fmt.Sprintf("[linux] FATAL: fs: %v", err))
	}
	// 2. Wait for rachel (needed by linux-ui for window management).
	if err := sys.WaitForShepherdReady("rachel", sys.DependencyWaitSeconds); err != nil {
		panic(fmt.Sprintf("[linux] FATAL: rachel: %v", err))
	}
	rachelSID := sys.MustGetShepherdByName("rachel")

	// 3. Prepare LinuxIO injection struct — shepherd only provides rachelSID.
	// All font/glyph infrastructure lives in the .maz.
	ioInit := &linuxio.LinuxIOInit{
		RachelSIDVal: rachelSID,
	}

	// Force itab so cross-.maz type assertion works.
	forceLinuxIOItab(ioInit)

	// 4. Set up uring dispatchers BEFORE loading .maz.
	// Ring 0: kernel-allocated (already mapped).
	// Ring 1: fs responses (from ShepherdInit, already set up by generic shepherd).
	// Ring 2: blocking delegated syscalls (we create).
	// Ring 3: console stdio Writes, fire-and-forget (we create).
	if err := uring.Setup(2); err != nil {
		panic("[linux] uring.Setup(2) failed: " + err.Error())
	}
	if err := uring.Setup(3); err != nil {
		panic("[linux] uring.Setup(3) failed: " + err.Error())
	}
	// WM and font response messages go to temp channels that will be
	// forwarded to the .maz's channels after injection.
	tempWMCh := make(chan any, 8)
	tempFontReplyCh := make(chan any, 8)
	delegateCh := make(chan any, 8)
	// stdoutCh receives Write(fd≤2) requests so they bypass the file lane
	// and can be processed while the file lane is blocked on fsclient.
	stdoutCh := make(chan sys.SyscallRequest, 32)
	startUringDispatchers(fsClient, delegateCh, stdoutCh, tempWMCh, tempFontReplyCh)
	// fsClient is already connected by the generic shepherd (ShepherdInit).
	// 5. Load linux-ui.maz and inject LinuxIO.
	uiPath := sys.LoadMazByName("/linux-ui")
	fmt.Printf("[linux] loading linux-ui from %s...\n", uiPath)
	uiMain, uiInitAddr, uiErr := mazhost.LoadMazBootstrap(fsClient, uiPath)
	if uiErr != nil {
		panic(fmt.Sprintf("[linux] LoadMazBootstrap(linux-ui) failed: %v", uiErr))
	}

	if uiInitAddr != 0 {
		type funcval struct{ fn uintptr }
		fv := &funcval{fn: uiInitAddr}
		shepherdInit := *(*func(any) error)(unsafe.Pointer(&fv))
		if err := shepherdInit(ioInit); err != nil {
			panic(fmt.Sprintf("[linux] FATAL: linux-ui MazarinShepherd: %v", err))
		}
	}

	// Read channels back from the .maz-filled struct.
	writeCh := ioInit.WriteCh
	readCh := ioInit.ReadCh
	wmCh := ioInit.WMCh
	fontReplyCh := ioInit.FontReplyCh
	notifyCh := ioInit.NotifyCh

	if writeCh == nil || readCh == nil || wmCh == nil || fontReplyCh == nil || notifyCh == nil {
		panic("[linux] FATAL: linux-ui did not create channels")
	}

	// Forward WM and font messages from uring dispatcher to linux-ui's
	// typed []byte channels. The dispatcher produces any-wrapped []byte;
	// we extract the []byte here so the .maz doesn't need a cross-module
	// type assertion ([]byte type descriptors differ across .maz boundaries).
	go func() {
		for msg := range tempWMCh {
			if payload, ok := msg.([]byte); ok {
				wmCh <- payload
			}
		}
	}()
	go func() {
		for msg := range tempFontReplyCh {
			if payload, ok := msg.([]byte); ok {
				fontReplyCh <- payload
			}
		}
	}()

	// Launch linux-ui.maz goroutine.
	go uiMain()
	fmt.Printf("[linux] linux-ui.maz launched\n")

	// 6. Register syscall delegates.
	suppressSerialCopy = os.Getenv("SUPPRESS_SERIAL_STDIO_COPY") == "1"
	globalHandler = newSyscallHandler(fsClient)
	handler := globalHandler
	delegateErr := sys.RegisterSyscallHandlersWithRing(2,
		sysid.Write, sysid.Read, sysid.Openat, sysid.Close,
		sysid.Lseek, sysid.Fstat, sysid.Fstatat,
		sysid.Mkdirat, sysid.Unlinkat, sysid.Renameat,
		sysid.Ftruncate, sysid.Getdents64, sysid.Readlinkat,
		sysid.Faccessat, sysid.Fchmodat, sysid.Utimensat,
		sysid.Getcwd, sysid.Chdir, sysid.Fchdir,
		sysid.Ioctl,
		sysid.Statfs, sysid.Fstatfs, sysid.Fsync, sysid.Fdatasync,
		sysid.Flock, sysid.Pread64, sysid.Pwrite64,
		sysid.Execve, sysid.Wait4,
		sysid.Dup3, sysid.Fcntl,
		sysid.Pipe2,
	)
	if delegateErr != nil {
		panic(fmt.Sprintf("[linux] FATAL: RegisterSyscallHandlers: %v", delegateErr))
	}

	// Route console stdio Writes (Write fd<=2, redirect bit clear) to ring 3
	// (their own dedicated lane) instead of the file-lane ring (ring 2). The
	// kernel checks this on every Write delegate; fd>2 and redirected fd<=2
	// Writes still flow through ring 2.
	if err := sys.RegisterStdioWriteRing(3); err != nil {
		panic(fmt.Sprintf("[linux] FATAL: RegisterStdioWriteRing(3): %v", err))
	}

	delegateDataCh := startUringDelegateHandler(delegateCh, stdoutCh, handler)

	// 7. Serial port soft IRQ.
	serialCh, err := serial.Chars()
	if err != nil {
		panic(fmt.Sprintf("[linux] FATAL: serial.Chars: %v", err))
	}

	// 8. Signal readiness.
	sys.SetReady(true)
	sys.StartMemStatsLogger("linux", 0) // default 30s

	// 9. Line accumulator goroutine — serial + delegates -> WriteCh.
	go lineAccumulator(serialCh, delegateDataCh, writeCh, notifyCh)

	// 10. ReadChannel watcher — moves input lines from channel to queue.
	lineQueue := queue.New[[]byte]()
	go func() {
		for line := range readCh {
			if len(line) > 0 { // a reply without bytes would mean end of file
				lineQueue.Enqueue(line)
			}
		}
	}()

	// 11. Main goroutine becomes the stdin drainer.
	// Pairs input lines with outstanding read(0) requests.
	//
	// No wakeup is lost: Enqueue adds the item before it signals the queue's
	// one-deep Wake channel, and a signal that finds the channel full is
	// covered by the pending one, whose receive comes after the item was added.
	// Items left in one queue are paired when the other queue signals.
	for {
		select {
		case <-lineQueue.Wake():
		case <-reqQueue.Wake():
		}
		drainStdin(lineQueue, reqQueue, isDying, fulfillRead)
	}
}

// drainStdin gives typed input to waiting reads while there are both. A read
// gets at most one line; what does not fit stays first in line for the next
// read. A read of a dying shepherd gets nothing, so the input is not lost.
//
// Only one goroutine may call it: nobody else takes lines. Death cleanup takes
// requests from reqs on another goroutine.
func drainStdin(lines *queue.Queue[[]byte], reqs *queue.Queue[*readDataResponse], dying func(sid int16) bool, reply func(rdr *readDataResponse, n int)) {
	for lines.Len() > 0 {
		rdr, ok := reqs.Dequeue()
		if !ok {
			return
		}
		n := 0
		if !dying(rdr.callerSID) {
			line, _ := lines.Dequeue()
			n = copy(rdr.buf, line)
			if n < len(line) {
				lines.PushFront(line[n:])
			}
		}
		reply(rdr, n)
	}
}

// isDying reports whether the shepherd's death notification has come.
func isDying(sid int16) bool {
	sidStatesMu.Lock()
	defer sidStatesMu.Unlock()
	st := sidStates[sid]
	return st != nil && st.dying
}

// stdinDecRefCh carries SIDs back to the delegate handler goroutine for decRef.
// fulfillRead runs on the main goroutine but sidDecRef must run on the delegate
// handler goroutine for single-goroutine safety of sidStates.
var stdinDecRefCh = make(chan int16, 32)

// fulfillRead answers a pending read(0) that got n bytes and sends the
// callerSID to stdinDecRefCh for the delegate handler to do sidDecRef.
func fulfillRead(rdr *readDataResponse, n int) {
	rdr.req.Reply(int64(n))
	stdinDecRefCh <- rdr.callerSID
}
