package fdtable

import (
	"testing"

	"mazzy/maz/linux/internal/pipe"
	"mazzy/shared/linuxabi"
)

// MAZ-149 — the per-process stdio redirect mask. sysExecve reads it from the
// child's table before CloneExec; the result rides the CloneExec params to
// Shepherd.StdioRedirectMask, where the kernel's SyscallWrite uses it to split
// console (fast path) from redirected (blocking delegate) fd 1/2 writes.

func wantMask(t *testing.T, tbl *Table, want uint8) {
	t.Helper()
	if got := tbl.StdioRedirectMask(); got != want {
		t.Errorf("mask = %#b, want %#b", got, want)
	}
}

func mustDup3(t *testing.T, tbl *Table, oldfd, newfd int, flags int32) {
	t.Helper()
	if _, errno := tbl.Dup3(oldfd, newfd, flags, nil); errno != 0 {
		t.Fatalf("Dup3(%d,%d,%#x) errno = %d", oldfd, newfd, flags, errno)
	}
}

// TestStdioRedirectMaskConsoleDefault — a fresh table is pure console: mask 0.
func TestStdioRedirectMaskConsoleDefault(t *testing.T) {
	wantMask(t, New(), 0)
}

// TestStdioRedirectMaskBothRedirected — stdout to a pipe (os/exec's captured
// output), stderr to a file: both bits set.
func TestStdioRedirectMaskBothRedirected(t *testing.T) {
	tbl := New()
	_, wEnd := pipe.New(0)
	tbl.Put(5, &Entry{Kind: KindPipeWrite, Pipe: wEnd})
	tbl.Put(6, &Entry{Kind: KindFile})
	mustDup3(t, tbl, 5, 1, 0)
	mustDup3(t, tbl, 6, 2, 0)
	wantMask(t, tbl, linuxabi.StdioRedirectFd1|linuxabi.StdioRedirectFd2)
}

// TestStdioRedirectMaskClosedFdDelegates — a CLOSED fd 2 must set its bit: the
// write has to reach the shepherd so it can reply EBADF.
func TestStdioRedirectMaskClosedFdDelegates(t *testing.T) {
	tbl := New()
	tbl.Free(2)
	wantMask(t, tbl, linuxabi.StdioRedirectFd2)
}

// TestStdioRedirectMaskRestoredToConsole — a redirect that is dup3'd back to a
// saved console fd ends clear.
func TestStdioRedirectMaskRestoredToConsole(t *testing.T) {
	tbl := New()
	tbl.Put(5, &Entry{Kind: KindFile})
	mustDup3(t, tbl, 1, 6, 0)
	mustDup3(t, tbl, 5, 1, 0)
	wantMask(t, tbl, linuxabi.StdioRedirectFd1)
	mustDup3(t, tbl, 6, 1, 0)
	wantMask(t, tbl, 0)
}

// TestStdioRedirectMaskCloexec — an fd with Cloexec set is closed by the exec
// sweep before the child's first write, so its bit is set even though its kind
// is still the console one.
func TestStdioRedirectMaskCloexec(t *testing.T) {
	tbl := New()
	tbl.Get(2).Cloexec = true
	wantMask(t, tbl, linuxabi.StdioRedirectFd2)
}

// TestStdioRedirectMaskDoesNotMutate — the computation only reads: sysExecve
// runs it on the live pending child table.
func TestStdioRedirectMaskDoesNotMutate(t *testing.T) {
	tbl := New()
	tbl.Get(2).Cloexec = true
	tbl.StdioRedirectMask()
	if e := tbl.Get(2); e == nil || e.Kind != KindStderr || !e.Cloexec {
		t.Errorf("fd 2 changed by mask computation: %+v", e)
	}
}
