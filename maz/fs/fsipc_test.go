package main

import (
	"bytes"
	"encoding/binary"
	"syscall"
	"testing"
	"unsafe"

	"mazzy/shared/blockdev"
	"mazzy/shared/fs/ext2"
	"mazzy/shared/ipc"
)

// testFS is a server with a read-only root and a 1 MB /tmp, and one client.
type testFS struct {
	t    *testing.T
	srv  *fsIPCServer
	conn *fsIPCConn
	mt   *mountTable
	area []byte
}

func newTestFS(t *testing.T) *testFS {
	t.Helper()
	check := func(err error) {
		if err != nil {
			t.Fatal(err)
		}
	}
	mount := func(files map[string]uint16) *blockdev.MemBlockDevice {
		dev := blockdev.NewMemBlockDevice("test", 512, 2048)
		check(ext2.Format(dev, "test"))
		fs, err := ext2.MountRW(dev)
		check(err)
		for name, mode := range files {
			check(fs.WriteFile(name, []byte("content"), mode))
		}
		check(fs.Sync())
		return dev
	}
	root, err := ext2.Mount(mount(map[string]uint16{"/run": 0o755, "/data": 0o644}))
	check(err)
	tmp, err := ext2.MountRW(mount(nil))
	check(err)
	f := &testFS{t: t, srv: newFsIPCServer(), mt: &mountTable{root: root, tmpFS: tmp}, area: make([]byte, 64<<10)}
	f.conn = &fsIPCConn{dataVA: uintptr(unsafe.Pointer(&f.area[0])), dataLen: len(f.area)}
	return f
}

type ipcHandler func(*fsIPCConn, *ipc.FSIPCReqPayload, *ipc.FSIPCRespPayload, *mountTable)

// do runs one request and checks its errno.
func (f *testFS) do(what string, h ipcHandler, path string, req ipc.FSIPCReqPayload, errno int32) ipc.FSIPCRespPayload {
	f.t.Helper()
	if path != "" {
		req.PathLen = uint16(copy(f.area, path+"\x00"))
	}
	var resp ipc.FSIPCRespPayload
	h(f.conn, &req, &resp, f.mt)
	if resp.Err != errno {
		f.t.Fatalf("%s: errno %d, want %d", what, resp.Err, errno)
	}
	return resp
}

func (f *testFS) create(path string) uint32 {
	f.t.Helper()
	return uint32(f.do("create "+path, f.srv.ipcOpen, path, ipc.FSIPCReqPayload{Flags: 0x42, Mode: 0o644}, 0).Result0)
}

func (f *testFS) write(what string, req ipc.FSIPCReqPayload, data []byte, errno int32) ipc.FSIPCRespPayload {
	f.t.Helper()
	req.DataLen = uint32(copy(f.area, data))
	return f.do(what, f.srv.ipcWrite, "", req, errno)
}

func (f *testFS) inode(h uint32) *ext2.Inode {
	f.t.Helper()
	in, err := f.mt.tmpFS.ReadInode(f.conn.getHandle(h).inum)
	if err != nil {
		f.t.Fatal(err)
	}
	return in
}

func TestAppendGoesToTheEnd(t *testing.T) {
	f := newTestFS(t)
	a, b := f.create("/tmp/a"), f.create("/tmp/a")
	f.write("write", ipc.FSIPCReqPayload{Handle: a}, []byte("one"), 0)
	r := f.write("append", ipc.FSIPCReqPayload{Handle: b, Flags: ipc.FSWriteAppend, Arg0: 1}, []byte("two"), 0)
	if r.Result0 != 3 || r.Result1 != 3 {
		t.Fatalf("append = %d bytes at %d, want 3 at 3", r.Result0, r.Result1)
	}
	n := f.do("read", f.srv.ipcRead, "", ipc.FSIPCReqPayload{Handle: a, Arg1: 100}, 0).DataLen
	if string(f.area[:n]) != "onetwo" {
		t.Fatalf("file = %q", f.area[:n])
	}
}

func TestAWriteThatFillsTheDiskReturnsItsCount(t *testing.T) {
	f := newTestFS(t)
	h := f.create("/tmp/full")
	data := bytes.Repeat([]byte("x"), 60<<10)
	var off uint64
	for {
		n := f.write("write", ipc.FSIPCReqPayload{Handle: h, Arg0: off}, data, 0).Result0
		off += n
		if n < uint64(len(data)) {
			break
		}
	}
	if got := f.inode(h).Size; uint64(got) != off {
		t.Fatalf("size %d after %d reported bytes", got, off)
	}
	f.write("write to the full disk", ipc.FSIPCReqPayload{Handle: h, Arg0: off}, data, -28)
}

func TestSizesBeyond32Bits(t *testing.T) {
	f := newTestFS(t)
	h := f.create("/tmp/big")
	f.write("write", ipc.FSIPCReqPayload{Handle: h, Arg0: 1<<32 - 1}, []byte("xy"), -27)
	f.do("truncate", f.srv.ipcTruncate, "", ipc.FSIPCReqPayload{Handle: h, Arg0: 1 << 32}, -27)
	if s := f.inode(h).Size; s != 0 {
		t.Fatalf("size = %d", s)
	}
}

func TestOpenForWritingOnTheReadOnlyMount(t *testing.T) {
	f := newTestFS(t)
	f.do("O_RDONLY", f.srv.ipcOpen, "/data", ipc.FSIPCReqPayload{}, 0)
	f.do("O_WRONLY", f.srv.ipcOpen, "/data", ipc.FSIPCReqPayload{Flags: 1}, -30)
	f.do("O_RDWR", f.srv.ipcOpen, "/data", ipc.FSIPCReqPayload{Flags: 2}, -30)
	f.do("O_CREAT", f.srv.ipcOpen, "/new", ipc.FSIPCReqPayload{Flags: 0x41}, -30)
	f.do("a directory", f.srv.ipcOpen, "/", ipc.FSIPCReqPayload{Flags: 1}, -21)
}

func TestAccess(t *testing.T) {
	f := newTestFS(t)
	f.create("/tmp/a")
	for _, c := range []struct {
		path  string
		mode  uint32
		errno int32
	}{
		{"/data", 0, 0}, {"/data", 4, 0}, {"/data", 2, -30}, {"/data", 1, -13},
		{"/run", 5, 0}, {"/", 1, 0}, {"/tmp/a", 6, 0}, {"/tmp/a", 7, -13}, {"/tmp/none", 0, -2},
	} {
		f.do(c.path, f.srv.ipcAccess, c.path, ipc.FSIPCReqPayload{Mode: c.mode}, c.errno)
	}
}

func TestSetTimes(t *testing.T) {
	f := newTestFS(t)
	h := f.create("/tmp/a")
	f.do("by path", f.srv.ipcSetTimes, "/tmp/a", ipc.FSIPCReqPayload{Arg0: 11, Arg1: 22}, 0)
	f.do("by handle", f.srv.ipcSetTimes, "", ipc.FSIPCReqPayload{Handle: h, Arg0: ipc.FSTimeKeep, Arg1: 1 << 40}, 0)
	if in := f.inode(h); in.ATime != 11 || in.MTime != 1<<32-1 {
		t.Fatalf("atime %d, mtime %d", in.ATime, in.MTime)
	}
	f.do("closed handle", f.srv.ipcSetTimes, "", ipc.FSIPCReqPayload{Handle: 99}, -9)
	f.do("read-only mount", f.srv.ipcSetTimes, "/data", ipc.FSIPCReqPayload{}, -30)
}

func TestStatfs(t *testing.T) {
	f := newTestFS(t)
	word := func(i int) uint64 { return binary.LittleEndian.Uint64(f.area[i*8:]) }
	h := f.create("/tmp/a")
	statfs := func(path string, h uint32) (free, flags uint64) {
		if n := f.do("statfs", f.srv.ipcStatfs, path, ipc.FSIPCReqPayload{Handle: h}, 0).DataLen; n != 120 {
			t.Fatalf("%d bytes", n)
		}
		if word(0) != 0xEF53 || word(2) == 0 || word(4) > word(3) || word(3) >= word(2) {
			t.Fatalf("statfs %s: %x", path, f.area[:120])
		}
		return word(3) * word(1), word(10)
	}
	if _, flags := statfs("/", 0); flags&1 == 0 {
		t.Fatal("the root mount is not marked read-only")
	}
	before, flags := statfs("/tmp", 0)
	if flags&1 != 0 {
		t.Fatal("/tmp is marked read-only")
	}
	f.write("write", ipc.FSIPCReqPayload{Handle: h}, make([]byte, 32<<10), 0)
	if after, _ := statfs("", h); before-after < 32<<10 {
		t.Fatalf("%d bytes free before a write of 32 KB, %d after", before, after)
	}
}

// Each mount numbers its own inodes, so the numbers repeat.
func TestFileIDs(t *testing.T) {
	f := newTestFS(t)
	id := func(path string) uint32 {
		r := f.do("open "+path, f.srv.ipcOpen, path, ipc.FSIPCReqPayload{}, 0)
		return uint32(r.Result0 >> 32)
	}
	f.create("/tmp/a")
	f.create("/tmp/b")
	inums := map[uint64]int{}
	ids := map[uint32]bool{}
	for _, path := range []string{"/run", "/data", "/tmp/a", "/tmp/b"} {
		f.do("stat "+path, f.srv.ipcStat, path, ipc.FSIPCReqPayload{}, 0)
		dev, inum := binary.LittleEndian.Uint64(f.area), binary.LittleEndian.Uint64(f.area[8:])
		if got, want := id(path), ipc.FileID(dev, uint32(inum)); got != want {
			t.Errorf("%s: open says file %#x, stat %#x", path, got, want)
		}
		inums[inum]++
		ids[id(path)] = true
	}
	if len(inums) != 2 || len(ids) != 4 {
		t.Fatalf("%d inode numbers and %d IDs, want 2 and 4", len(inums), len(ids))
	}
}

// Programs see Linux's types in a directory listing, not ext2's.
func TestDirentTypes(t *testing.T) {
	entries := []ext2.DirEntry{
		{Inode: 11, Name: "file", FileType: ext2.FTFile},
		{Inode: 12, Name: "dir", FileType: ext2.FTDir},
		{Inode: 13, Name: "link", FileType: ext2.FTLink},
		{Inode: 14, Name: "other", FileType: 99},
	}
	want := []byte{syscall.DT_REG, syscall.DT_DIR, syscall.DT_LNK, syscall.DT_UNKNOWN}
	buf := make([]byte, 4096)
	n, count := marshalDirents(buf, entries, 0)
	if count != len(entries) {
		t.Fatalf("%d entries, want %d", count, len(entries))
	}
	for i, off := 0, 0; off < n; i++ {
		if got := buf[off+18]; got != want[i] {
			t.Errorf("%s: d_type = %d, want %d", entries[i].Name, got, want[i])
		}
		off += int(binary.LittleEndian.Uint16(buf[off+16:]))
	}
}
