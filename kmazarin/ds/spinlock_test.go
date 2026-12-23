//go:build arm64

package ds

import (
	"sync"
	"testing"
	"time"
)

// TestSpinlockBasic tests basic lock/unlock in single-threaded context
func TestSpinlockBasic(t *testing.T) {
	var s Spinlock

	// Initially unlocked
	if s.locked != 0 {
		t.Errorf("expected locked=0, got %d", s.locked)
	}

	// Lock should succeed
	s.Lock()
	if s.locked != 1 {
		t.Errorf("after Lock(): expected locked=1, got %d", s.locked)
	}

	// Unlock should clear
	s.Unlock()
	if s.locked != 0 {
		t.Errorf("after Unlock(): expected locked=0, got %d", s.locked)
	}

	// Should be able to lock again
	s.Lock()
	if s.locked != 1 {
		t.Errorf("after second Lock(): expected locked=1, got %d", s.locked)
	}
	s.Unlock()
}

// TestSpinlockConcurrent tests multiple goroutines contending for the lock
// Note: Minimal contention test because spinlock has 2μs timeout (kernel-appropriate)
func TestSpinlockConcurrent(t *testing.T) {
	var s Spinlock
	var counter int64
	const numGoroutines = 2 // Minimal contention for 2μs timeout
	const increments = 50   // Minimal iterations to reduce contention

	var wg sync.WaitGroup
	wg.Add(numGoroutines)

	for i := 0; i < numGoroutines; i++ {
		go func() {
			defer wg.Done()
			for j := 0; j < increments; j++ {
				s.Lock()
				// Critical section - keep it very short
				counter++
				s.Unlock()
			}
		}()
	}

	wg.Wait()

	expected := int64(numGoroutines * increments)
	if counter != expected {
		t.Errorf("expected counter=%d, got %d", expected, counter)
	}
}


// TestNanoWait verifies nanoWait timing accuracy
func TestNanoWait(t *testing.T) {
	// Test that nanoWait actually waits
	// We can't test exact timing in a unit test (Go scheduler, OS jitter),
	// but we can verify it takes at least some time

	const ticks = 31 // 500ns at 62.5MHz

	start := time.Now()
	nanoWait(ticks)
	elapsed := time.Since(start)

	// Should take at least 100ns (very conservative, actual is 500ns)
	// Allow for measurement overhead and timer resolution
	if elapsed < 100*time.Nanosecond {
		t.Errorf("nanoWait(%d) took %v, expected >= 100ns", ticks, elapsed)
	}

	// Should not take an unreasonably long time (> 100μs)
	if elapsed > 100*time.Microsecond {
		t.Errorf("nanoWait(%d) took %v, expected < 100μs", ticks, elapsed)
	}

	t.Logf("nanoWait(%d ticks) took %v", ticks, elapsed)
}

// TestCompareAndSwapUint32 tests the CAS primitive directly
func TestCompareAndSwapUint32(t *testing.T) {
	var val uint32 = 0

	// CAS should succeed when old matches
	elapsed := CompareAndSwapUint32(&val, 0, 1)
	if elapsed == 0 {
		t.Error("CAS(0->1) failed (returned 0)")
	}
	if val != 1 {
		t.Errorf("after CAS: expected val=1, got %d", val)
	}
	t.Logf("CAS(0->1) succeeded in %d ticks", elapsed)

	// CAS should fail when old doesn't match
	elapsed = CompareAndSwapUint32(&val, 0, 2)
	if elapsed != 0 {
		t.Error("CAS(0->2) succeeded when val=1")
	}
	if val != 1 {
		t.Errorf("after failed CAS: expected val=1, got %d", val)
	}

	// CAS should succeed when old matches again
	elapsed = CompareAndSwapUint32(&val, 1, 42)
	if elapsed == 0 {
		t.Error("CAS(1->42) failed (returned 0)")
	}
	if val != 42 {
		t.Errorf("after CAS: expected val=42, got %d", val)
	}
	t.Logf("CAS(1->42) succeeded in %d ticks", elapsed)
}

// TestCurrentTime tests the CurrentTime function with fake and real time
func TestCurrentTime(t *testing.T) {
	// Test with fakeTime = 0 (should read hardware counter)
	realTime1 := CurrentTime(0)
	realTime2 := CurrentTime(0)

	if realTime2 < realTime1 {
		t.Errorf("real time went backwards: %d -> %d", realTime1, realTime2)
	}
	t.Logf("Real time: %d -> %d (delta: %d)", realTime1, realTime2, realTime2-realTime1)

	// Test with fakeTime = 12345 (should return fake value)
	fakeTime := CurrentTime(12345)
	if fakeTime != 12345 {
		t.Errorf("expected fake time 12345, got %d", fakeTime)
	}

	// Test with another fake value
	fakeTime = CurrentTime(99999)
	if fakeTime != 99999 {
		t.Errorf("expected fake time 99999, got %d", fakeTime)
	}
}

// TestStoreUint32 tests the atomic store primitive directly
func TestStoreUint32(t *testing.T) {
	var val uint32 = 0

	StoreUint32(&val, 99)
	if val != 99 {
		t.Errorf("after Store(99): expected val=99, got %d", val)
	}

	StoreUint32(&val, 0)
	if val != 0 {
		t.Errorf("after Store(0): expected val=0, got %d", val)
	}
}

// BenchmarkSpinlockUncontended benchmarks lock/unlock with no contention
func BenchmarkSpinlockUncontended(b *testing.B) {
	var s Spinlock
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		s.Lock()
		s.Unlock()
	}
}

// BenchmarkSpinlockContended benchmarks lock/unlock with contention
func BenchmarkSpinlockContended(b *testing.B) {
	var s Spinlock
	b.RunParallel(func(pb *testing.PB) {
		for pb.Next() {
			s.Lock()
			s.Unlock()
		}
	})
}

// ==============================================================================
// Test stub verification tests
// ==============================================================================

// countingStubs returns a CAS function and a wait function for Init that
// count their calls. The CAS fails for the first failures calls and then does
// a real compare-and-swap.
func countingStubs(failures int, casCalls, waitCalls *int, waitTicks *[]uint64) (func(addr *uint32, old, new uint32) uint64, func(ticks uint64)) {
	cas := func(addr *uint32, old, new uint32) uint64 {
		*casCalls++
		if *casCalls <= failures {
			return SpinlockLose(addr, old, new)
		}
		return CompareAndSwapUint32(addr, old, new)
	}
	wait := func(ticks uint64) {
		*waitCalls++
		if waitTicks != nil {
			*waitTicks = append(*waitTicks, ticks)
		}
	}
	return cas, wait
}

// TestSpinlockWin verifies that a CAS which succeeds at once takes the lock
// with one attempt and no backoff wait.
func TestSpinlockWin(t *testing.T) {
	var s Spinlock
	var casCalls, waitCalls int
	cas, wait := countingStubs(0, &casCalls, &waitCalls, nil)
	s.Init(cas, wait)

	s.Lock()

	if casCalls != 1 || waitCalls != 0 {
		t.Errorf("uncontended Lock made %d CAS attempts and %d waits, want 1 and 0", casCalls, waitCalls)
	}
	if s.locked != 1 {
		t.Errorf("after Lock(): expected locked=1, got %d", s.locked)
	}

	// The SpinlockWin stub reports success without touching the lock word.
	var stub Spinlock
	stub.Init(SpinlockWin, NanoWaitStub)
	if !stub.tryAcquire() {
		t.Error("tryAcquire with SpinlockWin reported failure")
	}
	if stub.locked != 0 {
		t.Errorf("SpinlockWin changed the lock word to %d", stub.locked)
	}
}

// TestSpinlockRetriesUntilFree verifies that Lock keeps trying while the CAS
// fails, waits SpinBackoffTicks between attempts, and takes the lock on the
// first attempt that succeeds.
func TestSpinlockRetriesUntilFree(t *testing.T) {
	var s Spinlock
	var casCalls, waitCalls int
	var waitTicks []uint64
	cas, wait := countingStubs(3, &casCalls, &waitCalls, &waitTicks)
	s.Init(cas, wait)

	s.Lock()

	if casCalls != 4 || waitCalls != 3 {
		t.Errorf("Lock after 3 failed attempts made %d CAS attempts and %d waits, want 4 and 3", casCalls, waitCalls)
	}
	for i, ticks := range waitTicks {
		if ticks != SpinBackoffTicks {
			t.Errorf("wait %d was for %d ticks, want SpinBackoffTicks (%d)", i, ticks, SpinBackoffTicks)
		}
	}
	if s.locked != 1 {
		t.Errorf("after Lock(): expected locked=1, got %d", s.locked)
	}
}

// TestSpinlockLose verifies the give-up path: when every CAS fails, the lock
// makes exactly SpinAttempts attempts, waits between them but not after the
// last, and reports failure without taking the lock.
//
// It drives tryAcquire, not Lock. Lock answers the failure with
// spinlockDeadHandler, which writes to the kernel's UART mapping and halts;
// on a host that write is a SIGSEGV that kills the test binary.
func TestSpinlockLose(t *testing.T) {
	var s Spinlock
	var casCalls, waitCalls int
	cas, wait := countingStubs(SpinAttempts, &casCalls, &waitCalls, nil)
	s.Init(cas, wait)

	if s.tryAcquire() {
		t.Fatal("tryAcquire reported success although every CAS failed")
	}
	if casCalls != SpinAttempts {
		t.Errorf("made %d CAS attempts before giving up, want SpinAttempts (%d)", casCalls, SpinAttempts)
	}
	if waitCalls != SpinAttempts-1 {
		t.Errorf("waited %d times, want %d: once between attempts, not after the last", waitCalls, SpinAttempts-1)
	}
	if s.locked != 0 {
		t.Errorf("a lock that was never acquired has locked=%d", s.locked)
	}
}

// TestNanoWaitStub verifies the NanoWaitStub does nothing
func TestNanoWaitStub(t *testing.T) {
	start := time.Now()
	NanoWaitStub(31) // Would normally wait 500ns
	elapsed := time.Since(start)

	// Should be nearly instant (< 1ms including overhead)
	if elapsed > time.Millisecond {
		t.Errorf("NanoWaitStub took %v, expected < 1ms", elapsed)
	}
}

// TestZeroValueSpinlock verifies zero-value Spinlock works immediately
func TestZeroValueSpinlock(t *testing.T) {
	var s Spinlock // Zero-value, no initialization required

	// Should be able to lock/unlock immediately (uses real assembly functions)
	s.Lock()
	if s.locked != 1 {
		t.Errorf("expected locked=1, got %d", s.locked)
	}
	s.Unlock()
	if s.locked != 0 {
		t.Errorf("expected locked=0, got %d", s.locked)
	}
}

// TestInitOverridesDefaults verifies Init() overrides zero-value behavior
func TestInitOverridesDefaults(t *testing.T) {
	var s Spinlock

	// Initially uses defaults (should work)
	s.Lock()
	s.Unlock()

	// After Init with SpinlockWin, should still work
	s.Init(SpinlockWin, NanoWaitStub)
	s.Lock()
	s.Unlock()

	// After Init with SpinlockLose, every attempt fails. tryAcquire is
	// called here because Lock would halt in spinlockDeadHandler (see
	// TestSpinlockLose).
	s.Init(SpinlockLose, NanoWaitStub)
	if s.tryAcquire() {
		t.Error("tryAcquire succeeded after Init with SpinlockLose")
	}
}
