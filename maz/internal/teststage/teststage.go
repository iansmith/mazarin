// Package teststage runs the stages of a boot test program under a time
// limit, so that a stage that waits for something that never comes ends in a
// FAIL line and not in silence.
//
// A boot test program prints `[tag] PASS ...` and `[tag] FAIL ...` lines on
// the serial console and `go tool boot-grade` reads them. A stage that hangs
// prints neither. boot-grade then reports a missing marker, but the log does
// not say which wait hung, and the stages after it never run. Run gives each
// stage a limit; when the limit passes it prints
//
//	[tag] FAIL <stage> timed out after N s
//
// and returns false, and the program goes on to its next stage.
//
// The stage that was given up is still running: Go cannot stop a goroutine.
// It is left behind, blocked or not. Whatever it prints through its Stage
// after the limit is dropped, so no PASS line of a stage follows the FAIL
// line that ended it.
//
// What Run cannot catch:
//
//   - A stopped Go runtime. The limit is a Go timer; if no goroutine of the
//     process runs again (the hang MAZ-279 was opened for), the timer does
//     not fire either and nothing is printed. That case is caught only by
//     the marker that is then missing from the serial log.
//   - A raw system call that never returns. The kernel starts every program
//     with GOMAXPROCS=1, and a RawSyscall keeps that one processor, so the
//     timer cannot fire. os/exec clones this way (rawVforkSyscall): a clone
//     that hangs, or a child that hangs before its execve, prints nothing.
//   - Lines the stage prints without its Stage (straight to the UART, or
//     from code it calls). Those still appear late.
//   - A stage that is slow and not stuck: Run cannot tell the two apart. A
//     stage with a progress counter should watch that instead, as xfertest's
//     [bwstress], [fpregs] and [schedtest] stages do. Set a limit well above
//     the time measured for the stage on the slowest machine it runs on.
//
// The package has no dependency on the Mazarin syscall layer, so it builds
// and is tested on the host; the program hands in the function that writes
// a line.
package teststage

import (
	"strconv"
	"sync"
	"time"
)

// Runner prints the lines of one test program and runs its stages.
type Runner struct {
	tag   string
	write func(string)
	// after is time.After, replaced by a fake clock in the tests.
	after func(time.Duration) <-chan time.Time

	// mu makes "has this stage been given up?" and the write of a line one
	// step, so a late line cannot slip in after the FAIL line.
	mu sync.Mutex
}

// Stage is what a running stage prints through.
type Stage struct {
	r *Runner
	// gaveUp is closed, under r.mu, when the limit passed.
	gaveUp chan struct{}
}

// GivenUp returns a channel that is closed when the stage's limit has
// passed. A stage that waits on a channel the stages after it read too must
// also wait on this one: its abandoned goroutine would otherwise take the
// next stage's message, and one hang would fail every stage after it.
func (s *Stage) GivenUp() <-chan struct{} { return s.gaveUp }

// New returns a Runner whose lines start with tag (for example
// "[xfertest] ") and are handed to write, one call per line, newline
// included.
func New(tag string, write func(string)) *Runner {
	return &Runner{tag: tag, write: write, after: time.After}
}

// Say prints one line outside of any stage: the start line, the summary.
func (r *Runner) Say(line string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.write(r.tag + line + "\n")
}

// Say prints one line of the stage, unless the stage was given up.
func (s *Stage) Say(line string) {
	s.r.mu.Lock()
	defer s.r.mu.Unlock()
	select {
	case <-s.gaveUp:
		return
	default:
	}
	s.r.write(s.r.tag + line + "\n")
}

// Run runs fn as the stage called name and returns its result. If fn has not
// returned when limit has passed, Run prints the FAIL line described in the
// package comment and returns false; fn is left running and its Stage prints
// nothing more.
func (r *Runner) Run(name string, limit time.Duration, fn func(*Stage) bool) bool {
	s := &Stage{r: r, gaveUp: make(chan struct{})}
	done := make(chan bool, 1) // buffered: an abandoned fn must be able to return
	go func() { done <- fn(s) }()
	timeout := r.after(limit)
	select {
	case ok := <-done:
		return ok
	case <-timeout:
		r.mu.Lock()
		defer r.mu.Unlock()
		// Both may be ready, and select then picks at random. A stage that
		// finished keeps its result, however late Run gets to see it.
		select {
		case ok := <-done:
			return ok
		default:
		}
		close(s.gaveUp)
		r.write(r.tag + "FAIL " + name + " timed out after " +
			strconv.FormatInt(int64(limit/time.Second), 10) + " s\n")
		return false
	}
}
