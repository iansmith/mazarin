package teststage

import (
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"
)

// fakeClock hands out one channel per After call. The test fires a limit by
// sending on it, so no test waits for real time.
type fakeClock struct {
	mu     sync.Mutex
	called *sync.Cond // on mu: After was called
	limits []time.Duration
	chans  []chan time.Time
}

func (c *fakeClock) after(d time.Duration) <-chan time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	ch := make(chan time.Time, 1)
	c.limits = append(c.limits, d)
	c.chans = append(c.chans, ch)
	c.called.Broadcast()
	return ch
}

// fire lets the limit of the n-th Run call pass. Run starts the stage before
// it asks for the limit, so fire waits until it has asked.
func (c *fakeClock) fire(n int) {
	c.mu.Lock()
	for len(c.chans) <= n {
		c.called.Wait()
	}
	ch := c.chans[n]
	c.mu.Unlock()
	ch <- time.Time{}
}

// log collects what a Runner writes.
type log struct {
	mu    sync.Mutex
	lines []string
}

func (l *log) write(s string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.lines = append(l.lines, s)
}

func (l *log) text() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return strings.Join(l.lines, "")
}

// result waits for Run to return. Run must return once its limit has passed;
// the real-time guard only ends a test of a Run that does not.
func result(t *testing.T, ch <-chan bool) bool {
	t.Helper()
	select {
	case ok := <-ch:
		return ok
	case <-time.After(5 * time.Second):
		t.Fatalf("Run did not return after its limit had passed")
		return false
	}
}

func newTestRunner() (*Runner, *fakeClock, *log) {
	c, l := &fakeClock{}, &log{}
	c.called = sync.NewCond(&c.mu)
	r := New("[t] ", l.write)
	r.after = c.after
	return r, c, l
}

func TestStageThatFinishesKeepsItsResultAndPrintsNoTimeout(t *testing.T) {
	r, c, l := newTestRunner()
	for _, want := range []bool{true, false} {
		got := r.Run("quick", 7*time.Second, func(s *Stage) bool {
			s.Say("line from the stage")
			return want
		})
		if got != want {
			t.Errorf("Run returned %v for a stage that returned %v", got, want)
		}
	}
	if got, want := l.text(), "[t] line from the stage\n[t] line from the stage\n"; got != want {
		t.Errorf("output = %q, want %q", got, want)
	}
	if len(c.limits) != 2 || c.limits[0] != 7*time.Second {
		t.Errorf("limits asked of the clock = %v, want two of 7s", c.limits)
	}
}

func TestStageThatHangsFailsWithOneLineAndRunReturns(t *testing.T) {
	r, c, l := newTestRunner()
	entered := make(chan struct{})
	release := make(chan struct{})
	defer close(release)
	done := make(chan bool, 1)
	go func() {
		done <- r.Run("udp echo", 20*time.Second, func(s *Stage) bool {
			close(entered)
			<-release // the lost message: this never comes
			return true
		})
	}()
	<-entered
	c.fire(0)
	if result(t, done) {
		t.Errorf("Run returned true for a stage that timed out")
	}
	if got, want := l.text(), "[t] FAIL udp echo timed out after 20 s\n"; got != want {
		t.Errorf("output = %q, want %q", got, want)
	}
}

// The case the TODO above xfertest's testRealTCPExample described: the stage
// was given up, then its goroutine wakes and prints its own verdict.
func TestAbandonedStagePrintsNothingAfterItsFailLine(t *testing.T) {
	r, c, l := newTestRunner()
	entered := make(chan struct{})
	release := make(chan struct{})
	finished := make(chan struct{})
	done := make(chan bool, 1)
	go func() {
		done <- r.Run("slow", 5*time.Second, func(s *Stage) bool {
			close(entered)
			<-release
			s.Say("PASS slow")
			s.Say("FAIL slow: late error")
			close(finished)
			return true
		})
	}()
	<-entered
	c.fire(0)
	if result(t, done) {
		t.Fatalf("Run returned true for a stage that timed out")
	}
	close(release)
	<-finished
	if got, want := l.text(), "[t] FAIL slow timed out after 5 s\n"; got != want {
		t.Errorf("output = %q, want %q", got, want)
	}
}

// A stage that was given up must not silence the stages after it.
func TestNextStageStillPrintsAfterATimeout(t *testing.T) {
	r, c, l := newTestRunner()
	entered := make(chan struct{})
	release := make(chan struct{})
	defer close(release)
	done := make(chan bool, 1)
	go func() {
		done <- r.Run("first", time.Second, func(s *Stage) bool {
			close(entered)
			<-release
			return true
		})
	}()
	<-entered
	c.fire(0)
	result(t, done)
	if !r.Run("second", time.Second, func(s *Stage) bool {
		s.Say("PASS second")
		return true
	}) {
		t.Errorf("the stage after a timeout returned false")
	}
	if got, want := l.text(), "[t] FAIL first timed out after 1 s\n[t] PASS second\n"; got != want {
		t.Errorf("output = %q, want %q", got, want)
	}
}

func TestSayOutsideRunPrintsWithTheTag(t *testing.T) {
	r, _, l := newTestRunner()
	r.Say("start")
	if got, want := l.text(), "[t] start\n"; got != want {
		t.Errorf("output = %q, want %q", got, want)
	}
}

// Two stages wait on one channel. The first is given up; the message that
// comes afterwards belongs to the second and must reach it.
func TestAbandonedStageDoesNotTakeTheNextStagesMessage(t *testing.T) {
	r, c, _ := newTestRunner()
	msgs := make(chan int)
	left := make(chan struct{})
	wait := func(s *Stage) bool {
		select {
		case <-msgs:
			return true
		case <-s.GivenUp():
			close(left)
			return false
		}
	}
	entered := make(chan struct{})
	done := make(chan bool, 1)
	go func() {
		done <- r.Run("first", time.Second, func(s *Stage) bool {
			close(entered)
			return wait(s)
		})
	}()
	<-entered
	c.fire(0)
	if result(t, done) {
		t.Fatalf("Run returned true for a stage that timed out")
	}
	select {
	case <-left:
	case <-time.After(5 * time.Second):
		t.Fatalf("the abandoned stage is still waiting on the shared channel")
	}
	go func() { done <- r.Run("second", time.Second, wait) }()
	msgs <- 1
	if !result(t, done) {
		t.Errorf("the second stage did not get its message")
	}
}

// The stage has finished and its limit has passed too before Run looks. The
// result counts: a PASS line must not be followed by a timeout FAIL line.
// select picks at random between the two, hence the many rounds.
func TestStageThatFinishedIsNotReportedAsTimedOut(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		for range 100 {
			r, _, l := newTestRunner()
			r.after = func(time.Duration) <-chan time.Time {
				synctest.Wait() // until the stage's goroutine has delivered its result
				limit := make(chan time.Time)
				close(limit)
				return limit
			}
			if !r.Run("late", time.Second, func(s *Stage) bool {
				s.Say("PASS late")
				return true
			}) {
				t.Fatalf("Run returned false for a stage that finished; output %q", l.text())
			}
		}
	})
}
