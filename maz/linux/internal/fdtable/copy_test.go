// Tests for MAZ-63 (FD-table inheritance on fork/exec).
//
// BEHAVIOR UNDER TEST:
//   A child of os/exec's fork+exec must start with a COPY of the parent's FD
//   table and cwd (Table.Copy), not a fresh empty one. The exec step then
//   closes the Cloexec entries (CloseCloexecFDs), and for a pipe entry that
//   must call Pipe.Close().
//
// WHY THIS MATTERS
//   If os/exec's errpipe write-end (O_CLOEXEC) stays open across exec, the
//   parent's os/exec.Run() blocks forever waiting for EOF on the errpipe read.

package fdtable

import (
	"testing"

	"mazzy/maz/linux/internal/pipe"
)

// TestCopy_InheritsNonCloexecEntries verifies that after Copy(), the child has
// the same open FDs as the parent — stdio plus any explicitly opened ones.
//
// The inherited entries must be independent structs (not shared *Entry pointers)
// so that a subsequent dup3/close in the child does not bleed back into the
// parent's table.
func TestCopy_InheritsNonCloexecEntries(t *testing.T) {
	parent := New()
	parent.Put(3, &Entry{Kind: KindFile, Handle: 0xBEEF, Path: "/data/db.bin"})
	parent.Put(4, &Entry{Kind: KindDir, Handle: 0xCAFE, Path: "/var/log"})

	child := parent.Copy()

	for _, fd := range []int{0, 1, 2, 3, 4} {
		pe := parent.Get(fd)
		ce := child.Get(fd)
		if pe == nil {
			t.Errorf("fd %d: parent.Get returned nil; expected a seeded entry", fd)
			continue
		}
		if ce == nil {
			t.Errorf("fd %d: child.Get returned nil after Copy; want entry inherited from parent", fd)
			continue
		}
		if pe.Handle != ce.Handle || pe.Kind != ce.Kind || pe.Path != ce.Path {
			t.Errorf("fd %d: parent={Kind:%d Handle:%#x Path:%q} vs child={Kind:%d Handle:%#x Path:%q}; want identical field values",
				fd, pe.Kind, pe.Handle, pe.Path, ce.Kind, ce.Handle, ce.Path)
		}
		// The copy must produce an independent struct — not a shared pointer.
		// A shared pointer would let the child's mutations (dup3, close) bleed
		// into the parent's table, breaking fd isolation.
		if pe == ce {
			t.Errorf("fd %d: parent and child share the same *Entry pointer; Copy must produce independent Entry structs", fd)
		}
	}
}

// TestCopy_InheritsCwd verifies that the child's Cwd is set to the parent's
// Cwd at copy time. Without this, path resolution in the child uses "/"
// even when the parent had chdir'd elsewhere.
func TestCopy_InheritsCwd(t *testing.T) {
	parent := New()
	parent.Cwd = "/var/log/mazzy"

	child := parent.Copy()

	if child.Cwd != parent.Cwd {
		t.Errorf("child.Cwd = %q, want %q (parent's Cwd at copy time)", child.Cwd, parent.Cwd)
	}
}

// TestCopy_FreeFDInChildDoesNotAffectParent verifies that freeing an FD in the
// child does not remove the entry from the parent's table. The two FD tables
// must be independent.
func TestCopy_FreeFDInChildDoesNotAffectParent(t *testing.T) {
	parent := New()
	parent.Put(3, &Entry{Kind: KindFile, Handle: 1, Path: "/x"})

	child := parent.Copy()
	child.Free(3)

	if parent.Get(3) == nil {
		t.Error("Free on child's fd 3 removed it from the parent's table; the two tables must be independent")
	}
	if child.Get(3) != nil {
		t.Error("fd 3 not removed from child's table after child.Free(3)")
	}
}

// TestErrpipeCloseContract is the integration test for the os/exec errpipe
// handshake, which hangs Run() if either Copy or the sweep gets the pipe's
// writer count wrong.
//
// Scenario (mirrors Go's os/exec internals):
//   1. Parent creates a pipe (rEnd, wEnd). wEnd is O_CLOEXEC.
//   2. Clone: child inherits a COPY of parent's FDT.
//      After the copy buf.writers must be 2 (one for each live write-end).
//   3. execve in the child: CloseCloexecFDs sweeps wEnd in the child.
//      This must call wEnd.Close() (decrement writers: 2 → 1).
//   4. Post-exec, parent closes its own write-end (sysClose): writers 1 → 0.
//   5. Parent reads from rEnd → gets EOF (0, nil). os/exec interprets this as
//      "exec succeeded".
//
// If Copy drops the entry: child has no wEnd at all, CloseCloexecFDs closes nothing,
// writers stays 1, parent read blocks forever.
// Without the callback in CloseCloexecFDs: writers stays 2, parent
// read blocks forever even after parent closes its own write-end.
func TestErrpipeCloseContract(t *testing.T) {
	parent := New()
	rEnd, wEnd := pipe.New()
	// Pipe read-end is NOT cloexec (parent keeps it to read exec-status).
	parent.Put(3, &Entry{Kind: KindPipeRead, Pipe: rEnd, Cloexec: false})
	// Pipe write-end IS cloexec: must close at exec.
	parent.Put(4, &Entry{Kind: KindPipeWrite, Pipe: wEnd, Cloexec: true})

	// Step 2: clone — child inherits a copy of the parent's FDT.
	// After copy, buf.writers must be 2 (parent write-end + child write-end).
	child := parent.Copy()

	if child.Get(4) == nil {
		t.Fatal("child.Get(4) == nil after Copy; write-end not inherited")
	}

	// Step 3: child execve — sweep cloexec FDs.
	// This must close the child's write-end, decrementing writers: 2 → 1.
	child.CloseCloexecFDs(closeEnd)

	// Step 4: parent closes its own write-end (sysClose).
	// writers: 1 → 0.
	if e := parent.Get(4); e != nil && e.Pipe != nil {
		e.Pipe.Close()
	}
	parent.Free(4)

	// Step 5: read must return EOF (n=0, err=nil) — not ErrWouldBlock.
	buf := make([]byte, 1)
	n, err := rEnd.Read(buf)
	if n != 0 || err != nil {
		t.Errorf("errpipe read after both write-ends closed: got (%d, %v), want (0, nil) [EOF].\n"+
			"If err==pipe.ErrWouldBlock: writers>0 (CloseCloexecFDs did not close the entry).\n"+
			"If child.Get(4)==nil above: Copy did not inherit the write-end.", n, err)
	}
}

// TestCopy_CloexecEntryNotInChild verifies that Copy followed by
// CloseCloexecFDs leaves cloexec FDs absent from the child but present in the
// parent. This is the post-exec state: the child's exec step closed them; the
// parent's table is untouched.
func TestCopy_CloexecEntryNotInChild(t *testing.T) {
	parent := New()
	// fd 3: cloexec — must vanish from child after sweep.
	parent.Put(3, &Entry{Kind: KindFile, Handle: 0x10, Cloexec: true})
	// fd 4: NOT cloexec — must survive in child.
	parent.Put(4, &Entry{Kind: KindFile, Handle: 0x20, Cloexec: false})

	child := parent.Copy()
	child.CloseCloexecFDs(closeEnd)

	if child.Get(3) != nil {
		t.Error("fd 3 (cloexec) still open in child after CloseCloexecFDs sweep")
	}
	if child.Get(4) == nil {
		t.Error("fd 4 (non-cloexec) was wrongly swept from child")
	}
	// Parent's table must be untouched by the child's sweep.
	if parent.Get(3) == nil {
		t.Error("child's CloseCloexecFDs removed fd 3 from the PARENT's table; tables must be independent")
	}
}

// closeEnd is the part of the shepherd's closeEntry that is about pipes.
func closeEnd(e *Entry) {
	if e.Pipe != nil {
		e.Pipe.Close()
	}
}
