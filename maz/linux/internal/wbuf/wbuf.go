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
}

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

// Write accepts data for offset off of inum. An error is about bytes that were
// pending before; data has not been accepted then.
func (b *Buffer) Write(inum, handle uint32, off int64, data []byte) error {
	s := b.lock(inum)
	defer s.mu.Unlock()
	r := s.runs[inum]
	if r != nil && (r.failed || r.handle != handle || r.off+int64(len(r.data)) != off || len(r.data)+len(data) > MaxRun) {
		if err := b.send(s, inum); err != nil {
			return err
		}
		r = nil
	}
	if r == nil {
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
	if err := b.send(s, inum); err != nil {
		return 0, err
	}
	return b.fs.Write(handle, off, data)
}

// Append writes data at the end of the file without keeping it, and returns the
// offset at which the file server put it.
func (b *Buffer) Append(inum, handle uint32, data []byte) (n int, off int64, err error) {
	s := b.lock(inum)
	defer s.mu.Unlock()
	if err := b.send(s, inum); err != nil {
		return 0, 0, err
	}
	return b.fs.Append(handle, data)
}

// Truncate sets the size of the file. Pending bytes behind the new end are
// dropped, not sent.
func (b *Buffer) Truncate(inum, handle uint32, size int64) error {
	s := b.lock(inum)
	defer s.mu.Unlock()
	if r := s.runs[inum]; r != nil && size > r.off {
		if err := b.send(s, inum); err != nil {
			return err
		}
	}
	if err := b.fs.Truncate(handle, size); err != nil {
		return err
	}
	delete(s.runs, inum)
	return nil
}

// Flush sends the pending bytes of inum.
func (b *Buffer) Flush(inum uint32) error {
	s := b.lock(inum)
	defer s.mu.Unlock()
	return b.send(s, inum)
}

// Release sends the pending bytes that were written through handle, which the
// caller is about to close. What cannot be sent is lost, and the error says so.
func (b *Buffer) Release(inum, handle uint32) error {
	s := b.lock(inum)
	defer s.mu.Unlock()
	if r := s.runs[inum]; r == nil || r.handle != handle {
		return nil
	}
	err := b.send(s, inum)
	delete(s.runs, inum)
	return err
}

// FlushOne sends one run of pending bytes, if there is any. It passes over runs
// that failed before: their error is for the next fsync or close.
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
