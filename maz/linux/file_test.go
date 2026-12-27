package main

import (
	"encoding/binary"
	"testing"
	"time"
	"unsafe"

	"mazzy/maz/linux/internal/fdtable"
	"mazzy/mazarin/fsclient"
	"mazzy/mazarin/sys"
	"mazzy/shared/ipc"
	"mazzy/shared/queue"
	"mazzy/shared/sysid"
)

const testSID = 5

// fakeFS keeps files in memory. Its embedded interface is nil: a call these
// tests do not expect panics.
type fakeFS struct {
	fsclient.FSClient
	files   map[string]*fakeFile
	handles map[uint32]*fakeFile
	next    uint32
	room    int              // bytes the disk still takes
	full    bool             // no file can grow
	fail    map[string]int32 // errno of an operation by name
	syncs   int
	statted func() // called once, after the next Stat has its answer
}

type fakeFile struct {
	inum         uint32
	data         []byte
	atime, mtime uint64
}

func (f *fakeFS) DataLen() int { return 64 }

func (f *fakeFS) failing(op string) error {
	if e := f.fail[op]; e != 0 {
		return fsclient.ErrnoErr(e)
	}
	return nil
}

func (f *fakeFS) Open(path string, flags, mode uint32) (uint32, uint32, uint8, uint32, error) {
	file := f.files[path]
	if file == nil {
		if flags&0x40 == 0 {
			return 0, 0, 0, 0, fsclient.ErrnoErr(-2)
		}
		file = &fakeFile{inum: uint32(len(f.files) + 12)}
		f.files[path] = file
	}
	f.next++
	f.handles[f.next] = file
	return f.next, file.inum, fdtable.FtFile, uint32(len(file.data)), nil
}

func (f *fakeFS) Close(h uint32) error {
	if f.handles[h] == nil {
		return fsclient.ErrnoErr(-9)
	}
	delete(f.handles, h)
	return nil
}

func (f *fakeFS) Write(h uint32, off int64, data []byte) (int, error) {
	file := f.handles[h]
	if file == nil {
		return 0, fsclient.ErrnoErr(-9)
	}
	if err := f.failing("write"); err != nil {
		return 0, err
	}
	if f.full && int(off)+len(data) > len(file.data) {
		return 0, fsclient.ErrnoErr(enospc)
	}
	n := min(len(data), f.room, f.DataLen())
	if n == 0 {
		return 0, fsclient.ErrnoErr(-28)
	}
	f.room -= n
	if grow := int(off) + n - len(file.data); grow > 0 {
		file.data = append(file.data, make([]byte, grow)...)
	}
	copy(file.data[off:], data[:n])
	return n, nil
}

func (f *fakeFS) Append(h uint32, data []byte) (int, int64, error) {
	off := int64(len(f.handles[h].data))
	n, err := f.Write(h, off, data)
	return n, off, err
}

func (f *fakeFS) Read(h uint32, off int64, buf []byte) (int, error) {
	data := f.handles[h].data
	return copy(buf, data[min(off, int64(len(data))):]), nil
}

func (f *fakeFS) Truncate(h uint32, size int64) error {
	if err := f.failing("truncate"); err != nil {
		return err
	}
	file := f.handles[h]
	data := make([]byte, size)
	copy(data, file.data)
	file.data = data
	return nil
}

func (f *fakeFS) stat(file *fakeFile, buf []byte) {
	const tmp = 2
	binary.LittleEndian.PutUint64(buf[statDev:], tmp)
	binary.LittleEndian.PutUint64(buf[statIno:], uint64(file.inum))
	binary.LittleEndian.PutUint64(buf[statSize:], uint64(len(file.data)))
}

func (f *fakeFS) Fstat(h uint32, buf []byte) (int32, error) {
	f.stat(f.handles[h], buf)
	return 0, nil
}

func (f *fakeFS) Stat(path string, buf []byte) (int32, error) {
	file := f.files[path]
	if file == nil {
		return -2, nil
	}
	f.stat(file, buf)
	if fn := f.statted; fn != nil {
		f.statted = nil
		fn()
	}
	return 0, nil
}

func (f *fakeFS) Sync() error { f.syncs++; return f.failing("sync") }

func (f *fakeFS) SetTimes(path string, h uint32, atime, mtime uint64) error {
	file := f.handles[h]
	if path != "" {
		file = f.files[path]
	}
	file.atime, file.mtime = atime, mtime
	return nil
}

func (f *fakeFS) Rename(oldPath, newPath string) error {
	f.files[newPath] = f.files[oldPath]
	delete(f.files, oldPath)
	return nil
}

type env struct {
	*testing.T
	h  *syscallHandler
	fs *fakeFS
}

func newEnv(t *testing.T) *env {
	fs := &fakeFS{files: map[string]*fakeFile{}, handles: map[uint32]*fakeFile{}, room: 1 << 30, fail: map[string]int32{}}
	return &env{t, newSyscallHandler(fs), fs}
}

func (v *env) open(path string, flags int32) *fdtable.Entry {
	v.Helper()
	e, errno := v.h.openFile(testSID, path, flags|0x40, 0o644)
	if errno != EOK {
		v.Fatalf("open %s: %d", path, errno)
	}
	return e
}

func (v *env) ret(what string, got, want int64) {
	v.Helper()
	if got != want {
		v.Fatalf("%s = %d, want %d", what, got, want)
	}
}

func (v *env) write(e *fdtable.Entry, s string) {
	v.Helper()
	v.ret("write "+s, v.h.writeFile(testSID, e, []byte(s)), int64(len(s)))
}

func (v *env) holds(path, want string) {
	v.Helper()
	if got := string(v.fs.files[path].data); got != want {
		v.Fatalf("%s holds %q, want %q", path, got, want)
	}
}

const (
	rdwr   = 2
	enospc = -28
	eio    = -5
)

func TestFsyncAndCloseReportWhatWasNotWritten(t *testing.T) {
	v := newEnv(t)
	e := v.open("/tmp/a", rdwr)
	v.fs.room = 3
	v.write(e, "abcdef")
	v.h.pending.FlushOne() // the idle flush fails and has nobody to tell
	v.ret("fsync", v.h.syncFile(testSID, e), enospc)
	if v.fs.syncs != 0 {
		t.Fatal("fsync went on after the failure")
	}
	v.fs.room = 100
	v.ret("fsync with room", v.h.syncFile(testSID, e), 0)
	v.holds("/tmp/a", "abcdef")

	v.write(e, "g")
	v.fs.fail["write"] = eio
	v.ret("close", v.h.closeEntry(testSID, e), eio)
	if len(v.fs.handles) != 0 {
		t.Fatal("the handle is still open after the failed close")
	}

	v = newEnv(t)
	v.fs.fail["sync"] = eio
	v.ret("fsync with a failing Sync", v.h.syncFile(testSID, v.open("/tmp/a", rdwr)), eio)
	v.ret("fsync of the console", v.h.syncFile(testSID, fdtable.New().Get(1)), EINVAL)
}

func TestFsyncReportsAFailedPageFlush(t *testing.T) {
	v := newEnv(t)
	e := v.open("/tmp/a", rdwr)
	v.write(e, "0123456789")
	page := make([]byte, 4096)
	copy(page, "0123456789")
	v.h.cache.Add(testSID, e.Inum, 0, uintptr(unsafe.Pointer(&page[0])), e.Handle)
	v.ret("fsync", v.h.syncFile(testSID, e), 0)
	page[0] = 'X'
	v.fs.fail["write"] = eio
	v.ret("fsync", v.h.syncFile(testSID, e), eio)
	v.fs.fail["write"] = int32(EROFS)
	v.ret("fsync on the read-only mount", v.h.syncFile(testSID, e), 0)
	delete(v.fs.fail, "write")
	v.ret("fsync", v.h.syncFile(testSID, e), 0)
	v.holds("/tmp/a", "X123456789") // and not a whole page of it

	// A write shows in the mapping at once.
	v.ret("lseek", v.h.seek(e, 1, 0), 1)
	v.write(e, "Y")
	if string(page[:3]) != "XY2" {
		t.Fatalf("mapping holds %q", page[:3])
	}
	// A read takes the mapping's bytes, up to the end of the file.
	page[2] = 'Z'
	buf := make([]byte, 100)
	if n := v.h.readFile(testSID, e, 0, buf); string(buf[:max(n, 0)]) != "XYZ3456789" {
		t.Fatalf("read = %d, %q", n, buf[:max(n, 0)])
	}
}

func TestExitKeepsWrittenData(t *testing.T) {
	v := newEnv(t)
	shep := v.h.getShepherd(testSID)
	e := v.open("/tmp/a", rdwr)
	shep.FDT.Put(3, e)
	v.write(e, "kept")
	v.h.cleanupShepherd(testSID)
	v.holds("/tmp/a", "kept")
	if len(v.fs.handles) != 0 {
		t.Fatal("handle still open")
	}
}

func TestDisplacedFilesKeepWrittenData(t *testing.T) {
	v := newEnv(t)
	tbl := fdtable.New()
	a, b := v.open("/tmp/a", rdwr), v.open("/tmp/b", rdwr)
	a.Cloexec = true
	tbl.Put(3, a)
	tbl.Put(4, b)
	v.write(a, "a")
	v.write(b, "b")
	tbl.Dup3(0, 4, 0, func(e *fdtable.Entry) { v.h.closeEntry(testSID, e) })
	tbl.CloseCloexecFDs(func(e *fdtable.Entry) { v.h.closeEntry(testSID, e) })
	v.holds("/tmp/a", "a")
	v.holds("/tmp/b", "b")
}

func (v *env) size(what, path string, want int64) {
	v.Helper()
	var st [statBufSize]byte
	v.ret(what, v.h.statPath(path, st[:]), 0)
	v.ret(what+" size", int64(binary.LittleEndian.Uint64(st[statSize:])), want)
}

func TestPendingWritesAreVisible(t *testing.T) {
	v := newEnv(t)
	a := v.open("/tmp/a", rdwr)
	v.write(a, "1234")
	v.size("stat", "/tmp/a", 4)
	b := v.open("/tmp/a", oRDONLY)
	v.write(a, "56")
	v.ret("SEEK_END", v.h.seek(b, 0, 2), 6)
	v.write(a, "78")
	buf := make([]byte, 100)
	v.ret("read", v.h.readFile(testSID+1, b, 0, buf), 8)
	v.write(a, "9")
	v.ret("pwrite", v.h.pwriteFile(testSID, a, 8, []byte("X")), 1)
	v.ret("close", v.h.closeEntry(testSID, a), 0)
	v.holds("/tmp/a", "12345678X")

	// The idle flush gets between the question and the answer.
	c := v.open("/tmp/c", rdwr)
	v.write(c, "abc")
	v.fs.statted = v.h.pending.FlushOne
	v.size("stat beside a flush", "/tmp/c", 3)
}

func TestAppendAndTruncateAtOpen(t *testing.T) {
	v := newEnv(t)
	a := v.open("/tmp/a", rdwr)
	v.write(a, "old")
	b := v.open("/tmp/a", oWRONLY|oAPPEND)
	v.write(b, "+b")
	v.ret("offset", b.Offset, 5)
	v.ret("pwrite on an O_APPEND fd", v.h.pwriteFile(testSID, b, 0, []byte("!")), 1)
	v.holds("/tmp/a", "old+b!")

	v.write(a, "pending")
	c := v.open("/tmp/a", rdwr|oTRUNC)
	v.ret("flags", int64(c.Flags), rdwr)
	v.ret("fsync", v.h.syncFile(testSID, a), 0)
	v.holds("/tmp/a", "")

	v.write(c, "x")
	v.open("/tmp/a", oRDONLY|oTRUNC)
	v.size("O_RDONLY|O_TRUNC", "/tmp/a", 1)

	open := len(v.fs.handles)
	v.fs.fail["truncate"] = eio
	if _, errno := v.h.openFile(testSID, "/tmp/a", rdwr|oTRUNC, 0); errno != eio || len(v.fs.handles) != open {
		t.Fatalf("failed truncation: errno %d, %d handles, want %d", errno, len(v.fs.handles), open)
	}
}

func TestLimits(t *testing.T) {
	v := newEnv(t)
	e := v.open("/tmp/a", rdwr)
	ro := v.open("/tmp/a", oRDONLY)
	v.ret("ftruncate read-only", v.h.truncateFile(testSID, ro, 0), EINVAL)
	v.ret("ftruncate -1", v.h.truncateFile(testSID, e, -1), EINVAL)
	v.ret("ftruncate 4 GB", v.h.truncateFile(testSID, e, 1<<32), EFBIG)
	v.ret("lseek", v.h.seek(e, 1<<32-1, 0), 1<<32-1)
	v.ret("write", v.h.writeFile(testSID, e, []byte("x")), EFBIG)
	v.ret("lseek before 0", v.h.seek(e, -1, 0), EINVAL)
	v.ret("whence", v.h.seek(e, 0, 7), EINVAL)
	v.ret("console", v.h.seek(fdtable.New().Get(0), 0, 0), ESPIPE)
}

func TestSetFlags(t *testing.T) {
	e := &fdtable.Entry{Kind: fdtable.KindPipeWrite, Flags: oWRONLY | oAPPEND}
	setFlags(e, oNONBLOCK|oTRUNC|rdwr)
	if e.Flags != oWRONLY|oNONBLOCK {
		t.Fatalf("flags = %#x", e.Flags)
	}
	console := fdtable.New().Get(1)
	setFlags(console, oNONBLOCK)
	if console.Flags != oWRONLY {
		t.Fatalf("console flags = %#x", console.Flags)
	}
}

func TestRename(t *testing.T) {
	v := newEnv(t)
	tbl := fdtable.New()
	tbl.Cwd = "/tmp"
	tbl.Put(3, &fdtable.Entry{Kind: fdtable.KindDir, Path: "/tmp/d"})
	v.ret("close", v.h.closeEntry(testSID, v.open("/tmp/a", rdwr)), 0)
	do := func(from, to int32, page string) int64 { return v.h.rename(tbl, from, to, []byte(page)) }
	v.ret("cwd to dirfd", do(-100, 3, "a\x00b\x00"), 0)
	v.ret("dirfd to cwd", do(3, -100, "b\x00c\x00"), 0)
	if v.fs.files["/tmp/c"] == nil {
		t.Fatalf("files: %v", v.fs.files)
	}
	v.ret("closed dirfd", do(9, -100, "b\x00c\x00"), EBADF)
	v.ret("absolute path, closed dirfd", do(9, -100, "/tmp/c\x00a\x00"), 0)
	v.ret("empty old path", do(-100, -100, "\x00c\x00"), ENOENT)
	v.ret("empty new path", do(-100, -100, "a\x00\x00"), ENOENT)
	v.ret("NULL path", do(-100, -100, ""), EFAULT)
}

func TestSetTimes(t *testing.T) {
	v := newEnv(t)
	tbl := fdtable.New()
	tbl.Put(3, v.open("/tmp/a", rdwr))
	now := time.Unix(1000, 5)
	times := func(w ...uint64) (b []byte) {
		for _, x := range w {
			b = binary.LittleEndian.AppendUint64(b, x)
		}
		return b
	}
	const utimeNow, utimeOmit, keep = 1<<30 - 1, 1<<30 - 2, ipc.FSTimeKeep
	minus := ^uint64(0)
	for _, c := range []struct {
		name         string
		times        []byte
		errno        int64
		atime, mtime uint64
	}{
		{"NULL", nil, 0, 1000, 1000},
		{"given", times(1, 2, 3, 4), 0, 1, 3},
		{"now and omit", times(1, utimeNow, 3, utimeOmit), 0, 1000, keep},
		{"out of range", times(minus, 0, 1<<40, 0), 0, 0, 1<<32 - 1},
		{"both omit", times(1, utimeOmit, 3, utimeOmit), 0, 7, 7},
		{"bad nsec", times(1, 1e9, 3, 4), EINVAL, 7, 7},
		{"negative nsec", times(1, 2, 3, minus), EINVAL, 7, 7},
	} {
		for _, byPath := range []bool{true, false} {
			f := v.fs.files["/tmp/a"]
			f.atime, f.mtime = 7, 7
			dirfd, path := int32(3), ""
			if byPath {
				dirfd, path = -100, "/tmp/a"
			}
			v.ret(c.name, v.h.setTimes(tbl, dirfd, byPath, path, c.times, now), c.errno)
			if f.atime != c.atime || f.mtime != c.mtime {
				t.Errorf("%s: times %d, %d, want %d, %d", c.name, f.atime, f.mtime, c.atime, c.mtime)
			}
		}
	}
	v.ret("closed fd", v.h.setTimes(tbl, 9, false, "", nil, now), EBADF)
	v.ret("NULL path and AT_FDCWD", v.h.setTimes(tbl, -100, false, "", nil, now), EFAULT)
	v.ret("empty path", v.h.setTimes(tbl, -100, true, "", nil, now), ENOENT)
}

func TestStdinKeepsTheRestOfALine(t *testing.T) {
	lines, reqs := queue.New[[]byte](), queue.New[*readDataResponse]()
	var got []string
	dead := int16(9)
	drain := func() {
		drainStdin(lines, reqs, func(sid int16) bool { return sid == dead }, func(r *readDataResponse, n int) {
			got = append(got, string(r.buf[:n]))
		})
	}
	read := func(sid int16, size int) {
		reqs.Enqueue(&readDataResponse{buf: make([]byte, size), callerSID: sid})
	}
	lines.Enqueue([]byte("hello\n"))
	lines.Enqueue([]byte("x\n"))
	drain() // nobody reads
	read(1, 2)
	read(dead, 100)
	read(1, 100)
	read(1, 1)
	read(1, 1)
	read(1, 1) // waits
	drain()
	want := []string{"he", "", "llo\n", "x", "\n"}
	if len(got) != len(want) {
		t.Fatalf("replies = %q, want %q", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("replies = %q, want %q", got, want)
		}
	}
	if reqs.Len() != 1 || lines.Len() != 0 {
		t.Fatalf("%d reads and %d lines left", reqs.Len(), lines.Len())
	}
}

// request makes the system call request that the kernel would send for sid.
func request(sid int16, id sysid.ID, page []byte, args ...uint64) sys.SyscallRequest {
	p := ipc.FSDelegateReqPayload{SysID: uint16(id), CallerSID: sid, DataLen: uint32(len(page))}
	if len(page) > 0 {
		p.DataVA = uint64(uintptr(unsafe.Pointer(&page[0])))
	}
	copy(p.Args[:], args)
	m := ipc.EncodeFSDelegateReq(&p)
	return sys.DecodeFSDelegateReq(&m).(sys.SyscallRequest)
}

// unsent returns an environment in which "x", written by sid testSID behind the
// "0123" of /tmp/a, cannot be sent because the disk is full. other is the file
// opened by another process.
func unsent(t *testing.T) (v *env, writer, other *fdtable.Entry) {
	v = newEnv(t)
	writer = v.open("/tmp/a", rdwr)
	v.write(writer, "0123")
	v.ret("fsync", v.h.syncFile(testSID, writer), 0)
	other = v.open("/tmp/a", rdwr)
	v.h.getShepherd(testSID).FDT.Put(3, writer)
	v.h.getShepherd(testSID+1).FDT.Put(3, other)
	v.fs.full = true
	v.write(writer, "x")
	return v, writer, other
}

func TestAnUnsentWriteStopsNobodyElse(t *testing.T) {
	v, writer, other := unsent(t)
	v.size("stat", "/tmp/a", 4)
	v.ret("SEEK_END", v.h.seek(other, 0, 2), 4)
	buf := make([]byte, 100)
	v.ret("read", v.h.readFile(testSID+1, other, 0, buf), 4)
	v.ret("pwrite inside the file", v.h.pwriteFile(testSID+1, other, 0, []byte("Z")), 1)
	v.holds("/tmp/a", "Z123")
	// The writer hears of it, at every write until an fsync, and then no more.
	v.ret("write", v.h.writeFile(testSID, writer, []byte("y")), enospc)
	v.ret("pwrite", v.h.pwriteFile(testSID, writer, 0, []byte("y")), enospc)
	v.ret("fsync by the other", v.h.syncFile(testSID+1, other), 0)
	v.ret("fsync", v.h.syncFile(testSID, writer), enospc)
	v.ret("fsync again", v.h.syncFile(testSID, writer), 0)
	v.ret("close", v.h.closeEntry(testSID, writer), 0)

	v, writer, other = unsent(t)
	v.ret("write inside the file", v.h.writeFile(testSID+1, other, []byte("Z")), 1)
	v.ret("close of the writer", v.h.closeEntry(testSID, writer), enospc)
	v.ret("fsync by the other", v.h.syncFile(testSID+1, other), 0)
	v.holds("/tmp/a", "Z123")

	v, writer, other = unsent(t)
	v.ret("fsync by the other", v.h.syncFile(testSID+1, other), 0)
	v.ret("fsync", v.h.syncFile(testSID, writer), enospc)
	// There may be room now.
	v.fs.full = false
	v.ret("fsync with room", v.h.syncFile(testSID, writer), 0)
	v.holds("/tmp/a", "0123x")

	// A truncation needs no room.
	v, writer, other = unsent(t)
	v.write(writer, "yz")
	v.ret("ftruncate", v.h.truncateFile(testSID+1, other, 6), 0)
	v.ret("fsync", v.h.syncFile(testSID, writer), 0)
	v.holds("/tmp/a", "0123xy")
}

func TestAPageFaultBesideAnUnsentWrite(t *testing.T) {
	v, _, _ := unsent(t)
	for _, sid := range []int16{testSID, testSID + 1} {
		page := make([]byte, 4096)
		v.h.sysMmapPageFill(request(sid, sysid.MmapPageFill, page, 3, 0, 4096))
		if string(page[:5]) != "0123\x00" {
			t.Errorf("sid %d: the page holds %q", sid, page[:5])
		}
		if !v.h.cache.HasPagesFor(sid, 12) {
			t.Errorf("sid %d: the page is not in the cache", sid)
		}
	}
}

func TestMunmapBesideAnUnsentWrite(t *testing.T) {
	v, _, _ := unsent(t)
	page := make([]byte, 4096)
	v.h.sysMmapPageFill(request(testSID, sysid.MmapPageFill, page, 3, 0, 4096))
	page[0] = 'M' // a store through the mapping
	v.h.sysMmapPageFlush(request(testSID, sysid.MmapPageFlush, make([]byte, 4096), 3, testSID))
	v.holds("/tmp/a", "M123")
}

func TestMunmapSendsPendingWritesFirst(t *testing.T) {
	v, writer, _ := unsent(t)
	v.fs.full = false
	page := make([]byte, 4096)
	v.h.sysMmapPageFill(request(testSID, sysid.MmapPageFill, page, 3, 0, 4096))
	v.write(writer, "y")
	page[5] = 'M' // fs does not have this byte yet
	v.h.sysMmapPageFlush(request(testSID, sysid.MmapPageFlush, make([]byte, 4096), 3, testSID))
	v.ret("fsync", v.h.syncFile(testSID, writer), 0)
	v.holds("/tmp/a", "0123xM")
}

func TestAPageThatFailsDoesNotStopTheOthers(t *testing.T) {
	const pages = 4
	pc := newPageCache()
	page := make([]byte, 4096)
	for i := int64(0); i < pages; i++ {
		pc.Add(testSID, 12, i*4096, uintptr(unsafe.Pointer(&page[0])), 1)
	}
	calls := 0
	_, err := pc.FlushAllPagesForInum(testSID, 12, func(uint32, int64, []byte) (int, error) {
		calls++
		if calls == 1 {
			return 0, fsclient.ErrnoErr(enospc)
		}
		return 4096, nil
	})
	if calls != pages || errToErrno(err) != enospc {
		t.Fatalf("%d of %d pages tried, error %v", calls, pages, err)
	}
}

// The close-on-exec sweep of a child is not the parent's close.
func TestAChildDoesNotTakeTheErrorOfItsParent(t *testing.T) {
	v, writer, _ := unsent(t)
	child := v.h.getShepherd(testSID).FDT.Copy()
	child.Get(3).Cloexec = true
	child.CloseCloexecFDs(func(e *fdtable.Entry) { v.h.closeEntry(testSID+2, e) })
	if errno := v.h.syncFile(testSID, writer); errno == EOK {
		t.Fatal("fsync reports success, and the byte is not in the file")
	}
}

// mapped puts a page of e into the cache, as a page fault does.
func (v *env) mapped(e *fdtable.Entry) {
	page := make([]byte, 4096)
	copy(page, v.fs.handles[e.Handle].data)
	v.h.cache.Add(testSID, e.Inum, 0, uintptr(unsafe.Pointer(&page[0])), e.Handle)
}

func TestHandlesKeptForMappingsAreClosed(t *testing.T) {
	v := newEnv(t)
	a := v.open("/tmp/a", rdwr)
	v.mapped(a)
	v.ret("close", v.h.closeEntry(testSID, a), 0)
	if len(v.fs.handles) != 1 {
		t.Fatal("the mapping needs the handle")
	}
	v.ret("close", v.h.closeEntry(testSID, v.open("/tmp/a", rdwr|oTRUNC)), 0)
	if n := len(v.fs.handles); n != 0 {
		t.Errorf("after O_TRUNC took the last page: %d handles", n)
	}

	v = newEnv(t)
	shep := v.h.getShepherd(testSID)
	a = v.open("/tmp/a", rdwr)
	shep.FDT.Put(3, a)
	shep.FDT.Put(4, v.open("/tmp/a", rdwr))
	v.mapped(a)
	v.h.cleanupShepherd(testSID)
	if n := len(v.fs.handles); n != 0 {
		t.Errorf("after exit: %d handles", n)
	}
}

func TestAnExitedChildReadsNoStdin(t *testing.T) {
	const child = 9
	for _, sid := range []int16{child, testSID} {
		sidIncRef(sid)
		reqQueue.Enqueue(&readDataResponse{buf: make([]byte, 1), callerSID: sid})
	}
	newEnv(t).h.handleProcessNotification(ipc.ProcessNotification{Type: ipc.NotifyTypeChildExit, Pid: child, ParentPid: testSID})
	left := reqQueue.RemoveWhere(func(*readDataResponse) bool { return true })
	if len(left) != 1 || left[0].callerSID != testSID {
		t.Fatalf("%d reads left", len(left))
	}
	if n := sidStates[child].refcount; n != 1 {
		t.Fatalf("refcount of the child = %d", n)
	}
	sidDecRef(testSID)
}

func TestDupFD(t *testing.T) {
	v := newEnv(t)
	fdt := v.h.getShepherd(testSID).FDT
	e := v.open("/a", rdwr)
	fdt.Put(3, e)
	v.write(e, "abc")
	v.ret("dup", dupFD(fdt, e, 3, true), 4)
	v.ret("dup from 10", dupFD(fdt, e, 10, false), 10)
	v.ret("dup from the end", dupFD(fdt, e, fdtable.MaxFDs, false), EINVAL)
	if !fdt.Get(4).Cloexec || fdt.Get(10).Cloexec || fdt.Get(4).Offset != 3 {
		t.Errorf("fd 4 = %+v, fd 10 = %+v", fdt.Get(4), fdt.Get(10))
	}
}

// A file stays open until every fd of it is closed: the one it was opened as,
// a duplicate, and those of a child.
func TestTheLastCloseClosesTheFile(t *testing.T) {
	v := newEnv(t)
	fdt := v.h.getShepherd(testSID).FDT
	fdt.Put(3, v.open("/a", rdwr))
	if _, errno := fdt.Dup3(3, 1, 0, nil); errno != EOK {
		t.Fatal(errno)
	}
	v.h.pendingChildFDTs[testSID+1] = fdt.Copy()
	child := fdt.Copy()

	v.ret("close", v.h.closeEntry(testSID, fdt.Get(3)), EOK)
	v.write(fdt.Get(1), "abc")
	v.h.dropAbandonedPendingFDT(testSID + 1) // a child that never ran
	v.ret("close of the child", v.h.closeEntry(testSID+2, child.Get(3)), EOK)
	v.ret("close of the child", v.h.closeEntry(testSID+2, child.Get(1)), EOK)
	v.write(fdt.Get(1), "def")
	v.ret("last close", v.h.closeEntry(testSID, fdt.Get(1)), EOK)
	v.holds("/a", "abcdef")
	if len(v.fs.handles) != 0 {
		t.Errorf("%d handles are left open", len(v.fs.handles))
	}
}

// The same with a page of the file mapped at the first close.
func TestAMappedFileIsClosedOnce(t *testing.T) {
	v := newEnv(t)
	e := v.open("/a", rdwr)
	dup := e.Dup()
	v.write(e, "abc")
	v.mapped(e)
	v.ret("close", v.h.closeEntry(testSID, e), EOK)
	v.h.cache.RemoveAll(testSID)
	v.h.closeOrphanHandlesIfDrained(testSID, e.Inum)
	v.write(dup, "xyz")
	v.ret("last close", v.h.closeEntry(testSID, dup), EOK)
	if len(v.fs.handles) != 0 {
		t.Errorf("%d handles are left open", len(v.fs.handles))
	}
}
