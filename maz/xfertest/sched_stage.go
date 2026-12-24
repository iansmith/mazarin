package main

import (
	"runtime"
	"sync/atomic"
	"syscall"
	"time"

	"mazzy/mazarin/sys"
	"mazzy/mazarin/uring"
)

// The MAZ-279 stage: two things the kernel's scheduler must do for a thread
// that waits on a deadline. Both were lost wakes, and both hung boots.
//
//	short sleeps   a nanosleep returns, however short it is. The kernel used
//	               to put the deadline on its queue first and mark the thread
//	               sleeping afterwards. A sleep shorter than that stretch of
//	               kernel code had already expired when the block path looked
//	               at the queue: the deadline was taken off for a thread that
//	               was not sleeping yet and thrown away, and the thread then
//	               slept with nothing left to wake it. The Go runtime's sysmon
//	               sleeps 20 µs at a time; when it was the one that never
//	               woke, a thread blocked in a system call kept its P for good
//	               and the program stopped (the [bwstress] hang).
//
//	thread 0 wake  the kernel's own thread, which hands work that needs a
//	               growable stack to the kernel's goroutines, wakes when its
//	               deadline passes even while another thread stays runnable.
//	               It used to stay asleep until the whole machine went idle,
//	               and a boot that never went idle stalled.
const schedTag = "[schedtest] "

const (
	// shortSleepRounds sleeps of 1 to 20 µs. On the kernel with the fault
	// the first one issued while no other thread was ready never returned.
	shortSleepRounds = 3000
	// shortSleepStall: no sleep returned for this long.
	shortSleepStall = 5 * time.Second

	// t0SpinFor is how long the spinner keeps a thread runnable. It bounds
	// the stage on a kernel with the fault: thread 0 is revived when the
	// spinner stops and the machine goes idle, so there a request takes
	// what is left of this time.
	t0SpinFor = 12 * time.Second
	// t0Limit is the longest a request to thread 0 may take while the
	// spinner runs. A request is several hops, each of which can wait one
	// preemption interval (about 100 ms) behind the spinner: thread 0 wakes
	// from its sleep, a kernel goroutine does the work on another kernel
	// thread, the caller is woken. Measured on the fixed kernel under
	// emulation: 320 to 540 ms for the worst of three in most boots, 2 to
	// 4.1 s in 12 of 53, some of them on an overloaded host. The limit sits
	// well above that and well below t0SpinFor, so it separates "woken by its
	// deadline" from "woken when the spinner stopped" and nothing finer.
	t0Limit = 8 * time.Second
	// t0Requests is the number of requests timed.
	t0Requests = 3
)

// testSched runs the two cases and prints one line per case.
func testSched(targetSID int) bool {
	ok := testShortSleeps()
	ok = testThread0Wake(targetSID) && ok
	return ok
}

// testShortSleeps issues shortSleepRounds very short sleeps from one locked
// thread and fails when one of them does not return.
//
// Its PASS line also reports how many wakes the kernel parked for this
// shepherd during the stage (sys.ParkedWakeCount): a sleep this short can
// expire while its thread is still on the way to being switched out, and the
// kernel then parks the wake until the context is saved. It is printed, not
// asserted: whether a deadline expires inside that window depends on what
// else is runnable. [bwstress] prints the same count for its own stage.
func testShortSleeps() bool {
	parked0 := sys.ParkedWakeCount()
	var round atomic.Int64
	done := make(chan error, 1)
	go func() {
		runtime.LockOSThread()
		defer runtime.UnlockOSThread()
		for i := 0; i < shortSleepRounds; i++ {
			ts := syscall.Timespec{Nsec: int64(1000 * (1 + i%20))}
			if err := syscall.Nanosleep(&ts, nil); err != nil && err != syscall.EINTR {
				done <- err
				return
			}
			round.Store(int64(i + 1))
		}
		done <- nil
	}()

	last := int64(-1)
	lastMove := time.Now()
	tick := time.NewTicker(250 * time.Millisecond)
	defer tick.Stop()
	for {
		select {
		case err := <-done:
			if err != nil {
				sys.UartWriteString(schedTag + "FAIL short sleeps: nanosleep: " + err.Error() + "\n")
				return false
			}
			sys.UartWriteString(schedTag + "PASS short sleeps (" + sys.Itoa(int64(shortSleepRounds)) +
				" returned, parked wakes=" + sys.Itoa(int64(sys.ParkedWakeCount()-parked0)) + ")\n")
			return true
		case <-tick.C:
			if r := round.Load(); r != last {
				last, lastMove = r, time.Now()
				continue
			}
			if time.Since(lastMove) < shortSleepStall {
				continue
			}
			sys.UartWriteString(schedTag + "FAIL short sleeps: sleep " + sys.Itoa(last) + " of " +
				sys.Itoa(int64(shortSleepRounds)) + " did not return in " +
				sys.Itoa(int64(shortSleepStall/time.Second)) + " s\n")
			return false
		}
	}
}

// testThread0Wake times requests that only thread 0 can serve (a uring
// connect goes through the kernel's work queue, which thread 0 relays) while
// a spinner keeps one thread runnable, so that the machine never goes idle.
func testThread0Wake(targetSID int) bool {
	id := uring.FindUringIDBySID(targetSID)
	if id == 0 {
		sys.UartWriteString(schedTag + "FAIL thread 0 wake: no uring id for sid " + sys.Itoa(int64(targetSID)) + "\n")
		return false
	}

	var stop atomic.Bool
	spinDone := make(chan struct{})
	go func() {
		runtime.LockOSThread()
		defer runtime.UnlockOSThread()
		defer close(spinDone)
		for end := time.Now().Add(t0SpinFor); !stop.Load() && time.Now().Before(end); {
			for i := 0; i < 1<<16; i++ {
			}
		}
	}()
	defer func() {
		stop.Store(true)
		<-spinDone
	}()
	// Let the spinner start, and thread 0 go to sleep on its deadline.
	time.Sleep(50 * time.Millisecond)

	var worst time.Duration
	for i := 0; i < t0Requests; i++ {
		start := time.Now()
		h, err := uring.Connect(id)
		took := time.Since(start)
		if err != nil {
			sys.UartWriteString(schedTag + "FAIL thread 0 wake: uring connect: " + err.Error() + "\n")
			return false
		}
		if err := uring.Release(h); err != nil {
			sys.UartWriteString(schedTag + "FAIL thread 0 wake: uring release: " + err.Error() + "\n")
			return false
		}
		if took > worst {
			worst = took
		}
	}
	if worst > t0Limit {
		sys.UartWriteString(schedTag + "FAIL thread 0 wake: a request waited " +
			sys.Itoa(int64(worst/time.Millisecond)) + " ms for thread 0 while another thread stayed runnable (limit " +
			sys.Itoa(int64(t0Limit/time.Millisecond)) + " ms)\n")
		return false
	}
	sys.UartWriteString(schedTag + "PASS thread 0 wake (worst " + sys.Itoa(int64(worst/time.Millisecond)) + " ms)\n")
	return true
}
