package proc

import "testing"

// TestNotificationEventDistinctTypes sanity-checks that the three event
// types are distinct (no enum collisions).
func TestNotificationEventDistinctTypes(t *testing.T) {
	if EventChildExit == EventParentDeath ||
		EventChildExit == EventExecComplete ||
		EventParentDeath == EventExecComplete {
		t.Errorf("event type enum collision: ChildExit=%d ParentDeath=%d ExecComplete=%d",
			EventChildExit, EventParentDeath, EventExecComplete)
	}
	if EventChildExit == 0 || EventParentDeath == 0 || EventExecComplete == 0 {
		t.Errorf("event type enum should not use 0 (reserved for zero-value); got ChildExit=%d ParentDeath=%d ExecComplete=%d",
			EventChildExit, EventParentDeath, EventExecComplete)
	}
}
