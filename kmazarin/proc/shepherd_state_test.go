package proc

import "testing"

// TestShepherdNewHasNoParent verifies that a freshly-constructed Shepherd
// has ParentPID = 0 (= no parent; boot-time / kernel-launched marker).
func TestShepherdNewHasNoParent(t *testing.T) {
	var s Shepherd
	if s.ParentPID != 0 {
		t.Errorf("fresh Shepherd.ParentPID = %d, want 0", s.ParentPID)
	}
}
