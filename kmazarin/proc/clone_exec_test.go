package proc

import "testing"

// A Shepherd handed out by ShepherdStorage must not carry the startup state of
// the shepherd that held its slot before: a stale parent would get the next
// child's exit event, and a stale mask would misroute its console writes.
func TestShepherdStartupStateZeroOnSlotReuse(t *testing.T) {
	s := NewShepherdStorage()
	first, err := s.Allocate(MinPID)
	if err != nil {
		t.Fatalf("Allocate(%d) returned err: %v", MinPID, err)
	}
	first.SetStartupState(MinPID+5, 0b11)
	s.Release(MinPID)

	sh, err := s.Allocate(MinPID + 1)
	if err != nil {
		t.Fatalf("Allocate(%d) returned err: %v", MinPID+1, err)
	}
	if sh != first {
		t.Fatalf("the second Allocate did not reuse the released slot (%p, first was %p): this test no longer exercises reuse", sh, first)
	}
	if sh.ParentPID != 0 {
		t.Errorf("reused Shepherd.ParentPID = %d, want 0", sh.ParentPID)
	}
	if sh.StdioRedirectMask != 0 {
		t.Errorf("reused Shepherd.StdioRedirectMask = %#b, want 0", sh.StdioRedirectMask)
	}
}
