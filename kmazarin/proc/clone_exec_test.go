package proc

import (
	"testing"
	"unsafe"
)

// MAZ-75 Phase 0 — spec-locking tests for the clone_exec request types
// and the new Shepherd.StartupIntent / StartupCwd storage fields. These
// tests are intentionally light: they assert struct size + zero-value
// invariants. The end-to-end behavior of clone_exec is verified by the
// xfertest stage landed in Item 7 of the Plan.

func TestCloneExecIntentKindsAreDistinct(t *testing.T) {
	kinds := map[CloneExecIntentKind]string{
		IntentNone:   "IntentNone",
		IntentDup3:   "IntentDup3",
		IntentClose:  "IntentClose",
		IntentFSetFD: "IntentFSetFD",
	}
	if len(kinds) != 4 {
		t.Fatalf("intent-kind set deduped to %d entries; expected 4 distinct values", len(kinds))
	}
}

func TestIntentNoneIsZeroValue(t *testing.T) {
	// A zero-initialized op must be safely interpretable as IntentNone so
	// that unused trailing slots in Shepherd.StartupIntent don't get
	// misinterpreted as real ops.
	var op CloneExecIntentOp
	if op.Kind != IntentNone {
		t.Errorf("zero-value CloneExecIntentOp.Kind = %d, want IntentNone (%d)",
			op.Kind, IntentNone)
	}
}

func TestCloneExecIntentOpSize(t *testing.T) {
	// Size is part of the contract — the per-Shepherd StartupIntent array
	// budget assumes 16-byte ops. If the size changes, the assertion
	// changes deliberately + the Shepherd struct size grows accordingly.
	const want = 16
	if got := unsafe.Sizeof(CloneExecIntentOp{}); got != want {
		t.Errorf("sizeof(CloneExecIntentOp) = %d, want %d", got, want)
	}
}

func TestShepherdStartupIntentZeroOnSlotReuse(t *testing.T) {
	// A Shepherd handed out by ShepherdStorage must have empty
	// StartupIntent / StartupCwd, also when its slot held another shepherd
	// before: a stale op left in the slot would be replayed against the
	// next shepherd's fd table at startup. So dirty every byte of both
	// fields, release the slot, and take it again under a new PID.
	s := NewShepherdStorage()
	first, err := s.Allocate(MinPID)
	if err != nil {
		t.Fatalf("Allocate(%d) returned err: %v", MinPID, err)
	}
	for i := range first.StartupIntent {
		first.StartupIntent[i] = CloneExecIntentOp{Kind: IntentDup3, Arg0: 3, Arg1: 1, Arg2: 7}
	}
	first.NumStartupIntent = uint32(len(first.StartupIntent))
	for i := range first.StartupCwd {
		first.StartupCwd[i] = 'x'
	}
	first.StartupCwdLen = uint32(len(first.StartupCwd))
	s.Release(MinPID)

	sh, err := s.Allocate(MinPID + 1)
	if err != nil {
		t.Fatalf("Allocate(%d) returned err: %v", MinPID+1, err)
	}
	if sh != first {
		t.Fatalf("the second Allocate did not reuse the released slot (%p, first was %p): this test no longer exercises reuse", sh, first)
	}
	if sh.NumStartupIntent != 0 {
		t.Errorf("reused Shepherd.NumStartupIntent = %d, want 0", sh.NumStartupIntent)
	}
	if sh.StartupCwdLen != 0 {
		t.Errorf("reused Shepherd.StartupCwdLen = %d, want 0", sh.StartupCwdLen)
	}
	for i, op := range sh.StartupIntent {
		if op != (CloneExecIntentOp{}) {
			t.Errorf("reused Shepherd.StartupIntent[%d] = %+v, want the zero op", i, op)
		}
	}
	for i, b := range sh.StartupCwd {
		if b != 0 {
			t.Errorf("reused Shepherd.StartupCwd[%d] = 0x%02x, want 0", i, b)
		}
	}
}
