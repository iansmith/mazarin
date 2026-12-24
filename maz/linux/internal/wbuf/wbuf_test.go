package wbuf

import (
	"bytes"
	"errors"
	"testing"
)

var errFull = errors.New("no space")

// fakeFS is one file per handle number; handles h and h+100 are the same file.
type fakeFS struct {
	files  map[uint32][]byte
	room   int // bytes still accepted
	mute   bool
	writes int
}

func newFake() *fakeFS { return &fakeFS{files: map[uint32][]byte{}, room: 1 << 30} }

func (f *fakeFS) DataLen() int { return 8 }

func (f *fakeFS) Write(h uint32, off int64, data []byte) (int, error) {
	f.writes++
	if f.mute {
		return 0, nil
	}
	if f.room == 0 {
		return 0, errFull
	}
	data = data[:min(len(data), f.DataLen(), f.room)]
	f.room -= len(data)
	c := f.files[h%100]
	if end := int(off) + len(data); end > len(c) {
		c = append(c, make([]byte, end-len(c))...)
	}
	copy(c[off:], data)
	f.files[h%100] = c
	return len(data), nil
}

func (f *fakeFS) Append(h uint32, data []byte) (int, int64, error) {
	off := int64(len(f.files[h%100]))
	n, err := f.Write(h, off, data)
	return n, off, err
}

func (f *fakeFS) Truncate(h uint32, size int64) error {
	c := make([]byte, size)
	copy(c, f.files[h%100])
	f.files[h%100] = c
	return nil
}

func want(t *testing.T, f *fakeFS, text string) {
	t.Helper()
	if got := string(f.files[1]); got != text {
		t.Fatalf("file = %q, want %q", got, text)
	}
}

func ok(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func TestSequentialWritesAreSentOnce(t *testing.T) {
	f := newFake()
	b := New(f)
	ok(t, b.Write(1, 1, 0, []byte("abc")))
	ok(t, b.Write(1, 1, 3, []byte("def")))
	if f.writes != 0 {
		t.Fatalf("%d writes before the flush", f.writes)
	}
	before := b.Sent()
	b.Flush(1)
	want(t, f, "abcdef")
	if f.writes != 1 || b.Sent() == before {
		t.Fatalf("writes = %d, Sent %d -> %d", f.writes, before, b.Sent())
	}
	ok(t, b.Sync(1, 1))
	if f.writes != 1 {
		t.Fatal("the bytes were sent twice")
	}
}

func TestOrderIsKept(t *testing.T) {
	f := newFake()
	b := New(f)
	ok(t, b.Write(1, 1, 0, []byte("aaaa")))
	ok(t, b.Write(1, 1, 1, []byte("b"))) // not at the end of the run
	ok(t, b.Write(1, 101, 2, []byte("c")))
	if _, err := b.WriteThrough(1, 1, 3, []byte("d")); err != nil {
		t.Fatal(err)
	}
	want(t, f, "abcd")
	ok(t, b.Write(1, 1, 4, []byte("e")))
	n, off, err := b.Append(1, 101, []byte("f"))
	if n != 1 || off != 5 || err != nil {
		t.Fatalf("Append = %d, %d, %v", n, off, err)
	}
	want(t, f, "abcdef")
}

func TestARunIsBounded(t *testing.T) {
	f := newFake()
	b := New(f)
	page := make([]byte, 4096)
	for off := int64(0); off < MaxRun; off += 4096 {
		ok(t, b.Write(1, 1, off, page))
	}
	if f.writes != 0 {
		t.Fatal("sent before the bound")
	}
	ok(t, b.Write(1, 1, MaxRun, page))
	if len(f.files[1]) != MaxRun {
		t.Fatalf("sent %d bytes at the bound", len(f.files[1]))
	}
}

func TestAFailedFlushKeepsTheRestInItsPlace(t *testing.T) {
	f := newFake()
	b := New(f)
	ok(t, b.Write(1, 1, 0, []byte("0123456789abcdef")))
	f.room = 11
	b.FlushOne() // fails after 11 bytes, and nobody is told
	want(t, f, "0123456789a")
	sent := f.writes
	b.FlushOne()
	if f.writes != sent {
		t.Fatal("the idle flush tried a failed run again")
	}
	if err := b.Write(1, 1, 16, []byte("x")); err != errFull {
		t.Fatalf("write behind a failed run: %v", err)
	}
	if err := b.Sync(1, 1); err != errFull {
		t.Fatalf("fsync after a failed idle flush: %v", err)
	}
	f.room = 100
	ok(t, b.Sync(1, 1))
	want(t, f, "0123456789abcdef")
}

func TestReleaseReportsAndForgets(t *testing.T) {
	f := newFake()
	b := New(f)
	ok(t, b.Write(1, 1, 0, []byte("abc")))
	ok(t, b.Release(1, 101)) // not the handle that wrote
	if f.writes != 0 {
		t.Fatal("closing another handle sent the bytes")
	}
	f.room = 0
	if err := b.Release(1, 1); err != errFull {
		t.Fatalf("Release = %v", err)
	}
	f.room = 100
	ok(t, b.Sync(1, 1))
	want(t, f, "")
}

func TestNoProgressIsAnError(t *testing.T) {
	f := newFake()
	b := New(f)
	ok(t, b.Write(1, 1, 0, []byte("abc")))
	f.mute = true
	if err := b.Sync(1, 1); err != ErrNoProgress {
		t.Fatalf("Sync = %v", err)
	}
}

func TestTruncate(t *testing.T) {
	f := newFake()
	b := New(f)
	ok(t, b.Write(1, 1, 0, []byte("abcdef")))
	ok(t, b.Truncate(1, 101, 3))
	b.Flush(1)
	want(t, f, "abc")
	ok(t, b.Write(1, 1, 3, []byte("xyz")))
	sent := f.writes
	ok(t, b.Truncate(1, 1, 0))
	ok(t, b.Sync(1, 1))
	if f.writes != sent || !bytes.Equal(f.files[1], nil) {
		t.Fatalf("pending bytes came back: %q", f.files[1])
	}
}

func TestAnotherHandleIsNotStopped(t *testing.T) {
	full := func() (*fakeFS, *Buffer) {
		f := newFake()
		b := New(f)
		ok(t, b.Write(1, 1, 0, []byte("abc")))
		f.room = 0
		b.FlushOne()
		f.room = 100
		f.mute = true // the run fails once more, then the disk works
		return f, b
	}
	for name, write := range map[string]func(b *Buffer) error{
		"Write":        func(b *Buffer) error { return b.Write(1, 101, 0, []byte("x")) },
		"WriteThrough": func(b *Buffer) error { _, err := b.WriteThrough(1, 101, 0, []byte("x")); return err },
		"Append":       func(b *Buffer) error { _, _, err := b.Append(1, 101, []byte("x")); return err },
	} {
		f, b := full()
		if err := write(b); err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		f.mute = false
		ok(t, write(b))
		// The dropped bytes do not come back, and only their writer hears.
		ok(t, b.Sync(1, 101))
		for range 2 {
			if err := b.Write(1, 1, 3, []byte("d")); err != ErrNoProgress {
				t.Fatalf("%s: the next write of the first handle: %v", name, err)
			}
		}
		if err := b.Release(1, 1); err != ErrNoProgress {
			t.Fatalf("%s: Release = %v", name, err)
		}
		ok(t, b.Release(1, 1))
		if bytes.Contains(f.files[1], []byte("b")) {
			t.Fatalf("%s: file = %q", name, f.files[1])
		}
	}
}
