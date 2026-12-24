package main

import (
	"bytes"
	"fmt"
	"io"
	"os"
	"runtime"
	"syscall"
	"time"
	"unsafe"

	"mazzy/maz/internal/teststage"
)

// The MAZ-260 stage: what the file system calls answer. The linux shepherd
// keeps the fd tables and holds back the data of small writes, the fs shepherd
// has the files, so most of the cases ask one thing: is a write that returned
// visible to everybody, at the right place, and does an error come back.
//
// The expected values are those of Linux. Each case prints its own line.
const fileTag = "[filetest] "

// fileDir is the scratch directory of the stage.
const fileDir = "/tmp/filetest"

// fileChild is the program the two child process cases start. It is built for
// forkexectest and has the modes these cases need.
const fileChild = "/forkexecchild.elf"

// fileLimit ends one case that hangs. A case is a few dozen system calls and
// at most one child process; a child takes up to 10 s under emulation.
const fileLimit = 120 * time.Second

var fileStages = teststage.New(fileTag, uart)

// fileCase collects what is wrong in one case.
type fileCase struct {
	bad []string
}

func (c *fileCase) failf(format string, a ...any) { c.bad = append(c.bad, fmt.Sprintf(format, a...)) }

// must notes an error of a call that has to work.
func (c *fileCase) must(what string, err error) bool {
	if err != nil {
		c.failf("%s: %v", what, err)
	}
	return err == nil
}

// errno notes an error other than the wanted one. 0 stands for success.
func (c *fileCase) errno(what string, err error, want syscall.Errno) {
	got, _ := err.(syscall.Errno)
	if (err != nil && got == 0) || got != want {
		c.failf("%s = %v, want %v", what, errName(err), errName(want))
	}
}

func errName(err error) string {
	if e, ok := err.(syscall.Errno); err == nil || ok && e == 0 {
		return "success"
	}
	return err.Error()
}

// content notes a file whose bytes are not want.
func (c *fileCase) content(path, want string) {
	got, err := os.ReadFile(path)
	if err != nil {
		c.failf("read back: %v", err)
	} else if string(got) != want {
		if len(got) > 40 {
			got = append(got[:40:40], "..."...)
		}
		c.failf("file holds %q, want %q", got, want)
	}
}

func (c *fileCase) open(path string, flags int) int {
	fd, err := syscall.Open(path, flags, 0o644)
	if !c.must("open "+path, err) {
		return -1
	}
	return fd
}

func (c *fileCase) write(fd int, s string) {
	if n, err := syscall.Write(fd, []byte(s)); err != nil || n != len(s) {
		c.failf("write %q = %d, %v", s, n, err)
	}
}

func (c *fileCase) close(fd int) { c.must("close", syscall.Close(fd)) }

// testFiles runs the cases.
func testFiles() bool {
	if err := os.MkdirAll(fileDir, 0o755); err != nil {
		fileStages.Say("FAIL setup: " + err.Error())
		return false
	}
	ok := true
	run := func(name string, fn func(*fileCase)) {
		ok = fileStages.Run(name, fileLimit, func(st *teststage.Stage) bool {
			var c fileCase
			fn(&c)
			for _, b := range c.bad {
				st.Say("FAIL " + name + ": " + b)
			}
			if len(c.bad) > 0 {
				return false
			}
			st.Say("PASS " + name)
			return true
		}) && ok
	}
	run("append to one fd", fileAppend)
	run("append from two fds", fileAppendTwo)
	run("truncate at open", fileTruncOpen)
	run("write then stat", fileStat)
	run("write then read at", fileReadAt)
	run("write then truncate", fileTruncate)
	run("write then second open", fileSecondOpen)
	if runtime.GOARCH == "amd64" {
		// The kernel cannot start a child process there (MAZ-157).
		fileStages.Say("SKIP exit without close: no child processes on amd64")
		fileStages.Say("SKIP stat from another process: no child processes on amd64")
	} else {
		run("exit without close", fileExit)
		run("stat from another process", fileOtherProcess)
	}
	run("bad fd", fileBadFD)
	run("file flags", fileFlags)
	run("lseek", fileLseek)
	run("pipe", filePipe)
	run("close of a standard fd", fileCloseStdio)
	run("access", fileAccess)
	run("renameat", fileRenameat)
	run("empty write", fileEmptyWrite)
	run("getdents", fileGetdents)
	run("statfs", fileStatfs)
	run("empty path", fileEmptyPath)
	run("utimensat", fileUtimens)
	return ok
}

func fileAppend(c *fileCase) {
	p := fileDir + "/append"
	if !c.must("setup", os.WriteFile(p, []byte("first\n"), 0o644)) {
		return
	}
	fd := c.open(p, syscall.O_WRONLY|syscall.O_APPEND)
	c.write(fd, "second\n")
	_, err := syscall.Seek(fd, 0, io.SeekStart)
	c.must("lseek", err)
	c.write(fd, "third\n")
	if off, err := syscall.Seek(fd, 0, io.SeekCurrent); err != nil || off != 19 {
		c.failf("offset after the append = %d, %v, want 19", off, err)
	}
	// Linux's pwrite appends too on such an fd.
	_, err = syscall.Pwrite(fd, []byte("fourth\n"), 0)
	c.must("pwrite", err)
	c.close(fd)
	c.content(p, "first\nsecond\nthird\nfourth\n")
}

func fileAppendTwo(c *fileCase) {
	p := fileDir + "/append2"
	flags := syscall.O_WRONLY | syscall.O_APPEND
	a := c.open(p, flags|syscall.O_CREAT)
	b := c.open(p, flags)
	plain := c.open(p, syscall.O_WRONLY)
	c.write(a, "a1 ")
	c.write(b, "b1 ")
	c.write(a, "a2 ")
	// Bytes of an ordinary fd that are written and not yet flushed count.
	_, err := syscall.Seek(plain, 9, io.SeekStart)
	c.must("lseek", err)
	c.write(plain, "p1 ")
	c.write(b, "b2 ")
	c.close(plain)
	c.close(a)
	c.close(b)
	c.content(p, "a1 b1 a2 p1 b2 ")
}

func fileTruncOpen(c *fileCase) {
	p := fileDir + "/trunc"
	old := bytes.Repeat([]byte("o"), 10000)
	if !c.must("setup", os.WriteFile(p, old, 0o644)) {
		return
	}
	// Bytes another fd wrote before the truncation must not come back.
	other := c.open(p, syscall.O_RDWR)
	c.write(other, "pending")
	fd := c.open(p, syscall.O_RDWR|syscall.O_TRUNC)
	c.write(fd, "new")
	c.close(other)
	c.content(p, "new")
	// Growing the file again shows zeros, not what was cut off.
	c.must("ftruncate", syscall.Ftruncate(fd, 6000))
	c.close(fd)
	c.content(p, "new"+string(make([]byte, 5997)))

	// Refused, and nothing truncated.
	_, err := syscall.Open(fileDir, syscall.O_RDWR|syscall.O_TRUNC, 0)
	c.errno("open of a directory with O_TRUNC", err, syscall.EISDIR)
	_, err = syscall.Open("/startup.toml", syscall.O_WRONLY|syscall.O_TRUNC, 0)
	c.errno("open with O_TRUNC on the read-only mount", err, syscall.EROFS)
	if fi, err := os.Stat("/startup.toml"); err != nil || fi.Size() == 0 {
		c.failf("stat of /startup.toml after that: %v", err)
	}
}

// size notes a file size other than want.
func (c *fileCase) size(what, path string, want int64) {
	if fi, err := os.Stat(path); err != nil {
		c.failf("%s: stat: %v", what, err)
	} else if fi.Size() != want {
		c.failf("%s: stat size = %d, want %d", what, fi.Size(), want)
	}
}

func (c *fileCase) fsize(what string, fd int, want int64) {
	var s syscall.Stat_t
	if err := syscall.Fstat(fd, &s); err != nil {
		c.failf("%s: fstat: %v", what, err)
	} else if s.Size != want {
		c.failf("%s: fstat size = %d, want %d", what, s.Size, want)
	}
}

func fileStat(c *fileCase) {
	p := fileDir + "/stat"
	fd := c.open(p, syscall.O_RDWR|syscall.O_CREAT)
	fd2 := c.open(p, syscall.O_RDONLY)
	c.write(fd, "12345")
	c.fsize("same fd", fd, 5)
	c.write(fd, "678")
	c.size("path", p, 8)
	c.write(fd, "9")
	c.fsize("other fd", fd2, 9)
	c.close(fd2)
	c.close(fd)
}

func fileReadAt(c *fileCase) {
	p := fileDir + "/readat"
	fd := c.open(p, syscall.O_RDWR|syscall.O_CREAT)
	fd2 := c.open(p, syscall.O_RDONLY)
	readAt := func(what string, fd int, off int64, want string) {
		buf := make([]byte, 16)
		n, err := syscall.Pread(fd, buf, off)
		if err != nil || string(buf[:max(n, 0)]) != want {
			c.failf("%s: pread = %q, %v, want %q", what, buf[:max(n, 0)], err, want)
		}
	}
	c.write(fd, "hello ")
	readAt("same fd", fd, 0, "hello ")
	c.write(fd, "world")
	readAt("other fd", fd2, 6, "world")
	// A pwrite over bytes that an earlier write left in the buffer wins.
	c.write(fd, "!!")
	_, err := syscall.Pwrite(fd, []byte("??"), 11)
	c.must("pwrite", err)
	c.close(fd2)
	c.close(fd)
	c.content(p, "hello world??")
}

func fileTruncate(c *fileCase) {
	p := fileDir + "/truncate"
	fd := c.open(p, syscall.O_RDWR|syscall.O_CREAT)
	c.write(fd, "0123456789")
	c.must("ftruncate", syscall.Ftruncate(fd, 4))
	c.fsize("after ftruncate", fd, 4)
	c.close(fd)
	c.content(p, "0123")
}

func fileSecondOpen(c *fileCase) {
	p := fileDir + "/second"
	fd := c.open(p, syscall.O_RDWR|syscall.O_CREAT)
	c.write(fd, "written")
	c.content(p, "written")
	c.write(fd, " more")
	fd2 := c.open(p, syscall.O_RDONLY)
	if off, err := syscall.Seek(fd2, 0, io.SeekEnd); err != nil || off != 12 {
		c.failf("SEEK_END on the second fd = %d, %v, want 12", off, err)
	}
	c.close(fd2)
	c.close(fd)
}

// startFileChild starts fileChild with its standard input on in and its output
// on the console. syscall.ForkExec and not os/exec: that needs the os.Stdout
// of a program that was started as one, which a .maz is not.
func startFileChild(in int, args ...string) (int, error) {
	return syscall.ForkExec(fileChild, append([]string{fileChild}, args...),
		&syscall.ProcAttr{Files: []uintptr{uintptr(in), 1, 2}})
}

// waitFileChild returns the exit status of the child.
func (c *fileCase) waitFileChild(pid int) int {
	var ws syscall.WaitStatus
	if _, err := syscall.Wait4(pid, &ws, 0, nil); !c.must("wait4", err) {
		return -1
	}
	return ws.ExitStatus()
}

func fileExit(c *fileCase) {
	p := fileDir + "/exit"
	pid, err := startFileChild(0, "--write-exit", p, "kept")
	if !c.must("start child", err) {
		return
	}
	if code := c.waitFileChild(pid); code != 0 {
		c.failf("child exit status = %d, want 0", code)
	}
	c.content(p, "kept")
}

// fileOtherProcess has the child stat a file this process has written to and
// not closed. The file is opened after the child was started, so the child has
// no copy of its fd.
func fileOtherProcess(c *fileCase) {
	var pipe [2]int
	if !c.must("pipe2", syscall.Pipe2(pipe[:], syscall.O_CLOEXEC)) {
		return
	}
	p := fileDir + "/other"
	pid, err := startFileChild(pipe[0], "--wait-size", p)
	if !c.must("start child", err) {
		return
	}
	fd := c.open(p, syscall.O_WRONLY|syscall.O_CREAT)
	c.write(fd, "0123456789")
	c.write(pipe[1], "go")
	if code := c.waitFileChild(pid); code != 10 {
		c.failf("the child sees size %d, want 10", code)
	}
	c.close(fd)
	c.close(pipe[0])
	c.close(pipe[1])
}

func fileBadFD(c *fileCase) {
	const closedFD = 200
	c.errno("close of a closed fd", syscall.Close(closedFD), syscall.EBADF)
	c.errno("fsync of a closed fd", syscall.Fsync(closedFD), syscall.EBADF)
	c.errno("fsync of fd -1", syscall.Fsync(-1), syscall.EBADF)
	c.errno("fsync of the console", syscall.Fsync(1), syscall.EINVAL)
	var p [2]int
	if c.must("pipe2", syscall.Pipe2(p[:], 0)) {
		c.errno("fsync of a pipe", syscall.Fsync(p[1]), syscall.EINVAL)
		c.close(p[0])
		c.close(p[1])
	}
	fd := c.open(fileDir+"/ro", syscall.O_RDONLY|syscall.O_CREAT)
	_, err := syscall.Write(fd, []byte("x"))
	c.errno("write to a read-only fd", err, syscall.EBADF)
	c.close(fd)
}

func fcntl(fd, cmd, arg int) (int, error) {
	r, _, e := syscall.Syscall(syscall.SYS_FCNTL, uintptr(fd), uintptr(cmd), uintptr(arg))
	if e != 0 {
		return -1, e
	}
	return int(r), nil
}

// flags notes F_GETFL flags other than want among the ones looked at.
func (c *fileCase) flags(what string, fd, want int) {
	const mask = syscall.O_ACCMODE | syscall.O_APPEND | syscall.O_NONBLOCK | syscall.O_CREAT | syscall.O_TRUNC
	if fl, err := fcntl(fd, syscall.F_GETFL, 0); err != nil || fl&mask != want {
		c.failf("%s: F_GETFL = %#x, %v, want %#x", what, fl&mask, err, want)
	}
}

func fileFlags(c *fileCase) {
	p := fileDir + "/flags"
	fd := c.open(p, syscall.O_RDWR|syscall.O_CREAT|syscall.O_TRUNC)
	c.flags("after open", fd, syscall.O_RDWR)
	c.write(fd, "abc")
	_, err := fcntl(fd, syscall.F_SETFL, syscall.O_APPEND)
	c.must("F_SETFL O_APPEND", err)
	c.flags("after F_SETFL O_APPEND", fd, syscall.O_RDWR|syscall.O_APPEND)
	syscall.Seek(fd, 0, io.SeekStart)
	c.write(fd, "def")
	_, err = fcntl(fd, syscall.F_SETFL, 0)
	c.must("F_SETFL 0", err)
	c.flags("after F_SETFL 0", fd, syscall.O_RDWR)
	syscall.Seek(fd, 0, io.SeekStart)
	c.write(fd, "X")
	c.close(fd)
	c.content(p, "Xbcdef")
}

func fileLseek(c *fileCase) {
	p := fileDir + "/lseek"
	a := c.open(p, syscall.O_RDWR|syscall.O_CREAT)
	b := c.open(p, syscall.O_RDWR)
	c.write(a, "0123456789")
	if off, err := syscall.Seek(b, -3, io.SeekEnd); err != nil || off != 7 {
		c.failf("SEEK_END-3 on the other fd = %d, %v, want 7", off, err)
	}
	c.must("ftruncate", syscall.Ftruncate(b, 2))
	if off, err := syscall.Seek(a, 0, io.SeekEnd); err != nil || off != 2 {
		c.failf("SEEK_END after the other fd truncated = %d, %v, want 2", off, err)
	}
	_, err := syscall.Seek(a, 0, 9)
	c.errno("lseek with whence 9", err, syscall.EINVAL)
	c.close(a)
	c.close(b)
}

func filePipe(c *fileCase) {
	var p [2]int
	if !c.must("pipe2", syscall.Pipe2(p[:], syscall.O_NONBLOCK)) {
		return
	}
	c.flags("read end", p[0], syscall.O_RDONLY|syscall.O_NONBLOCK)
	c.flags("write end", p[1], syscall.O_WRONLY|syscall.O_NONBLOCK)
	_, err := syscall.Seek(p[0], 0, io.SeekCurrent)
	c.errno("lseek", err, syscall.ESPIPE)
	var s syscall.Stat_t
	if c.must("fstat", syscall.Fstat(p[0], &s)) && s.Mode&syscall.S_IFMT != syscall.S_IFIFO {
		c.failf("fstat mode = %#o, want a FIFO", s.Mode)
	}
	buf := make([]byte, 4096)
	_, err = syscall.Read(p[0], buf)
	c.errno("read of the empty pipe", err, syscall.EAGAIN)
	// Fill it. Linux's pipe holds 16 of these buffers, this one holds one.
	err = nil
	for i := 0; i < 64 && err == nil; i++ {
		_, err = syscall.Write(p[1], buf)
	}
	c.errno("write to the full pipe", err, syscall.EAGAIN)
	// One end's flag is not the other's.
	_, err = fcntl(p[1], syscall.F_SETFL, 0)
	c.must("F_SETFL 0", err)
	c.flags("write end after F_SETFL 0", p[1], syscall.O_WRONLY)
	c.flags("read end after that", p[0], syscall.O_RDONLY|syscall.O_NONBLOCK)
	c.close(p[1])
	c.close(p[0])
}

// fileCloseStdio closes fd 0, which nothing in this program reads, and puts it
// back.
func fileCloseStdio(c *fileCase) {
	const spare = 100
	if !c.must("dup3", syscall.Dup3(0, spare, 0)) {
		return
	}
	c.close(0)
	_, err := fcntl(0, syscall.F_GETFD, 0)
	c.errno("F_GETFD of the closed fd 0", err, syscall.EBADF)
	c.errno("second close of fd 0", syscall.Close(0), syscall.EBADF)
	c.must("dup3 back", syscall.Dup3(spare, 0, 0))
	c.close(spare)
}

func fileAccess(c *fileCase) {
	const rOK, wOK, xOK = 4, 2, 1
	p := fileDir + "/access"
	if !c.must("setup", os.WriteFile(p, []byte("x"), 0o644)) {
		return
	}
	c.errno("R_OK|W_OK in /tmp", syscall.Access(p, rOK|wOK), 0)
	c.errno("X_OK on a file nobody may run", syscall.Access(p, xOK), syscall.EACCES)
	c.errno("X_OK on a directory", syscall.Access(fileDir, xOK), 0)
	c.errno("R_OK on the read-only mount", syscall.Access("/startup.toml", rOK), 0)
	c.errno("W_OK on the read-only mount", syscall.Access("/startup.toml", wOK), syscall.EROFS)
	c.errno("missing file", syscall.Access(p+"-missing", 0), syscall.ENOENT)
	c.errno("mode 8", syscall.Access(p, 8), syscall.EINVAL)
}

func fileRenameat(c *fileCase) {
	c.must("mkdir", os.MkdirAll(fileDir+"/sub", 0o755))
	if !c.must("setup", os.WriteFile(fileDir+"/old", []byte("moved"), 0o644)) {
		return
	}
	dir := c.open(fileDir+"/sub", syscall.O_RDONLY)
	const cwd = -100 // AT_FDCWD
	c.errno("renameat", syscall.Renameat(cwd, fileDir+"/old", dir, "new"), 0)
	c.content(fileDir+"/sub/new", "moved")
	c.errno("renameat with a closed olddirfd",
		syscall.Renameat(200, "new", cwd, fileDir+"/x"), syscall.EBADF)
	c.errno("renameat within the directory", syscall.Renameat(dir, "new", dir, "newer"), 0)
	c.content(fileDir+"/sub/newer", "moved")
	c.errno("renameat back", syscall.Renameat(dir, "newer", dir, "new"), 0)
	c.errno("renameat with a closed newdirfd",
		syscall.Renameat(cwd, fileDir+"/sub/new", 200, "x"), syscall.EBADF)
	c.close(dir)
}

func fileEmptyWrite(c *fileCase) {
	fd := c.open(fileDir+"/empty", syscall.O_RDWR|syscall.O_CREAT)
	for _, op := range []struct {
		name string
		nr   uintptr
	}{{"write", syscall.SYS_WRITE}, {"pwrite", syscall.SYS_PWRITE64}, {"read", syscall.SYS_READ}, {"pread", syscall.SYS_PREAD64}} {
		var b [1]byte
		n, _, e := syscall.Syscall6(op.nr, uintptr(fd), uintptr(unsafe.Pointer(&b[0])), 0, 0, 0, 0)
		if e != 0 || n != 0 {
			c.failf("%s of 0 bytes = %d, %v, want 0", op.name, int(n), e)
		}
	}
	c.fsize("after that", fd, 0)
	c.close(fd)
}

func fileGetdents(c *fileCase) {
	fd := c.open("/tmp", syscall.O_RDONLY)
	_, err := syscall.Getdents(fd, make([]byte, 8))
	c.errno("getdents with room for no record", err, syscall.EINVAL)
	n, err := syscall.Getdents(fd, make([]byte, 4096))
	if err != nil || n <= 0 {
		c.failf("getdents after that = %d, %v", n, err)
	}
	c.close(fd)
}

func fileStatfs(c *fileCase) {
	p := fileDir + "/space"
	var root, before, after syscall.Statfs_t
	c.must("statfs /", syscall.Statfs("/", &root))
	const rdonly = 1 // ST_RDONLY
	if root.Flags&rdonly == 0 {
		c.failf("statfs of / has no read-only flag")
	}
	fd := c.open(p, syscall.O_RDWR|syscall.O_CREAT)
	c.must("statfs /tmp", syscall.Statfs("/tmp", &before))
	if before.Blocks == root.Blocks || before.Bfree == 0 || before.Bfree >= before.Blocks {
		c.failf("statfs: / has %d blocks, /tmp %d with %d free", root.Blocks, before.Blocks, before.Bfree)
	}
	buf := make([]byte, 4096)
	for i := 0; i < 100; i++ {
		syscall.Write(fd, buf)
	}
	c.must("fsync", syscall.Fsync(fd))
	c.must("fstatfs", syscall.Fstatfs(fd, &after))
	if after.Bfree+100 > before.Bfree {
		c.failf("free blocks of /tmp: %d before 100 blocks were written, %d after", before.Bfree, after.Bfree)
	}
	c.close(fd)
	c.must("remove", os.Remove(p))
}

func fileEmptyPath(c *fileCase) {
	_, err := syscall.Open("", syscall.O_RDONLY, 0)
	c.errno("open", err, syscall.ENOENT)
	var s syscall.Stat_t
	c.errno("stat", syscall.Stat("", &s), syscall.ENOENT)
	c.errno("mkdir", syscall.Mkdir("", 0o755), syscall.ENOENT)
	c.errno("access", syscall.Access("", 0), syscall.ENOENT)
	c.errno("rename", syscall.Rename("", "/tmp/x"), syscall.ENOENT)
	var f syscall.Statfs_t
	c.errno("statfs", syscall.Statfs("", &f), syscall.ENOENT)
}

func fileUtimens(c *fileCase) {
	p := fileDir + "/times"
	fd := c.open(p, syscall.O_RDWR|syscall.O_CREAT)
	name, _ := syscall.BytePtrFromString(p)
	const cwd = -100 // AT_FDCWD
	atCWD := cwd
	recent := func(what string) {
		if fi, err := os.Stat(p); err != nil || time.Since(fi.ModTime()).Abs() > time.Minute {
			c.failf("%s: mtime = %v, %v, want now", what, fi.ModTime().Unix(), err)
		}
	}
	// A NULL times pointer is "now", by path and by fd.
	if _, _, e := syscall.Syscall6(syscall.SYS_UTIMENSAT, uintptr(atCWD), uintptr(unsafe.Pointer(name)), 0, 0, 0, 0); e != 0 {
		c.failf("utimensat(path, NULL): %v", e)
	}
	recent("utimensat(path, NULL)")

	mtime := func(what string, want int64) {
		if fi, err := os.Stat(p); err != nil || fi.ModTime().Unix() != want {
			c.failf("%s: mtime = %d, %v, want %d", what, fi.ModTime().Unix(), err, want)
		}
	}
	want := time.Unix(1_700_000_000, 0)
	c.must("Chtimes", os.Chtimes(p, want, want))
	mtime("Chtimes", want.Unix())
	// The fd form, and a time that is to stay as it is.
	const utimeOmit = 1<<30 - 2
	ts := [2]syscall.Timespec{{Sec: 5}, {Nsec: utimeOmit}}
	if _, _, e := syscall.Syscall6(syscall.SYS_UTIMENSAT, uintptr(fd), 0, uintptr(unsafe.Pointer(&ts)), 0, 0, 0); e != 0 {
		c.failf("utimensat(fd, NULL, {5, UTIME_OMIT}): %v", e)
	}
	mtime("UTIME_OMIT", want.Unix())
	if _, _, e := syscall.Syscall6(syscall.SYS_UTIMENSAT, uintptr(fd), 0, 8, 0, 0, 0); e != syscall.EFAULT {
		c.failf("utimensat with a bad times pointer: %v, want EFAULT", e)
	}

	if _, _, e := syscall.Syscall6(syscall.SYS_UTIMENSAT, uintptr(fd), 0, 0, 0, 0, 0); e != 0 {
		c.failf("utimensat(fd, NULL, NULL): %v", e)
	}
	recent("utimensat(fd, NULL, NULL)")
	c.close(fd)
}
