package proc

import "testing"

// MAZ-112: CreateCloneExecThread (kmazarin/kmazarin/threads.go) populates the
// child's startup state under schedulerLock with this one helper, before the
// child is enqueued. The end-to-end check is the boot self-test
// kmazarin/kmazarin/clone_exec_race_selftest.go.
func TestSetStartupStatePopulatesAllRaceSensitiveFields(t *testing.T) {
	s := NewShepherdStorage()
	sh, err := s.Allocate(MinPID)
	if err != nil {
		t.Fatalf("Allocate(%d) returned err: %v", MinPID, err)
	}
	const parent ShepherdId = MinPID + 1
	const mask uint8 = 0b01 // fd 1 redirected (MAZ-149)

	sh.SetStartupState(parent, mask)

	if sh.ParentPID != parent {
		t.Errorf("ParentPID = %d, want %d", sh.ParentPID, parent)
	}
	if sh.StdioRedirectMask != mask {
		t.Errorf("StdioRedirectMask = %#b, want %#b", sh.StdioRedirectMask, mask)
	}
}
