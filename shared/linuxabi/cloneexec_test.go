// Spec-lock tests for the clone_exec intent encoding (MAZ-118).

package linuxabi

import (
	"testing"
	"unsafe"
)

// TestIntentKindsAreDistinct — the four kinds must be distinct values so a
// consumer can switch on Kind without collisions.
func TestIntentKindsAreDistinct(t *testing.T) {
	kinds := map[IntentKind]string{
		IntentNone:   "IntentNone",
		IntentDup3:   "IntentDup3",
		IntentClose:  "IntentClose",
		IntentFSetFD: "IntentFSetFD",
	}
	if len(kinds) != 4 {
		t.Fatalf("intent-kind set deduped to %d entries; expected 4 distinct values", len(kinds))
	}
}

// TestIntentNoneIsZeroValue — a zero-initialized op must read as IntentNone
// so a zeroed op is not mistaken for a real one.
func TestIntentNoneIsZeroValue(t *testing.T) {
	var op IntentOp
	if op.Kind != IntentNone {
		t.Errorf("zero-value IntentOp.Kind = %d, want IntentNone (%d)", op.Kind, IntentNone)
	}
}

// TestIntentOpSize — size is part of the params wire format.
func TestIntentOpSize(t *testing.T) {
	const want = 16
	if got := unsafe.Sizeof(IntentOp{}); got != want {
		t.Errorf("sizeof(IntentOp) = %d, want %d", got, want)
	}
}
