package ksyscall

import (
	"encoding/binary"
	"mazzy/kmazarin/kmem"
	"mazzy/kmazarin/usermode"
	"mazzy/shared/sysid"
)

// writev and readv are write and read with the data in several buffers. C
// libraries use them for ordinary output and input: musl's stdio writes with
// nothing else. The linux shepherd never sees either: the kernel turns each
// call into one Write or Read, since a delegated call carries one page of data
// anyway. Both may therefore do less than was asked, which callers must (and
// do) expect of write and read as well.

// iovMax is Linux's UIO_MAXIOV: the most buffers one call may name.
const iovMax = 1024

// iovecSize is the size of struct iovec: a pointer and a length.
const iovecSize = 16

// readIovec reads entry i of the caller's iovec array. errno is 0, EFAULT when
// the array or a non-empty buffer is not in the caller's memory, or EINVAL
// when a length does not fit in an ssize_t.
func readIovec(iov, i uint64) (base, length uint64, errno int64) {
	var raw [iovecSize]byte
	at := iov + i*iovecSize
	if !usermode.Range(at, iovecSize) || !kmem.CopyFromUser(raw[:], uintptr(at), iovecSize) {
		return 0, 0, -14 // EFAULT
	}
	base = binary.LittleEndian.Uint64(raw[0:])
	length = binary.LittleEndian.Uint64(raw[8:])
	if int64(length) < 0 {
		return 0, 0, -22 // EINVAL
	}
	if length > 0 && !usermode.Range(base, length) {
		return 0, 0, -14 // EFAULT
	}
	return base, length, 0
}

// firstIovec returns the first buffer that is not empty; length is 0 when
// there is none.
func firstIovec(iov, count uint64) (base, length uint64, errno int64) {
	for i := uint64(0); i < count; i++ {
		base, length, errno = readIovec(iov, i)
		if errno != 0 || length > 0 {
			return base, length, errno
		}
	}
	return 0, 0, 0
}

// gatherIovecs copies the caller's buffers, in order, into page until it
// is full or they end. It returns the number of bytes copied; an error after the first
// byte ends the copy there, and the write is a short one.
func gatherIovecs(page []byte, iov, count uint64) (uint64, int64) {
	n := uint64(0)
	for i := uint64(0); i < count && n < uint64(len(page)); i++ {
		base, length, errno := readIovec(iov, i)
		if errno == 0 && length > 0 {
			length = min(length, uint64(len(page))-n)
			if !kmem.CopyFromUser(page[n:n+length], uintptr(base), int(length)) {
				errno = -14 // EFAULT
			}
		}
		if errno != 0 {
			if n > 0 {
				break
			}
			return 0, errno
		}
		n += length
	}
	return n, 0
}

// SyscallWritev implements writev(fd, iov, iovcnt).
//
// A write that is delegated gathers up to a page from all the buffers, so a
// line written in pieces reaches a pipe or a file whole. The console and the
// eventfd are SyscallWrite's, which takes one buffer: the first that is not
// empty. That choice is the same when SyscallWrite blocks on a full TX ring
// and the system call is entered again.
func SyscallWritev(fd, iov, count, _, _, _ uint64) int64 {
	if count > iovMax {
		return -22 // EINVAL
	}
	if IsDelegated(sysid.Write, getCurrentThreadSID()) {
		p, _ := callerShepherd()
		redirected := (fd == 1 || fd == 2) && stdioRedirected(p, fd)
		if redirected || !IsMagicFdSyscall(SysIDWrite, fd) {
			return DelegateSyscall(sysid.Writev, fd, iov, count, 0, 0, 0)
		}
	}
	base, length, errno := firstIovec(iov, count)
	if errno != 0 {
		return errno
	}
	return SyscallWrite(fd, base, length, 0, 0, 0)
}

// SyscallReadv implements readv(fd, iov, iovcnt) as a read into the first
// buffer that is not empty.
func SyscallReadv(fd, iov, count, _, _, _ uint64) int64 {
	if count > iovMax {
		return -22 // EINVAL
	}
	base, length, errno := firstIovec(iov, count)
	if errno != 0 {
		return errno
	}
	if IsDelegated(sysid.Read, getCurrentThreadSID()) && !IsMagicFdSyscall(SysIDRead, fd) {
		return DelegateSyscall(sysid.Read, fd, base, length, 0, 0, 0)
	}
	return SyscallRead(fd, base, length, 0, 0, 0)
}
