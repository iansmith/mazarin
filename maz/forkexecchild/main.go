// forkexecchild is the trivial child binary for the MAZ-114 fork+exec+wait4
// acceptance smoke. It is fork+exec'd by /forkexectest.elf (the parent) and
// exercised in six scenarios, and by xfertest; its only job is to behave like a real Linux
// child so the parent can observe the round trip via wait4.
//
// Built as a FULL ELF (the net.elf / fs.elf shape), NOT a .maz plugin: the
// kernel's clone_exec loadELF jumps to the ELF entry point and boots the Go
// runtime, which runs THIS main() to completion — a .maz's MazarinMain entry
// is never reached on that path (a .maz needs the shepherd.elf host to call
// it). A self-contained ELF whose main() runs and os.Exit()s is exactly what
// a fork/exec'd Linux child is.
//
// Behavior is selected by argv:
//
//	forkexecchild <exitcode>
//	    exit immediately with the given status (single-child + concurrent
//	    stages; argv[0] is the program, argv[1] is the status).
//	forkexecchild --intent <exitcode>
//	    first print one line to stdout (fd 1): "child cwd=<getcwd>"; then exit
//	    with <exitcode>. The parent redirected fd 1 to a pipe and changed the
//	    child's cwd between clone and execve, so the printed cwd + the fact the
//	    parent reads it back over the pipe proves the in-child intent took
//	    effect (DoD item 2).
//	forkexecchild --quit
//	    send itself SIGQUIT until the Go runtime's handler has ended the
//	    process: the handler calls exit(2) and never returns, so the thread
//	    dies inside a signal handler (MAZ-228). Exit 68 when the handler has
//	    not run after quitLimit.
//	forkexecchild --write-exit <path> <text>
//	    write text to a new file and exit 0 without closing it. For
//	    xfertest's [filetest] stage (MAZ-260), as is the next one.
//	forkexecchild --wait-size <path>
//	    wait for a byte on stdin, then exit with the size stat reports.
//
//	forkexecchild --signal <case>
//	    do something for which the kernel must kill the process with SIGSEGV
//	    (MAZ-231, see signal.go). Exit 72 when it did not.
//
// argv parsing is deliberately hand-rolled (no flag package) to keep the child
// minimal and its syscall surface tiny — every syscall it makes is one the
// linux shepherd must service while a fork/exec is in flight.
package main

import (
	"os"
	"strconv"
	"syscall"
	"time"
)

// quitLimit is how long --quit waits for its signal. The kernel delivers one
// only at some of its thread switches, which can take seconds on a busy
// machine, so the signal is sent over and over with a short sleep between.
const quitLimit = 60 * time.Second

func main() {
	args := os.Args
	// Defensive: a child with no args is a launch bug; exit non-zero so the
	// parent's wait4 sees a distinct, non-42 status rather than a hang.
	if len(args) < 2 {
		os.Exit(64)
	}

	if args[1] == "--intent" {
		// In-child intent stage: prove the redirected stdout + changed cwd.
		// getcwd reflects the chdir the parent buffered between clone and
		// execve; writing to fd 1 reaches the parent's pipe (the dup3'd FD).
		cwd, err := os.Getwd()
		if err != nil {
			os.Exit(65)
		}
		os.Stdout.WriteString("child cwd=" + cwd + "\n")
		code := 0
		if len(args) >= 3 {
			// Surface a malformed exit code as a distinct non-zero status rather
			// than silently exiting 0 — a silent 0 would mask a launch-arg
			// regression in the parent's intent stage.
			parsed, err := strconv.Atoi(args[2])
			if err != nil {
				os.Exit(67)
			}
			code = parsed
		}
		os.Exit(code)
	}

	if args[1] == "--write-exit" && len(args) == 4 {
		f, err := os.Create(args[2])
		if err != nil {
			os.Exit(68)
		}
		if _, err := f.WriteString(args[3]); err != nil {
			os.Exit(69)
		}
		os.Exit(0)
	}
	if args[1] == "--wait-size" && len(args) == 3 {
		if _, err := os.Stdin.Read(make([]byte, 1)); err != nil {
			os.Exit(70)
		}
		fi, err := os.Stat(args[2])
		if err != nil {
			os.Exit(71)
		}
		os.Exit(int(fi.Size()))
	}
	if args[1] == "--signal" && len(args) == 3 {
		os.Exit(runSignalCase(args[2]))
	}
	if args[1] == "--quit" {
		for start := time.Now(); time.Since(start) < quitLimit; time.Sleep(time.Millisecond) {
			if err := syscall.Kill(syscall.Getpid(), syscall.SIGQUIT); err != nil {
				os.Exit(69)
			}
		}
		os.Exit(68)
	}

	// Default stage: exit with the requested status.
	code, err := strconv.Atoi(args[1])
	if err != nil {
		os.Exit(66)
	}
	os.Exit(code)
}
