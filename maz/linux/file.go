package main

import (
	"bytes"
	"encoding/binary"
	"fmt"
	"math"
	"time"

	"mazzy/maz/linux/internal/fdtable"
	"mazzy/maz/linux/internal/wbuf"
	"mazzy/shared/ipc"
)

// The file operations behind the system calls. Each returns what the call
// returns: a count, 0 or a negative errno. The handlers in syscalls.go only
// unpack requests and reply, because a reply is a system call and cannot be
// made in a test.
//
// Pending writes (package wbuf) are sent before anything looks at a file, so
// that fs has what every process wrote. One that cannot be sent does not stop
// the look; its writer gets the error. A process that has the file mapped reads
// its own cached pages, which do not show later writes of others.

// Open flags, the same on arm64 and amd64.
const (
	oACCMODE  = 0x3
	oRDONLY   = 0x0
	oWRONLY   = 0x1
	oTRUNC    = 0x200
	oAPPEND   = 0x400
	oNONBLOCK = 0x800

	// oCreation are the flags that act only during open. F_GETFL does not
	// return them.
	oCreation = 0x40 /* O_CREAT */ | 0x80 /* O_EXCL */ | 0x100 /* O_NOCTTY */ | oTRUNC | fdtable.OCLOEXEC

	// oSettable are the flags F_SETFL changes.
	oSettable = oAPPEND | oNONBLOCK
)

// maxFileSize is what ext2 can store in the inodes fs writes.
const maxFileSize = math.MaxUint32

const (
	statBufSize   = 128
	statfsBufSize = 120
	// Offsets in struct stat, the same on arm64 and amd64.
	statDev, statIno, statSize = 0, 8, 48
)

func canRead(e *fdtable.Entry) bool  { return e.Flags&oACCMODE != oWRONLY }
func canWrite(e *fdtable.Entry) bool { return e.Flags&oACCMODE != oRDONLY }

// openFile opens path. O_TRUNC is done here and not by fs, because the pending
// writes of the file have to go too.
func (h *syscallHandler) openFile(sid int16, path string, flags int32, mode uint32) (*fdtable.Entry, int64) {
	handle, inum, ftype, _, err := h.fs.Open(path, uint32(flags), mode)
	if err != nil {
		return nil, int64(errToErrno(err))
	}
	e := &fdtable.Entry{
		Kind:    fdtable.KindFile,
		Handle:  handle,
		Inum:    inum,
		Ftype:   ftype,
		Flags:   flags &^ oCreation,
		Path:    path,
		Cloexec: fdtable.CloexecFromFlags(flags),
	}
	if ftype == fdtable.FtDir {
		e.Kind = fdtable.KindDir
	}
	if flags&oTRUNC != 0 && canWrite(e) {
		if errno := h.truncateFile(sid, e, 0); errno != EOK {
			h.fs.Close(handle)
			return nil, errno
		}
	}
	return e, EOK
}

// dupFD makes the lowest free fd from minFD on a duplicate of e and returns it.
func dupFD(fdt *fdtable.Table, e *fdtable.Entry, minFD uint64, cloexec bool) int64 {
	if minFD >= fdtable.MaxFDs {
		return EINVAL
	}
	fd := fdt.Alloc(int(minFD))
	if fd < 0 {
		return EMFILE
	}
	dup := e.Dup()
	dup.Cloexec = cloexec
	fdt.Put(fd, dup)
	return int64(fd)
}

// closeEntry gives back what an fd holds: its pipe end, or its pending writes
// and its fs handle. Every path that drops an entry comes through here. The
// errno is that of the pending writes; the entry is closed all the same.
//
// The handle stays open while another fd has it, here or in another process.
// Pending writes are sent then too, but an error stays for the last one.
func (h *syscallHandler) closeEntry(sid int16, e *fdtable.Entry) int64 {
	if e.Pipe != nil {
		e.Pipe.Close()
		if e.Kind == fdtable.KindPipeWrite {
			// A reader parked on the pipe may be at EOF now.
			h.wakePipeReaders(e.Pipe)
		}
		return EOK
	}
	if e.Handle == 0 {
		return EOK
	}
	// Linux semantics: mmap'd pages survive close. If the cache still has
	// pages for this file, leave the fs handle open so the eventual munmap
	// (or shepherd death) can write them back to disk via that handle. The
	// page cache stores its own copy of the handle in every entry. The handle
	// is released by closeOrphanHandlesIfDrained when the last page of the file
	// is removed, or by death cleanup.
	mapped := h.cache.HasPagesFor(sid, e.Inum)
	last := false
	if mapped {
		last = !e.Shared()
	} else {
		last = e.Drop()
	}
	var err error
	if last {
		err = h.pending.Release(e.Inum, e.Handle)
	} else {
		h.pending.Flush(e.Inum)
	}
	if mapped {
		h.addOrphanHandle(sid, e)
	} else if last {
		h.fs.Close(e.Handle)
	}
	return int64(errToErrno(err))
}

// readFile reads from offset off of a regular file.
func (h *syscallHandler) readFile(sid int16, e *fdtable.Entry, off int64, buf []byte) int64 {
	h.pending.Flush(e.Inum)
	// If all pages in range are cached, read directly from them: they are the
	// physical pages of the caller's mapping, and may hold stores that fs has
	// not seen.
	if entries := h.cache.LookupRange(sid, e.Inum, off, len(buf)); len(entries) > 0 {
		size, errno := h.fileSize(e)
		if errno != EOK {
			return errno
		}
		if n, ok := readFromCachedPages(entries, off, buf, len(buf), size); ok {
			return int64(n)
		}
	}
	n, err := h.fs.Read(e.Handle, off, buf)
	if err != nil {
		return int64(errToErrno(err))
	}
	return int64(n)
}

// writeFile writes at the position of the fd. Small writes stay pending; an
// O_APPEND write does not, because only fs knows where the end is.
func (h *syscallHandler) writeFile(sid int16, e *fdtable.Entry, data []byte) int64 {
	if e.Flags&oAPPEND != 0 {
		n, off, err := h.pending.Append(e.Inum, e.Handle, data)
		if err != nil {
			return int64(errToErrno(err))
		}
		h.updateCache(sid, e.Inum, off, data[:n])
		e.Offset = off + int64(n)
		return int64(n)
	}
	if e.Offset > maxFileSize-int64(len(data)) {
		return EFBIG
	}
	if err := h.pending.Write(e.Inum, e.Handle, e.Offset, data); err != nil {
		return int64(errToErrno(err))
	}
	h.updateCache(sid, e.Inum, e.Offset, data)
	e.Offset += int64(len(data))
	return int64(len(data))
}

// pwriteFile writes at offset off. It goes through to fs, so that a page fault
// after a new mmap reads the new data. On an O_APPEND fd it appends, as on
// Linux.
func (h *syscallHandler) pwriteFile(sid int16, e *fdtable.Entry, off int64, data []byte) int64 {
	var n int
	var err error
	if e.Flags&oAPPEND != 0 {
		n, off, err = h.pending.Append(e.Inum, e.Handle, data)
	} else {
		n, err = h.pending.WriteThrough(e.Inum, e.Handle, off, data)
	}
	if err != nil {
		return int64(errToErrno(err))
	}
	h.updateCache(sid, e.Inum, off, data[:n])
	return int64(n)
}

// updateCache copies written data into the cached pages it overlaps, so the
// caller's mappings show it.
func (h *syscallHandler) updateCache(sid int16, inum uint32, off int64, data []byte) {
	if entries := h.cache.LookupRange(sid, inum, off, len(data)); len(entries) > 0 {
		updateCachedPages(entries, off, data)
	}
}

// truncateFile sets the size of a regular file.
func (h *syscallHandler) truncateFile(sid int16, e *fdtable.Entry, size int64) int64 {
	switch {
	case size < 0 || e.Kind != fdtable.KindFile || !canWrite(e):
		return EINVAL
	case size > maxFileSize:
		return EFBIG
	}
	if err := h.pending.Truncate(e.Inum, e.Handle, size); err != nil {
		return int64(errToErrno(err))
	}
	// Invalidate cached pages beyond the new size.
	// KNOWN LEAK: the returned entries' handler-side PTEs and physical pages
	// are NOT torn down here — the kernel doesn't know to release them. They
	// persist until the next munmap of this file or shepherd death (whichever
	// comes first). Proper fix needs a kernel-side "drop these VAs" IPC; for
	// now we log so we can see how often this leaks in practice.
	if leaked := h.cache.RemoveRange(sid, e.Inum, size, 1<<62); len(leaked) > 0 {
		fmt.Printf("[ftruncate:LEAK] sid=%d path=%q newSize=%d leaked=%d cache entries (handler PTEs orphaned until munmap/death)\n",
			sid, e.Path, size, len(leaked))
		h.closeOrphanHandlesIfDrained(sid, e.Inum)
	}
	return EOK
}

// syncFile is fsync and fdatasync.
func (h *syscallHandler) syncFile(sid int16, e *fdtable.Entry) int64 {
	if e.Kind != fdtable.KindFile && e.Kind != fdtable.KindDir {
		return EINVAL
	}
	err := h.pending.Sync(e.Inum, e.Handle)
	if pageErr := h.writeBack(sid, e.Inum); err == nil {
		err = pageErr
	}
	if err != nil {
		return int64(errToErrno(err))
	}
	return int64(errToErrno(h.fs.Sync()))
}

// writeBack sends the cached pages of sid's mappings of a file to fs. There is
// no telling which pages were changed, so all are written, but never past the
// end of the file: a mapping does not make a file longer. The pending writes
// have to be sent first, because they may make it longer.
func (h *syscallHandler) writeBack(sid int16, inum uint32) error {
	size := int64(-1)
	readOnly := false // a file of the read-only mount, so nothing has changed
	_, err := h.cache.FlushAllPagesForInum(sid, inum, func(handle uint32, off int64, page []byte) (int, error) {
		if readOnly {
			return 0, nil
		}
		if size < 0 {
			var st [statBufSize]byte
			if errno, err := h.fs.Fstat(handle, st[:]); err != nil {
				return 0, err
			} else if errno != 0 {
				return 0, fsErrno(errno)
			}
			size = int64(binary.LittleEndian.Uint64(st[statSize:]))
		}
		page = page[:min(int64(len(page)), max(size-off, 0))]
		done := 0
		for done < len(page) {
			n, err := h.fs.Write(handle, off+int64(done), page[done:])
			if int64(errToErrno(err)) == EROFS {
				readOnly = true
				return 0, nil
			}
			if err != nil {
				return done, err
			}
			if n == 0 {
				return done, wbuf.ErrNoProgress
			}
			done += n
		}
		return done, nil
	})
	return err
}

// statEntry fills buf with the struct stat of an open fd.
func (h *syscallHandler) statEntry(e *fdtable.Entry, buf []byte) int64 {
	switch e.Kind {
	case fdtable.KindStdin, fdtable.KindStdout, fdtable.KindStderr:
		fillModeStatBuf(buf, 0o020666) // S_IFCHR
		return EOK
	case fdtable.KindPipeRead, fdtable.KindPipeWrite:
		fillModeStatBuf(buf, 0o010600) // S_IFIFO
		return EOK
	}
	h.pending.Flush(e.Inum)
	errno, err := h.fs.Fstat(e.Handle, buf)
	if err != nil {
		return int64(errToErrno(err))
	}
	return int64(errno)
}

// fileSize returns the size of an open file, pending writes included.
func (h *syscallHandler) fileSize(e *fdtable.Entry) (size, errno int64) {
	var st [statBufSize]byte
	if errno := h.statEntry(e, st[:]); errno != EOK {
		return 0, errno
	}
	return int64(binary.LittleEndian.Uint64(st[statSize:])), EOK
}

// statPath fills buf with the struct stat of path. Only the answer tells which
// file that is. If pending writes of the file went to fs after the question,
// sent here or by somebody else, the answer is too old and is asked for again.
func (h *syscallHandler) statPath(path string, buf []byte) int64 {
	stat := func() int64 {
		errno, err := h.fs.Stat(path, buf)
		if err != nil {
			return int64(errToErrno(err))
		}
		return int64(errno)
	}
	sent := h.pending.Sent()
	if errno := stat(); errno != EOK {
		return errno
	}
	le := binary.LittleEndian
	h.pending.Flush(ipc.FileID(le.Uint64(buf[statDev:]), uint32(le.Uint64(buf[statIno:]))))
	if h.pending.Sent() != sent {
		return stat()
	}
	return EOK
}

// seek is lseek. It returns the new position.
func (h *syscallHandler) seek(e *fdtable.Entry, offset int64, whence int) int64 {
	if e.Kind != fdtable.KindFile && e.Kind != fdtable.KindDir {
		return ESPIPE
	}
	switch whence {
	case 0: // SEEK_SET
	case 1: // SEEK_CUR
		offset += e.Offset
	case 2: // SEEK_END
		size, errno := h.fileSize(e)
		if errno != EOK {
			return errno
		}
		offset += size
	default:
		return EINVAL
	}
	if offset < 0 {
		return EINVAL
	}
	e.Offset = offset
	return offset
}

// setFlags is fcntl(F_SETFL). The console has no flags to set: fd 0 is read a
// line at a time and fds 1 and 2 never block.
func setFlags(e *fdtable.Entry, flags int32) {
	switch e.Kind {
	case fdtable.KindStdin, fdtable.KindStdout, fdtable.KindStderr:
	default:
		e.Flags = e.Flags&^oSettable | flags&oSettable
	}
}

// statfsEntry fills buf with the struct statfs of an open fd.
func (h *syscallHandler) statfsEntry(e *fdtable.Entry, buf []byte) int64 {
	if e.Handle != 0 {
		return int64(errToErrno(h.fs.Statfs("", e.Handle, buf)))
	}
	// Linux has mounts of its own for these.
	magic := uint64(0x1cd1) // DEVPTS_SUPER_MAGIC
	if e.Pipe != nil {
		magic = 0x50495045 // PIPEFS_MAGIC
	}
	clear(buf)
	le := binary.LittleEndian
	le.PutUint64(buf, magic)
	le.PutUint64(buf[8:], 4096)  // f_bsize
	le.PutUint64(buf[64:], 255)  // f_namelen
	le.PutUint64(buf[72:], 4096) // f_frsize
	return EOK
}

// rename is renameat. page holds "oldpath NUL newpath NUL".
func (h *syscallHandler) rename(fdt *fdtable.Table, olddirfd, newdirfd int32, page []byte) int64 {
	oldPath, rest, _ := bytes.Cut(page, []byte{0})
	newPath, _, ok := bytes.Cut(rest, []byte{0})
	if !ok {
		return EFAULT
	}
	oldAbs, errno := fdt.ResolveAt(olddirfd, string(oldPath))
	if errno != EOK {
		return errno
	}
	newAbs, errno := fdt.ResolveAt(newdirfd, string(newPath))
	if errno != EOK {
		return errno
	}
	return int64(errToErrno(h.fs.Rename(oldAbs, newAbs)))
}

// setTimes is utimensat. times holds the caller's two struct timespec, or is
// nil for "now". Without a path it is about the open file dirfd.
func (h *syscallHandler) setTimes(fdt *fdtable.Table, dirfd int32, hasPath bool, path string, times []byte, now time.Time) int64 {
	atime, mtime, errno := decodeTimes(times, now)
	if errno != EOK || atime == ipc.FSTimeKeep && mtime == ipc.FSTimeKeep {
		return errno
	}
	if hasPath {
		abs, errno := fdt.ResolveAt(dirfd, path)
		if errno != EOK {
			return errno
		}
		return int64(errToErrno(h.fs.SetTimes(abs, 0, atime, mtime)))
	}
	if dirfd == fdtable.AT_FDCWD {
		return EFAULT
	}
	e := fdt.Get(int(dirfd))
	switch {
	case e == nil:
		return EBADF
	case e.Handle == 0:
		return EINVAL // the console and pipes keep no times
	}
	return int64(errToErrno(h.fs.SetTimes("", e.Handle, atime, mtime)))
}

// timesSize is the size of the times argument of utimensat.
const timesSize = 32

// decodeTimes turns the times argument of utimensat into the two times of
// fsclient's SetTimes. ext2 stores whole seconds in 32 bits; what does not fit
// becomes the nearest time that does.
func decodeTimes(times []byte, now time.Time) (atime, mtime uint64, errno int64) {
	const utimeNow, utimeOmit = 1<<30 - 1, 1<<30 - 2
	t := [2]uint64{uint64(now.Unix()), uint64(now.Unix())}
	if times == nil {
		return t[0], t[1], EOK
	}
	for i := range t {
		sec := int64(binary.LittleEndian.Uint64(times[i*16:]))
		switch nsec := binary.LittleEndian.Uint64(times[i*16+8:]); {
		case nsec == utimeNow:
		case nsec == utimeOmit:
			t[i] = ipc.FSTimeKeep
		case nsec >= 1e9:
			return 0, 0, EINVAL
		default:
			t[i] = uint64(min(max(sec, 0), math.MaxUint32))
		}
	}
	return t[0], t[1], EOK
}
