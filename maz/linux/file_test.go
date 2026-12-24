package main

import (
	"encoding/binary"
	"testing"
	"time"
	"unsafe"

	"mazzy/maz/linux/internal/fdtable"
	"mazzy/mazarin/fsclient"
	"mazzy/shared/ipc"
	"mazzy/shared/queue"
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
