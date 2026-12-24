// Package teststage runs the stages of a boot test program under a time
// limit.
package teststage

import "time"

// Runner prints the lines of one test program.
type Runner struct {
	tag   string
	write func(string)
	after func(time.Duration) <-chan time.Time
}

// Stage is what a running stage prints through.
type Stage struct {
	r *Runner
}

// New returns a Runner that starts each line with tag and hands it to write.
func New(tag string, write func(string)) *Runner {
	return &Runner{tag: tag, write: write, after: time.After}
}

// Say prints one line.
func (r *Runner) Say(line string) { r.write(r.tag + line + "\n") }

// Say prints one line of the stage.
func (s *Stage) Say(line string) { s.r.Say(line) }

// Run runs fn. It has no limit yet.
func (r *Runner) Run(name string, limit time.Duration, fn func(*Stage) bool) bool {
	return fn(&Stage{r: r})
}
