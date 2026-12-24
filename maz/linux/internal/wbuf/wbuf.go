// Package wbuf holds the bytes that programs have written and the linux
// shepherd has not yet sent to the file server. Many small sequential writes
// become one large one.
//
// The bytes are kept per inode, not per file descriptor, so that every reader
// of a file can ask for them to be written first, whichever process wrote them.
// An inode has at most one run of pending bytes: a write that does not continue
// the run through the same handle sends the run first.
//
// The lock of an inode is held while its bytes are sent. A caller that has seen
// Flush return therefore knows that no older bytes are still on their way.
//
// Bytes that cannot be sent are the business of the handle they were written
// through. They stay pending, and its next write tries them again and reports
// the error. They stop nobody else: when another handle writes, they are
// dropped, because sent later they would overwrite newer bytes. The error is
// kept, and the first handle gets it from every write until Sync or Release has
// reported it.
package wbuf

import (
	"errors"
	"sync"
	"sync/atomic"
)

// MaxRun is the most bytes kept for one inode.
const MaxRun = 1 << 20

// ErrNoProgress is reported when the file server takes no bytes and gives no
// reason.
var ErrNoProgress = errors.New("wbuf: the file server wrote nothing")

// FS is the part of the file server client that a Buffer uses.
type FS interface {
	Write(handle uint32, offset int64, data []byte) (int, error)
	Append(handle uint32, data []byte) (n int, offset int64, err error)
	Truncate(handle uint32, size int64) error
	DataLen() int // the most bytes one Write takes
}

// run is a stretch of pending bytes that starts at offset off.
type run struct {
	handle uint32
	off    int64
	data   []byte
	failed bool // the last attempt to send it failed
}

const shardCount = 16

type shard struct {
	mu   sync.Mutex
	runs map[uint32]*run // by inode number
	lost map[writer]error
}

// writer is a handle through which bytes were written that had to be dropped.
type writer struct{ inum, handle uint32 }

// Buffer is safe for use by several goroutines.
type Buffer struct {
	fs     FS
	shards [shardCount]shard
	sent   atomic.Uint64
}

// New returns an empty Buffer in front of fs.
func New(fs FS) *Buffer {
	b := &Buffer{fs: fs}
	for i := range b.shards {
		b.shards[i].runs = make(map[uint32]*run)
		b.shards[i].lost = make(map[writer]error)
	}
	return b
}

// lock locks the shard of inum and returns it.
func (b *Buffer) lock(inum uint32) *shard {
	s := &b.shards[inum%shardCount]
	s.mu.Lock()
	return s
}

// send writes the pending bytes of inum. After an error the bytes that were not
// taken stay pending at their own offset, so a later call tries them again.
// The caller holds the lock of s.
func (b *Buffer) send(s *shard, inum uint32) error {
	r := s.runs[inum]
	if r == nil {
		return nil
	}
	for len(r.data) > 0 {
		n, err := b.fs.Write(r.handle, r.off, r.data[:min(len(r.data), b.fs.DataLen())])
		if err == nil && n == 0 {
			err = ErrNoProgress
		}
		if err != nil {
			r.failed = true
			return err
		}
		r.off += int64(n)
		r.data = r.data[n:]
		b.sent.Add(1)
	}
	delete(s.runs, inum)
	return nil
}

// makeWay sends the pending bytes of inum before something is written through
// handle. An error is about earlier bytes of the same handle.
// The caller holds the lock of s.
func (b *Buffer) makeWay(s *shard, inum, handle uint32) error {
	if err := s.lost[writer{inum, handle}]; err != nil {
		return err
	}
	r := s.runs[inum]
	err := b.send(s, inum)
	if err != nil && r.handle != handle {
		s.lost[writer{inum, r.handle}] = err
		delete(s.runs, inum)
		return nil
	}
	return err
}

// Write accepts data for offset off of inum. An error is about bytes that were
// written through handle before; data has not been accepted then.
func (b *Buffer) Write(inum, handle uint32, off int64, data []byte) error {
	s := b.lock(inum)
	defer s.mu.Unlock()
	r := s.runs[inum]
	if r == nil || r.failed || r.handle != handle || r.off+int64(len(r.data)) != off || len(r.data)+len(data) > MaxRun {
		if err := b.makeWay(s, inum, handle); err != nil {
			return err
		}
		r = &run{handle: handle, off: off}
		s.runs[inum] = r
	}
	r.data = append(r.data, data...)
	return nil
}

// WriteThrough writes data at offset off without keeping it.
func (b *Buffer) WriteThrough(inum, handle uint32, off int64, data []byte) (int, error) {
	s := b.lock(inum)
	defer s.mu.Unlock()
	if err := b.makeWay(s, inum, handle); err != nil {
		return 0, err
	}
	return b.fs.Write(handle, off, data)
}

// Append writes data at the end of the file without keeping it, and returns the
// offset at which the file server put it.
func (b *Buffer) Append(inum, handle uint32, data []byte) (n int, off int64, err error) {
	s := b.lock(inum)
	defer s.mu.Unlock()
	if err := b.makeWay(s, inum, handle); err != nil {
		return 0, 0, err
	}
	return b.fs.Append(handle, data)
}

// Truncate sets the size of the file. Pending bytes behind the new end are
// dropped, not sent.
func (b *Buffer) Truncate(inum, handle uint32, size int64) error {
	s := b.lock(inum)
	defer s.mu.Unlock()
	if err := b.fs.Truncate(handle, size); err != nil {
		return err
	}
	if r := s.runs[inum]; r != nil {
		if size <= r.off {
			delete(s.runs, inum)
		} else {
			r.data = r.data[:min(int64(len(r.data)), size-r.off)]
		}
	}
	return nil
}

// Flush sends the pending bytes of inum for somebody who is about to look at
// the file. There is no error to return: if the bytes cannot be sent, the file
// is what fs has, and their writer will hear of it.
func (b *Buffer) Flush(inum uint32) {
	s := b.lock(inum)
	defer s.mu.Unlock()
	b.send(s, inum)
}

// Sync sends the pending bytes of inum, whoever wrote them, for an fsync of
// handle. The error is about bytes written through handle: pending ones, which
// stay for another try, or ones that were dropped earlier.
func (b *Buffer) Sync(inum, handle uint32) error {
	s := b.lock(inum)
	defer s.mu.Unlock()
	err := s.takeLost(inum, handle)
	r := s.runs[inum]
	if sendErr := b.send(s, inum); sendErr != nil && r.handle == handle {
		err = sendErr
	}
	return err
}

// Release sends the pending bytes that were written through handle, which the
// caller is about to close. What cannot be sent is lost, and the error says so.
func (b *Buffer) Release(inum, handle uint32) error {
	s := b.lock(inum)
	defer s.mu.Unlock()
	err := s.takeLost(inum, handle)
	if r := s.runs[inum]; r != nil && r.handle == handle {
		err = b.send(s, inum)
		delete(s.runs, inum)
	}
	return err
}

// takeLost returns the error of dropped bytes of handle and forgets it. While
// there is one, handle has no pending bytes: its writes are refused.
func (s *shard) takeLost(inum, handle uint32) error {
	w := writer{inum, handle}
	err := s.lost[w]
	delete(s.lost, w)
	return err
}

// FlushOne sends one run of pending bytes, if there is any. It passes over runs
// that failed before: their error is for the writer.
func (b *Buffer) FlushOne() {
	for i := range b.shards {
		if b.flushOneOf(&b.shards[i]) {
			return
		}
	}
}

// flushOneOf reports whether it found a run to send.
func (b *Buffer) flushOneOf(s *shard) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	for inum, r := range s.runs {
		if !r.failed {
			b.send(s, inum) // a failure stays with the run
			return true
		}
	}
	return false
}

// Sent changes whenever pending bytes reach the file server. A caller that
// does not know the inode of a file until it has asked the server compares two
// values to see whether the answer may be older than the bytes.
func (b *Buffer) Sent() uint64 { return b.sent.Load() }
