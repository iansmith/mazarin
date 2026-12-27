package main

import (
	"encoding/binary"
	"fmt"
	"math"
	"syscall"
	"time"
	"unsafe"

	"mazzy/mazarin/uring"
	"mazzy/shared/fs/ext2"
	"mazzy/shared/ipc"
)

const maxFSHandles = 256

// fsHandle tracks one open file on the fs side.
type fsHandle struct {
	kind  mountKind
	inum  uint32 // ext2 inode number
	size  uint32
	ftype uint8 // ext2.FTFile or ext2.FTDir
	isDir bool
	path  string // recorded for diagnostic prints when read returns EISDIR

	// file is the open ext2 file cached across FSOpRead chunks, so a chunked
	// ReadFile pays the inode read once per handle instead of once per 64 KB
	// chunk (MAZ-165). Only populated for mountRoot handles: the root fs is
	// mounted read-only, so the cached inode can never go stale; tmp is a
	// ramdisk where the per-chunk OpenInum costs no device I/O, and skipping
	// the cache there sidesteps write/truncate coherence entirely.
	file *ext2.File
}

// fsIPCConn tracks one connected shepherd's IPC state.
type fsIPCConn struct {
	sid      int16   // sender shepherd ID
	dataVA   uintptr // shared data area VA in our (fs's) address space
	dataLen  int
	respRing uint8 // uring ring for responses (from FSOpConnect handshake)
	handles  [maxFSHandles]*fsHandle
	nextHnd  uint32
}

func (c *fsIPCConn) dataArea() []byte {
	return unsafe.Slice((*byte)(unsafe.Pointer(c.dataVA)), c.dataLen)
}

// --- Handle table (per-connection) ---

func (c *fsIPCConn) allocHandle(h *fsHandle) uint32 {
	for i := uint32(0); i < maxFSHandles; i++ {
		idx := (c.nextHnd + i) % maxFSHandles
		if c.handles[idx] == nil {
			c.handles[idx] = h
			c.nextHnd = (idx + 1) % maxFSHandles
			return idx + 1 // 1-based
		}
	}
	return 0
}

func (c *fsIPCConn) getHandle(handle uint32) *fsHandle {
	if handle == 0 || handle > maxFSHandles {
		return nil
	}
	return c.handles[handle-1]
}

func (c *fsIPCConn) freeHandle(handle uint32) {
	if handle > 0 && handle <= maxFSHandles {
		if h := c.handles[handle-1]; h != nil && h.file != nil {
			h.file.Close()
			h.file = nil
		}
		c.handles[handle-1] = nil
	}
}

// --- Uring IPC server ---

// fsIPCServer manages per-shepherd connections and processes file operation
// requests delivered via uring (ProtoFSIPCReq). Each connected shepherd has
// its own handle table and shared data area.
type fsIPCServer struct {
	conns map[int16]*fsIPCConn
}

func newFsIPCServer() *fsIPCServer {
	return &fsIPCServer{
		conns: make(map[int16]*fsIPCConn),
	}
}

// DecodeReq is the uring Dispatcher decoder for ProtoFSIPCReq messages.
// Returns a fsIPCRequest wrapping the payload and sender info.
func DecodeReq(msg *ipc.UringIPCMsg) any {
	return fsIPCRequest{
		senderSID: msg.SenderSID,
		payload:   *ipc.DecodeFSIPCReq(msg),
	}
}

// fsIPCRequest pairs a decoded payload with sender identification.
type fsIPCRequest struct {
	senderSID int16
	payload   ipc.FSIPCReqPayload
}

// Serve-time telemetry (MAZ-165): accumulated by recordServeStats and printed
// once per svcStatsEvery requests, so the serial cost is amortized to ~one
// line per 1000 requests. utilization = svcTotal / wall distinguishes a
// saturated serve loop (requests queue behind each other) from an idle one
// (per-trip time is wake/queue latency outside fs).
var (
	svcCount     int
	svcTotal     time.Duration
	svcMax       time.Duration
	svcLastPrint time.Time
)

const (
	svcStatsEvery    = 1000
	svcStatsInterval = 10 * time.Second
	svcSlowThreshold = time.Second
)

// recordServeStats folds one served request into the aggregate and prints the
// SLOW line for requests over svcSlowThreshold. respondStart is the instant
// respond() was entered, splitting serve time from respond time; it is zero if
// the request returned before responding.
func recordServeStats(req *ipc.FSIPCReqPayload, sid int16, t0, respondStart time.Time) {
	dt := time.Since(t0)
	if dt > svcSlowThreshold {
		respondMs := int64(0)
		if !respondStart.IsZero() {
			respondMs = time.Since(respondStart).Milliseconds()
		}
		fmt.Printf("[fs:svc] SLOW op=%d sid=%d dt=%dms respond=%dms arg0=%d arg1=%d handle=%d pathlen=%d\n",
			req.Op, sid, dt.Milliseconds(), respondMs,
			req.Arg0, req.Arg1, req.Handle, req.PathLen)
	}
	svcCount++
	svcTotal += dt
	if dt > svcMax {
		svcMax = dt
	}
	// Time-gate the aggregate line: at steady-state request rates the count
	// gate alone would print every ~60 ms, and sync serial is expensive
	// (IRQ-masked busy-spin).
	if svcCount%svcStatsEvery != 0 {
		return
	}
	wall := time.Since(svcLastPrint)
	if svcLastPrint.IsZero() {
		wall = svcTotal
	} else if wall < svcStatsInterval {
		return
	}
	util := 0
	if wall > 0 {
		util = int(svcTotal * 100 / wall)
	}
	fmt.Printf("[fs:svc] n=%d svcTotal=%dms max=%dms wall=%dms util=%d%%\n",
		svcCount, svcTotal.Milliseconds(), svcMax.Milliseconds(), wall.Milliseconds(), util)
	svcTotal, svcMax = 0, 0
	svcLastPrint = time.Now()
}

// processRequest handles one uring-delivered file operation request.
func (s *fsIPCServer) processRequest(raw fsIPCRequest, mt *mountTable) {
	t0 := time.Now()
	var respondStart time.Time
	defer func() { recordServeStats(&raw.payload, raw.senderSID, t0, respondStart) }()

	req := &raw.payload
	sid := raw.senderSID

	// Handle OpConnect — establish a new connection.
	if req.Op == ipc.FSOpConnect {
		s.handleConnect(sid, req)
		return
	}

	conn := s.conns[sid]
	if conn == nil {
		fmt.Printf("[fs:ipc] request from unconnected SID=%d, dropping\n", sid)
		return
	}

	var resp ipc.FSIPCRespPayload
	resp.ReqID = req.ReqID

	switch req.Op {
	case ipc.FSOpOpen:
		s.ipcOpen(conn, req, &resp, mt)
	case ipc.FSOpClose:
		s.ipcClose(conn, req, &resp, mt)
	case ipc.FSOpRead:
		s.ipcRead(conn, req, &resp, mt)
	case ipc.FSOpWrite:
		s.ipcWrite(conn, req, &resp, mt)
	case ipc.FSOpStat:
		s.ipcStat(conn, req, &resp, mt)
	case ipc.FSOpFstat:
		s.ipcFstat(conn, req, &resp, mt)
	case ipc.FSOpMkdir:
		s.ipcMkdir(conn, req, &resp, mt)
	case ipc.FSOpRemove:
		s.ipcRemove(conn, req, &resp, mt)
	case ipc.FSOpRename:
		s.ipcRename(conn, req, &resp, mt)
	case ipc.FSOpReadDir:
		s.ipcReadDir(conn, req, &resp, mt)
	case ipc.FSOpAccess:
		s.ipcAccess(conn, req, &resp, mt)
	case ipc.FSOpResolve:
		s.ipcResolve(conn, req, &resp, mt)
	case ipc.FSOpSetMode:
		s.ipcSetMode(conn, req, &resp, mt)
	case ipc.FSOpSetTimes:
		s.ipcSetTimes(conn, req, &resp, mt)
	case ipc.FSOpSync:
		s.ipcSync(conn, req, &resp, mt)
	case ipc.FSOpTruncate:
		s.ipcTruncate(conn, req, &resp, mt)
	case ipc.FSOpStatfs:
		s.ipcStatfs(conn, req, &resp, mt)
	default:
		resp.Err = -38 // ENOSYS
	}

	respondStart = time.Now()
	s.respond(sid, &resp)
}

// handleConnect registers a new shepherd connection.
func (s *fsIPCServer) handleConnect(sid int16, req *ipc.FSIPCReqPayload) {
	s.conns[sid] = &fsIPCConn{
		sid:      sid,
		dataVA:   uintptr(req.DataVA),
		dataLen:  int(req.DataLen),
		respRing: req.RespRing,
	}
	// MAZ-136: per-connect "[fs] IPC connect" line silenced (serial-cost).

	resp := ipc.FSIPCRespPayload{ReqID: req.ReqID}
	s.respond(sid, &resp)
}

// respond sends a ProtoFSIPCResp back to the requesting shepherd via uring.
//
// `uring.Send` already retries internally up to `sendMaxAttempts` (3) with
// `sendPerAttemptMs` (10 ms) pacing on EAGAIN — total ~30 ms. That budget is
// fine for foreground senders that will return the error to a Go caller, but
// not for fs's reply path: the receiver (linux's worker) is parked on
// `<-RespCh` and will never get the reply if we drop it. Dropping the reply
// strands the worker forever holding its per-shepherd lock and produces the
// concurrent-boot wedge symptom.
//
// On EAGAIN we retry with a longer total budget (~3 s) so that brief
// ring-3 (RingFSResp) backpressure spikes don't cost a silent drop. On any non-EAGAIN error (target dead, etc.), we log and
// give up — those are terminal.
func (s *fsIPCServer) respond(sid int16, resp *ipc.FSIPCRespPayload) {
	conn := s.conns[sid]
	if conn == nil {
		fmt.Printf("[fs:ipc] respond SID=%d: no connection — dropping reply\n", sid)
		return
	}
	ring := conn.respRing
	if ring == 0 {
		ring = uint8(ipc.RingFSResp)
	}
	msg := ipc.EncodeFSIPCResp(resp)
	const respondMaxAttempts = 100 // 100 × 30 ms ≈ 3 s total budget
	const respondPerAttemptMs = 30 * time.Millisecond
	for attempt := 0; attempt < respondMaxAttempts; attempt++ {
		err := uring.SendWithRing(int(sid), &msg, int(ring))
		if err == nil {
			if attempt > 0 {
				fmt.Printf("[fs:ipc] respond SID=%d retried, attempts=%d\n", sid, attempt+1)
			}
			return
		}
		if err != syscall.EAGAIN {
			fmt.Printf("[fs:ipc] respond SID=%d failed (terminal): %v\n", sid, err)
			return
		}
		time.Sleep(respondPerAttemptMs)
	}
	fmt.Printf("[fs:ipc] respond SID=%d EAGAIN exhausted after %d attempts (~%dms total) — DROPPING reply, worker will wedge\n",
		sid, respondMaxAttempts, respondMaxAttempts*30)
}

// pathFromReq reads the null-terminated path from the connection's data area.
func pathFromReq(conn *fsIPCConn, req *ipc.FSIPCReqPayload) string {
	if req.PathLen == 0 {
		return ""
	}
	area := conn.dataArea()
	n := int(req.PathLen)
	if n > len(area) {
		n = len(area)
	}
	// Strip null terminator.
	for i := 0; i < n; i++ {
		if area[i] == 0 {
			return string(area[:i])
		}
	}
	return string(area[:n])
}

// --- Operation handlers ---

func (s *fsIPCServer) ipcOpen(conn *fsIPCConn, req *ipc.FSIPCReqPayload, resp *ipc.FSIPCRespPayload, mt *mountTable) {
	path := pathFromReq(conn, req)
	kind, relPath := mt.resolve(path)
	fsys := mt.getFS(kind)
	flags := req.Flags
	mode := uint16(req.Mode)

	const oCREAT = 0x40
	const oEXCL = 0x80

	inum, err := fsys.ResolveInode(relPath)
	if err != nil {
		if err == ext2.ErrNotFound && (flags&oCREAT) != 0 {
			f, createErr := fsys.Create(relPath, mode|ext2.PermOwnerRW)
			if createErr != nil {
				resp.Err = ext2ToErrno(createErr)
				return
			}
			newInum := f.InodeNum()
			h := &fsHandle{kind: kind, inum: newInum, size: f.Size(), ftype: ext2.FTFile, path: path}
			f.Close()
			handle := conn.allocHandle(h)
			if handle == 0 {
				// Per-conn handle table is full. Linux returns EMFILE here,
				// but the file open is supposed to be atomic — either
				// fully succeed or leave no trace. We've already added a
				// dirent + allocated an inode in Create, so undo both
				// before returning the error. Without this rollback the
				// caller sees EMFILE while the file persists on disk with
				// no pin, which can later be GC'd by callers like bleve's
				// removeOldZapFiles even though they think the create
				// failed cleanly.
				if rmErr := fsys.Remove(relPath); rmErr != nil {
					fmt.Printf("[fs:open EMFILE-rollback] path=%q inum=%d Remove err=%v\n",
						path, newInum, rmErr)
				}
				resp.Err = -24 // EMFILE
				return
			}
			fsys.PinInode(h.inum)
			// Pack the file's ID into Result0 upper 32 bits so the linux
			// shepherd can key its mmap page cache and its pending writes
			// by file rather than fd. Linux semantics keep mmap pages alive
			// across close, so fd reuse must not collide.
			resp.Result0 = uint64(ipc.FileID(kind.dev(), h.inum))<<32 | uint64(handle)
			resp.Result1 = uint64(h.ftype)<<32 | uint64(h.size)
			return
		}
		resp.Err = ext2ToErrno(err)
		return
	}

	// Linux semantics: open(path, O_CREAT|O_EXCL) returns EEXIST when the
	// file already exists. Caller relies on this for atomic "create-only"
	// patterns (lock files, fresh segment files). Returning the existing
	// handle silently violates the contract.
	if (flags & (oCREAT | oEXCL)) == (oCREAT | oEXCL) {
		resp.Err = -17 // EEXIST
		return
	}
	inode, err := fsys.ReadInode(inum)
	if err != nil {
		resp.Err = ext2ToErrno(err)
		return
	}

	// Linux semantics: open(dir_path, O_RDWR|O_WRONLY) returns EISDIR.
	// Without this check, ipcOpen happily returns a handle whose ftype=FTDir,
	// and the caller's eventual write hits "is a directory" deep in ext2 — far
	// from where the path resolved. Surfacing EISDIR at open time identifies
	// the offending path immediately and gives bleve the standard error it
	// already knows how to handle.
	const oWRONLY = 0x1
	const oRDWR = 0x2
	if inode.IsDir() && (flags&(oWRONLY|oRDWR)) != 0 {
		fmt.Printf("[fs:open EISDIR-on-write] path=%q inum=%d flags=0x%x mode=0x%x\n",
			path, inum, flags, inode.Mode)
		resp.Err = -21 // EISDIR
		return
	}
	if kind == mountRoot && flags&(oWRONLY|oRDWR) != 0 {
		resp.Err = -30 // EROFS
		return
	}

	h := &fsHandle{kind: kind, inum: inum, size: inode.Size, ftype: ext2.FTFile, isDir: inode.IsDir(), path: path}
	if inode.IsDir() {
		h.ftype = ext2.FTDir
	}
	handle := conn.allocHandle(h)
	if handle == 0 {
		resp.Err = -24
		return
	}
	fsys.PinInode(h.inum)
	resp.Result0 = uint64(ipc.FileID(kind.dev(), h.inum))<<32 | uint64(handle)
	resp.Result1 = uint64(h.ftype)<<32 | uint64(h.size)
}

func (s *fsIPCServer) ipcClose(conn *fsIPCConn, req *ipc.FSIPCReqPayload, resp *ipc.FSIPCRespPayload, mt *mountTable) {
	if h := conn.getHandle(req.Handle); h != nil {
		if err := mt.getFS(h.kind).UnpinInode(h.inum); err != nil {
			fmt.Printf("[fs:ipc] UnpinInode(%d) failed: %v\n", h.inum, err)
		}
	}
	conn.freeHandle(req.Handle)
}

func (s *fsIPCServer) ipcRead(conn *fsIPCConn, req *ipc.FSIPCReqPayload, resp *ipc.FSIPCRespPayload, mt *mountTable) {
	h := conn.getHandle(req.Handle)
	if h == nil {
		resp.Err = -9 // EBADF
		return
	}
	area := conn.dataArea()
	offset := req.Arg0
	count := int(req.Arg1)
	if count > len(area) {
		count = len(area)
	}

	fsys := mt.getFS(h.kind)
	f := h.file
	if f == nil {
		var err error
		f, err = fsys.OpenInum(h.inum)
		if err != nil {
			resp.Err = ext2ToErrno(err)
			return
		}
		if h.kind == mountRoot {
			h.file = f // read-only mount — inode cannot go stale (see fsHandle)
		} else {
			defer f.Close()
		}
	}
	n, err := f.ReadAt(area[:count], int64(offset))
	if err != nil && err != ext2.ErrEndOfFile {
		// Diagnostic: scorch merger has been mmap'ing handles whose
		// inum points at a directory — log path/inum/ftype/isDir to
		// identify the bad open.
		if err == ext2.ErrNotFile {
			fmt.Printf("[fs:read EISDIR] handle=%d path=%q inum=%d ftype=%d isDir=%v openSize=%d offset=%d count=%d\n",
				req.Handle, h.path, h.inum, h.ftype, h.isDir, h.size, offset, count)
		}
		resp.Err = ext2ToErrno(err)
		return
	}
	resp.DataLen = uint32(n)
}

func (s *fsIPCServer) ipcWrite(conn *fsIPCConn, req *ipc.FSIPCReqPayload, resp *ipc.FSIPCRespPayload, mt *mountTable) {
	h := conn.getHandle(req.Handle)
	if h == nil {
		resp.Err = -9
		return
	}
	area := conn.dataArea()
	offset := req.Arg0
	count := int(req.DataLen)
	if count > len(area) {
		count = len(area)
	}

	fsys := mt.getFS(h.kind)
	f, err := fsys.OpenInum(h.inum)
	if err != nil {
		resp.Err = ext2ToErrno(err)
		return
	}
	defer f.Close()
	if req.Flags&ipc.FSWriteAppend != 0 {
		offset = uint64(f.Size())
	}
	if offset > math.MaxUint32-uint64(count) { // sizes are 32 bits
		resp.Err = -27 // EFBIG
		return
	}
	_ = f.Seek(offset)
	n, err := f.Write(area[:count])
	h.size = f.Size()
	if err != nil && n == 0 {
		resp.Err = ext2ToErrno(err)
		return
	}
	// After a partial write the caller gets the count, as from write(2). The
	// write of the rest fails for the same reason and reports it.
	resp.Result0 = uint64(n)
	resp.Result1 = offset
}

func (s *fsIPCServer) ipcStat(conn *fsIPCConn, req *ipc.FSIPCReqPayload, resp *ipc.FSIPCRespPayload, mt *mountTable) {
	path := pathFromReq(conn, req)
	kind, relPath := mt.resolve(path)
	fsys := mt.getFS(kind)

	inum, err := fsys.ResolveInode(relPath)
	if err != nil {
		resp.Err = ext2ToErrno(err)
		return
	}
	inode, err := fsys.ReadInode(inum)
	if err != nil {
		resp.Err = ext2ToErrno(err)
		return
	}
	writeStatBuf(conn.dataArea(), inode, kind.dev(), inum)
	resp.DataLen = 128
}

func (s *fsIPCServer) ipcFstat(conn *fsIPCConn, req *ipc.FSIPCReqPayload, resp *ipc.FSIPCRespPayload, mt *mountTable) {
	h := conn.getHandle(req.Handle)
	if h == nil {
		resp.Err = -9
		return
	}

	fsys := mt.getFS(h.kind)
	inode, err := fsys.ReadInode(h.inum)
	if err != nil {
		resp.Err = ext2ToErrno(err)
		return
	}
	writeStatBuf(conn.dataArea(), inode, h.kind.dev(), h.inum)
	resp.DataLen = 128
}

func (s *fsIPCServer) ipcMkdir(conn *fsIPCConn, req *ipc.FSIPCReqPayload, resp *ipc.FSIPCRespPayload, mt *mountTable) {
	path := pathFromReq(conn, req)
	kind, relPath := mt.resolve(path)
	// An empty relPath means path is exactly a mount-point root — it already exists.
	if relPath == "" || relPath == "/" {
		resp.Err = -17 // EEXIST
		return
	}
	fsys := mt.getFS(kind)
	err := fsys.Mkdir(relPath, uint16(req.Mode))
	resp.Err = ext2ToErrno(err)
}

func (s *fsIPCServer) ipcRemove(conn *fsIPCConn, req *ipc.FSIPCReqPayload, resp *ipc.FSIPCRespPayload, mt *mountTable) {
	path := pathFromReq(conn, req)
	kind, relPath := mt.resolve(path)
	fsys := mt.getFS(kind)
	err := fsys.Remove(relPath)
	resp.Err = ext2ToErrno(err)
}

func (s *fsIPCServer) ipcRename(conn *fsIPCConn, req *ipc.FSIPCReqPayload, resp *ipc.FSIPCRespPayload, mt *mountTable) {
	// Data area contains "oldpath\0newpath\0". Arg0 = offset of newpath.
	area := conn.dataArea()
	newOff := int(req.Arg0)
	if newOff <= 0 || newOff >= len(area) {
		resp.Err = -22 // EINVAL
		return
	}
	// Extract old path.
	var oldPath string
	for i := 0; i < newOff; i++ {
		if area[i] == 0 {
			oldPath = string(area[:i])
			break
		}
	}
	// Extract new path.
	var newPath string
	for i := newOff; i < len(area); i++ {
		if area[i] == 0 {
			newPath = string(area[newOff:i])
			break
		}
	}
	if oldPath == "" || newPath == "" {
		resp.Err = -22 // EINVAL
		return
	}
	// Both paths must resolve to the same mount.
	oldKind, oldRel := mt.resolve(oldPath)
	newKind, newRel := mt.resolve(newPath)
	if oldKind != newKind {
		resp.Err = -18 // EXDEV — cross-device rename
		return
	}
	fsys := mt.getFS(oldKind)
	err := fsys.Rename(oldRel, newRel)
	resp.Err = ext2ToErrno(err)
}

func (s *fsIPCServer) ipcReadDir(conn *fsIPCConn, req *ipc.FSIPCReqPayload, resp *ipc.FSIPCRespPayload, mt *mountTable) {
	h := conn.getHandle(req.Handle)
	if h == nil {
		resp.Err = -9
		return
	}
	if !h.isDir {
		resp.Err = -20 // ENOTDIR
		return
	}

	fsys := mt.getFS(h.kind)
	entries, err := fsys.ReadDir(h.inum)
	if err != nil {
		resp.Err = ext2ToErrno(err)
		return
	}
	startIdx := int(req.Arg0)
	n, count := marshalDirents(conn.dataArea(), entries, startIdx)
	resp.DataLen = uint32(n)
	resp.Result0 = uint64(count)
}

func (s *fsIPCServer) ipcAccess(conn *fsIPCConn, req *ipc.FSIPCReqPayload, resp *ipc.FSIPCRespPayload, mt *mountTable) {
	path := pathFromReq(conn, req)
	kind, relPath := mt.resolve(path)
	fsys := mt.getFS(kind)
	inum, err := fsys.ResolveInode(relPath)
	if err != nil {
		resp.Err = ext2ToErrno(err)
		return
	}
	inode, err := fsys.ReadInode(inum)
	if err != nil {
		resp.Err = ext2ToErrno(err)
		return
	}
	// Every program runs as root: it may read and write what the mount lets
	// it, and run a file that somebody may run.
	const xOK, wOK = 1, 2
	switch {
	case req.Mode&wOK != 0 && kind == mountRoot:
		resp.Err = -30 // EROFS
	case req.Mode&xOK != 0 && !inode.IsDir() && inode.Mode&0o111 == 0:
		resp.Err = -13 // EACCES
	}
}

func (s *fsIPCServer) ipcResolve(conn *fsIPCConn, req *ipc.FSIPCReqPayload, resp *ipc.FSIPCRespPayload, mt *mountTable) {
	path := pathFromReq(conn, req)
	kind, relPath := mt.resolve(path)
	fsys := mt.getFS(kind)

	inum, err := fsys.ResolveInode(relPath)
	if err != nil {
		resp.Err = resolveErrno(path, inum, err)
		return
	}
	inode, err := fsys.ReadInode(inum)
	if err != nil {
		resp.Err = resolveErrno(path, inum, err)
		return
	}
	isDir := uint64(0)
	if inode.IsDir() {
		isDir = 1
	}
	resp.Result0 = isDir
	resp.Result1 = uint64(inode.Size)
}

// resolveErrno maps a Resolve failure to its errno, logging the EINVAL case.
// MAZ-206: fti's scratch-dir chdir died on EINVAL once in 38 boots, and
// ErrInvalidPath/ErrInvalidInode here is one of its two candidate sources;
// the line names the path and inode so the next one is attributable.
func resolveErrno(path string, inum uint32, err error) int32 {
	errno := ext2ToErrno(err)
	if errno == -22 {
		fmt.Printf("[fs:resolve] EINVAL path=%q inum=%d err=%v\n", path, inum, err)
	}
	return errno
}

func (s *fsIPCServer) ipcSetMode(conn *fsIPCConn, req *ipc.FSIPCReqPayload, resp *ipc.FSIPCRespPayload, mt *mountTable) {
	path := pathFromReq(conn, req)
	kind, relPath := mt.resolve(path)
	fsys := mt.getFS(kind)
	resp.Err = ext2ToErrno(fsys.SetMode(relPath, uint16(req.Mode)))
}

func (s *fsIPCServer) ipcSetTimes(conn *fsIPCConn, req *ipc.FSIPCReqPayload, resp *ipc.FSIPCRespPayload, mt *mountTable) {
	fsys, _, inum, errno := target(conn, req, mt)
	if errno != 0 {
		resp.Err = errno
		return
	}
	seconds := func(arg uint64) *uint32 {
		if arg == ipc.FSTimeKeep {
			return nil
		}
		t := uint32(min(arg, math.MaxUint32))
		return &t
	}
	resp.Err = ext2ToErrno(fsys.SetTimes(inum, seconds(req.Arg0), seconds(req.Arg1)))
}

// target finds the file a request names by path, or by handle when it has no
// path.
func target(conn *fsIPCConn, req *ipc.FSIPCReqPayload, mt *mountTable) (*ext2.FileSystem, mountKind, uint32, int32) {
	if req.PathLen == 0 {
		h := conn.getHandle(req.Handle)
		if h == nil {
			return nil, 0, 0, -9 // EBADF
		}
		return mt.getFS(h.kind), h.kind, h.inum, 0
	}
	kind, relPath := mt.resolve(pathFromReq(conn, req))
	fsys := mt.getFS(kind)
	inum, err := fsys.ResolveInode(relPath)
	return fsys, kind, inum, ext2ToErrno(err)
}

// ipcStatfs writes a struct statfs, which is 15 64-bit words on both
// architectures.
func (s *fsIPCServer) ipcStatfs(conn *fsIPCConn, req *ipc.FSIPCReqPayload, resp *ipc.FSIPCRespPayload, mt *mountTable) {
	fsys, kind, _, errno := target(conn, req, mt)
	if errno != 0 {
		resp.Err = errno
		return
	}
	sb := fsys.Superblock()
	const stRDONLY, stVALID = 0x1, 0x20
	flags := uint64(stVALID)
	if kind == mountRoot {
		flags |= stRDONLY
	}
	buf := conn.dataArea()[:0]
	for _, v := range [15]uint64{
		uint64(sb.Magic),              // f_type
		uint64(fsys.BlockSizeBytes()), // f_bsize
		uint64(sb.BlocksCount),        // f_blocks
		uint64(sb.FreeBlocksCount),    // f_bfree
		uint64(sb.FreeBlocksCount - min(sb.RBlocksCount, sb.FreeBlocksCount)), // f_bavail
		uint64(sb.InodesCount),        // f_files
		uint64(sb.FreeInodesCount),    // f_ffree
		kind.dev(),                    // f_fsid
		255,                           // f_namelen
		uint64(fsys.BlockSizeBytes()), // f_frsize
		flags,                         // f_flags
	} {
		buf = binary.LittleEndian.AppendUint64(buf, v)
	}
	resp.DataLen = uint32(len(buf))
}

func (s *fsIPCServer) ipcSync(_ *fsIPCConn, _ *ipc.FSIPCReqPayload, resp *ipc.FSIPCRespPayload, mt *mountTable) {
	if mt.tmpFS != nil {
		resp.Err = ext2ToErrno(mt.tmpFS.Sync())
	}
}

func (s *fsIPCServer) ipcTruncate(conn *fsIPCConn, req *ipc.FSIPCReqPayload, resp *ipc.FSIPCRespPayload, mt *mountTable) {
	h := conn.getHandle(req.Handle)
	if h == nil {
		resp.Err = -9 // EBADF
		return
	}
	fsys := mt.getFS(h.kind)
	if req.Arg0 > math.MaxUint32 {
		resp.Err = -27 // EFBIG
		return
	}
	newSize := uint32(req.Arg0)
	if err := fsys.Truncate(h.inum, newSize); err != nil {
		resp.Err = ext2ToErrno(err)
		return
	}
	h.size = newSize
}

// --- Helpers ---

// ext2ToErrno converts ext2 errors to negative errno (int32).
func ext2ToErrno(err error) int32 {
	if err == nil {
		return 0
	}
	switch err {
	case ext2.ErrNotFound:
		return -2
	case ext2.ErrExists:
		return -17
	case ext2.ErrNotDir:
		return -20
	case ext2.ErrNotFile:
		return -21
	case ext2.ErrNoSpace:
		return -28
	case ext2.ErrNoInodes:
		return -28
	case ext2.ErrNotEmpty:
		return -39
	case ext2.ErrNameTooLong:
		return -36
	case ext2.ErrReadOnly:
		return -30
	case ext2.ErrInvalidPath:
		return -22
	case ext2.ErrInvalidInode:
		return -22
	case ext2.ErrEndOfFile:
		return 0
	default:
		return -5 // EIO
	}
}

// direntType returns the d_type of a linux_dirent64 (DT_REG, DT_DIR, ...) for
// the type ext2 keeps in a directory entry. The two number them differently.
func direntType(ft uint8) byte {
	switch ft {
	case ext2.FTFile:
		return 8
	case ext2.FTDir:
		return 4
	case ext2.FTChar:
		return 2
	case ext2.FTBlk:
		return 6
	case ext2.FTFifo:
		return 1
	case ext2.FTSock:
		return 12
	case ext2.FTLink:
		return 10
	}
	return 0 // DT_UNKNOWN: the caller asks stat
}

// marshalDirents writes ext2 directory entries as linux_dirent64 into buf.
// Starts from startIdx, returns (bytes written, entries written).
func marshalDirents(buf []byte, entries []ext2.DirEntry, startIdx int) (int, int) {
	le := binary.LittleEndian
	off := 0
	count := 0
	for i := startIdx; i < len(entries); i++ {
		de := &entries[i]
		nameLen := len(de.Name)
		reclen := 8 + 8 + 2 + 1 + nameLen + 1 // ino + off + reclen + type + name + null
		reclen = (reclen + 7) &^ 7            // align to 8
		if off+reclen > len(buf) {
			break
		}
		le.PutUint64(buf[off:], uint64(de.Inode))
		le.PutUint64(buf[off+8:], uint64(i+1))
		le.PutUint16(buf[off+16:], uint16(reclen))
		buf[off+18] = direntType(de.FileType)
		copy(buf[off+19:], de.Name)
		buf[off+19+nameLen] = 0
		for j := off + 19 + nameLen + 1; j < off+reclen; j++ {
			buf[j] = 0
		}
		off += reclen
		count++
	}
	return off, count
}
