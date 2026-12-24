package mapfail

import "testing"

const (
	tester = int16(21) // the shepherd that arms the injection
	other  = int16(22) // any other shepherd
)

// consumeN makes n calls as sid and returns how many of them fired.
func consumeN(sid int16, n int) int {
	fired := 0
	for i := 0; i < n; i++ {
		if Consume(sid) {
			fired++
		}
	}
	return fired
}

func reset(t *testing.T) {
	t.Helper()
	state.Store(0)
	t.Cleanup(func() { state.Store(0) })
}

func TestDisarmedNeverFiresAndKeepsNoCount(t *testing.T) {
	reset(t)
	if Armed() {
		t.Fatalf("Armed() is true before any Arm")
	}
	if n := consumeN(tester, 1000); n != 0 {
		t.Errorf("%d of 1000 calls fired while disarmed", n)
	}
	// The old counter went down on every call while disarmed and could wrap
	// round to 0. Disarmed calls must leave the state alone.
	if s := state.Load(); s != 0 {
		t.Errorf("state = %#x after disarmed calls, want 0", s)
	}
}

func TestFiresOnTheNthCallOfTheArmingShepherdOnly(t *testing.T) {
	reset(t)
	Arm(tester, 3)
	if !Armed() {
		t.Fatalf("Armed() is false after Arm")
	}
	if Consume(tester) || Consume(tester) {
		t.Fatalf("fired before the 3rd call")
	}
	if !Consume(tester) {
		t.Fatalf("the 3rd call did not fire")
	}
	// The rollback after a failed map calls again: it must not fail too.
	if n := consumeN(tester, 100); n != 0 {
		t.Errorf("%d calls fired after the injection was used up", n)
	}
	if Armed() {
		t.Errorf("still armed after firing")
	}
}

// The fault this package exists for: another process mapped a page while the
// tester was armed, took the failure, and the tester's own call succeeded.
func TestCallsOfOtherShepherdsNeitherFireNorCount(t *testing.T) {
	reset(t)
	Arm(tester, 2)
	if n := consumeN(other, 50); n != 0 {
		t.Fatalf("%d calls of another shepherd fired", n)
	}
	if Consume(tester) {
		t.Fatalf("the tester's 1st call fired: calls of another shepherd were counted")
	}
	if !Consume(tester) {
		t.Fatalf("the tester's 2nd call did not fire")
	}
}

func TestArmingAgainStartsTheCountAgain(t *testing.T) {
	reset(t)
	Arm(tester, 5)
	Consume(tester)
	Arm(tester, 2)
	if Consume(tester) {
		t.Fatalf("fired on the 1st call after re-arming with 2")
	}
	if !Consume(tester) {
		t.Fatalf("did not fire on the 2nd call after re-arming with 2")
	}
}

func TestDisarm(t *testing.T) {
	reset(t)
	Arm(tester, 1)
	Disarm(other)
	if !Armed() {
		t.Fatalf("another shepherd's Disarm cleared the tester's injection")
	}
	Disarm(tester)
	if Armed() {
		t.Fatalf("still armed after the owner's Disarm")
	}
	if Consume(tester) {
		t.Errorf("fired after Disarm")
	}
}

func TestArmWithZeroOrLessDisarms(t *testing.T) {
	for _, n := range []int32{0, -1, -1 << 31} {
		reset(t)
		Arm(tester, 4)
		Arm(tester, n)
		if Armed() {
			t.Errorf("Arm(%d) left the injection armed", n)
		}
		Arm(tester, 4)
		Arm(other, n)
		if !Armed() {
			t.Errorf("Arm(%d) by another shepherd cleared the tester's injection", n)
		}
	}
}

// A shepherd that dies while armed is disarmed by the kernel's teardown
// (Disarm with its SID). The next shepherd to get that SID must not inherit
// the failure.
func TestDeadShepherdsInjectionDoesNotReachTheNextOwnerOfItsSID(t *testing.T) {
	reset(t)
	Arm(tester, 1)
	Disarm(tester) // teardown
	if n := consumeN(tester, 10); n != 0 {
		t.Errorf("%d calls fired for the new owner of the SID", n)
	}
}

func TestLargestCountAndNegativeSID(t *testing.T) {
	reset(t)
	Arm(-1, 1<<31-1)
	if Consume(tester) {
		t.Fatalf("fired for a shepherd that did not arm")
	}
	if Consume(-1) {
		t.Fatalf("fired on the 1st of 2^31-1 calls")
	}
	if got, want := uint32(state.Load()), uint32(1<<31-2); got != want {
		t.Errorf("count = %d after one call, want %d", got, want)
	}
}
