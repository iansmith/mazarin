// forkexectest is the MAZ-114 boot-time acceptance smoke for the fork/exec
// core (the MAZ-62 umbrella DoD): a program running inside mazzy fork+exec's a
// trivial child binary and recovers its exit status via wait4, end to end
// through every layer (vfork-style clone in the kernel -> the child's dup3,
// close and chdir applied to its pending FD table -> execve -> kernel
// clone_exec -> kernel child-exit notification -> shepherd wait4 park/unpark).
//
// It is a FULL ELF (the net.elf / fs.elf shape), NOT a .maz plugin: os/exec
// needs the Go runtime's init to have run (os.Stdout/Stderr, the pidfd probe,
// the fork lock), which a .maz's MazarinMain entry skips. The child it spawns
// is /forkexecchild.elf (also a full ELF).
//
// PASS/FAIL lines go to the UART (fd 1) tagged [forkexectest], ending with one
// `[forkexectest] PASS all checks done` or `[forkexectest] FAIL checks failed`
// line. `go tool boot-grade` reads the serial log: it requires the PASS lines
// listed in config/boot-markers.<arch>.txt and fails the boot on any FAIL line
// (the run-arm64 and run-x86_64 tasks call it). Stages 1 to 4 map to
// the four DoD items:
//
//	Stage 1 (DoD 1): single child exits 42; wait4 recovers pid + status 42.
//	Stage 2 (DoD 2): in-child intent — redirected stdout + changed cwd visible
//	                 in the child.
//	Stage 3 (DoD 3): concurrent children — N at once, each reaped exactly once.
//	Stage 4 (DoD 4): clean failure — wait4 with no child returns ECHILD, no hang.
//	Stage 5 (MAZ-228): children that exit inside a signal handler, one after
//	                 the other; each must still receive its signal.
//	Stage 6 (MAZ-231): children that give the kernel a signal frame, handler or
//	                 signal stack it cannot use. The kernel must kill each of
//	                 them, and nothing else.
//	Stage 7: programs of GNU coreutils from /bin, which are C programs with
//	                 musl's library: what they print, and the files they make
//	                 in /tmp. Skipped when the image has no /bin.
//
// Every step that waits for a child (Start, Wait, Output, wait4) runs under a
// time limit (maz/internal/teststage). A child exit that is never reported
// ends in `FAIL <stage> timed out`, and the stages after it still run. A clone
// that never returns does not: os/exec clones with a raw system call, which
// keeps this program's only Go processor, so no timer fires. The log then
// stops at the line before the clone and the PASS lines are missing.
package main

import (
	"crypto/sha256"
	"fmt"
	"os"
	"os/exec"
	"strings"
	"syscall"
	"time"

	"mazzy/maz/internal/teststage"
)

const (
	tag = "[forkexectest] "
	// childPath is the absolute path of the child ELF on the mazzy filesystem;
	// the linux shepherd's execve resolves and loads it via h.fs.ReadFile.
	childPath = "/forkexecchild.elf"
	// singleExit is the known exit status the single-child stage asserts.
	singleExit = 42
	// concurrentN is the number of simultaneous children stage 3 launches —
	// the `go build -p N` shape (DoD item 3).
	concurrentN = 8

	// quitChildren is how many children stage 5 runs, one after the other.
	// The first leaves the slot behind, so at least two are needed; the
	// kernel without the fix failed at the second. One child takes 15 to 20 s
	// under software emulation, so there are not many more.
	quitChildren = 3
	// quitExit is the status the Go runtime exits with on SIGQUIT.
	quitExit = 2

	// killedExit is the status of a child that the kernel killed with SIGSEGV.
	killedExit = 128 + 11

	// childLimit is the limit of one step that starts a child or waits for
	// one. Measured under software emulation (TCG, five boots at once, with
	// xfertest's stages running beside it): 4 to 10 s to start one child and
	// see it exit on ARM64. A hang prints its FAIL line only after this
	// long; a boot that is stopped earlier shows it as a missing marker.
	childLimit = 120 * time.Second
	// noChildLimit is the limit of the wait4 that must return ECHILD at
	// once. Measured: under 1 s.
	noChildLimit = 60 * time.Second
)

var stages = teststage.New(tag, func(line string) { os.Stdout.WriteString(line) })

func main() {
	stages.Say("start")

	canStart := stages.Run("single child", childLimit, stageSingleChild)
	ok := canStart
	ok = stages.Run("in-child intent", childLimit, stageInChildIntent) && ok
	ok = stageConcurrent() && ok
	ok = stages.Run("clean failure", noChildLimit, stageCleanFailure) && ok
	if canStart {
		ok = stageExitInHandler() && ok
		ok = stageSignalKills() && ok
		ok = stageCoreutils() && ok
	} else {
		stages.Say("SKIP exit in handler: no child can be started")
		stages.Say("SKIP signal kills: no child can be started")
		stages.Say("SKIP coreutils: no child can be started")
	}

	if ok {
		stages.Say("PASS all checks done")
	} else {
		stages.Say("FAIL checks failed; staying alive")
	}
	// Stay alive: a test shepherd that exits while the kernel is mid-cleanup of
	// its reaped children risks yanking shared mappings (cf. xfertest's
	// keep-alive rationale). boot-grade has its PASS/FAIL lines by now.
	// A bare select{} would trip the runtime's "all goroutines asleep" deadlock
	// detector when no other goroutine is left, so sleep in a loop instead.
	for {
		time.Sleep(time.Hour)
	}
}

// wireStdio gives a child explicit stdin/stdout/stderr so os/exec never opens
// os.DevNull ("/dev/null") for a nil stream — there is no /dev/null on the
// mazzy filesystem. The child inherits the parent's real FDs (the os/exec
// child still dup3's them into 0/1/2 between clone and execve, exercising the
// FD-plumbing path). Callers that need to CAPTURE stdout (the intent stage)
// leave c.Stdout nil and let cmd.Output() install its capture pipe.
func wireStdio(c *exec.Cmd) {
	c.Stdin = os.Stdin
	c.Stdout = os.Stdout
	c.Stderr = os.Stderr
}

// stageSingleChild is DoD item 1, the literal MAZ-62 acceptance: fork+exec a
// child that exits 42 and recover that status via wait4. cmd.Run() does the
// clone+execve and Process.Wait()'s PID-path wait4 under the hood.
func stageSingleChild(st *teststage.Stage) bool {
	st.Say("stageSingleChild: calling Start")
	cmd := exec.Command(childPath, fmt.Sprintf("%d", singleExit))
	wireStdio(cmd)
	if err := cmd.Start(); err != nil {
		st.Say(fmt.Sprintf("FAIL single child: Start err=%v", err))
		return false
	}
	st.Say(fmt.Sprintf("stageSingleChild: Start ok pid=%d, calling Wait", cmd.Process.Pid))
	err := cmd.Wait()
	st.Say(fmt.Sprintf("stageSingleChild: Wait returned err=%v", err))
	code, pid, ok := exitInfo(cmd, err)
	if !ok {
		st.Say(fmt.Sprintf("FAIL single child: unexpected err=%v", err))
		return false
	}
	if code != singleExit {
		st.Say(fmt.Sprintf("FAIL single child pid=%d status=%d want=%d", pid, code, singleExit))
		return false
	}
	st.Say(fmt.Sprintf("PASS single child pid=%d status=%d", pid, code))
	return true
}

// stageInChildIntent is DoD item 2: the parent redirects the child's stdout to
// a pipe and changes its working directory; the child prints its cwd, and the
// parent reads it back. Both the redirected FD (the dup3 the os/exec child does
// between clone and execve) and the chdir must have taken effect. The child
// must also exit 0: it exits 67 when its exit-code argument does not parse,
// and it prints the cwd before that, so the cwd check alone would pass a
// corrupted argv or a wrong wait status.
func stageInChildIntent(st *teststage.Stage) bool {
	st.Say("in-child intent: starting child")
	const wantDir = "/data" // a directory that exists on the mazzy disk image
	cmd := exec.Command(childPath, "--intent", "0")
	cmd.Dir = wantDir
	// Wire stdin + stderr explicitly (no /dev/null); leave Stdout nil so
	// cmd.Output() installs its capture pipe — that pipe FD is what the child
	// dup3's onto fd 1 between clone and execve, the redirect we assert.
	cmd.Stdin = os.Stdin
	cmd.Stderr = os.Stderr
	out, err := cmd.Output()
	code, _, ok := exitInfo(cmd, err)
	if !ok {
		st.Say(fmt.Sprintf("FAIL in-child intent: unexpected err=%v", err))
		return false
	}
	if code != 0 {
		st.Say(fmt.Sprintf("FAIL in-child intent: child exit status=%d want=0", code))
		return false
	}
	got := strings.TrimSpace(string(out))
	const prefix = "child cwd="
	if !strings.HasPrefix(got, prefix) {
		st.Say(fmt.Sprintf("FAIL in-child intent: stdout=%q (pipe redirect not honored)", got))
		return false
	}
	childCwd := strings.TrimPrefix(got, prefix)
	if childCwd != wantDir {
		st.Say(fmt.Sprintf("FAIL in-child intent: cwd=%q want=%q", childCwd, wantDir))
		return false
	}
	st.Say(fmt.Sprintf("PASS in-child intent: cwd=%s fd=redirected", childCwd))
	return true
}

// stageConcurrent is DoD item 3: launch concurrentN children at once and assert
// every distinct PID is reaped exactly once (no child lost, none double-reaped).
//
// Each Start and each Wait is a step with its own limit, not the stage as a
// whole: the stage takes eight times as long as one child, and a limit on
// the whole would have to be that much longer before it reported a hang.
func stageConcurrent() bool {
	cmds := make([]*exec.Cmd, concurrentN)
	for i := range cmds {
		// Each child exits with a distinct status (i) so a misattributed reap
		// would show up as a wrong status, not just a wrong count.
		cmds[i] = exec.Command(childPath, fmt.Sprintf("%d", i))
		wireStdio(cmds[i])
		if !stages.Run(fmt.Sprintf("concurrent: start of child %d", i), childLimit, func(st *teststage.Stage) bool {
			st.Say(fmt.Sprintf("concurrent: starting child %d", i))
			if err := cmds[i].Start(); err != nil {
				st.Say(fmt.Sprintf("FAIL concurrent: child %d Start: %v", i, err))
				return false
			}
			return true
		}) {
			return false
		}
	}
	seen := map[int]bool{}
	for i, cmd := range cmds {
		if !stages.Run(fmt.Sprintf("concurrent: wait for child %d", i), childLimit, func(st *teststage.Stage) bool {
			err := cmd.Wait()
			code, pid, ok := exitInfo(cmd, err)
			if !ok {
				st.Say(fmt.Sprintf("FAIL concurrent: child %d wait err=%v", i, err))
				return false
			}
			if seen[pid] {
				st.Say(fmt.Sprintf("FAIL concurrent: pid %d reaped twice", pid))
				return false
			}
			seen[pid] = true
			if code != i {
				st.Say(fmt.Sprintf("FAIL concurrent: pid %d status=%d want=%d (misattributed reap)", pid, code, i))
				return false
			}
			return true
		}) {
			return false
		}
	}
	if len(seen) != concurrentN {
		stages.Say(fmt.Sprintf("FAIL concurrent: reaped %d/%d distinct", len(seen), concurrentN))
		return false
	}
	stages.Say(fmt.Sprintf("PASS concurrent: reaped %d/%d distinct", len(seen), concurrentN))
	return true
}

// stageCleanFailure is DoD item 4: wait4 with no matching child must return a
// clean ECHILD, not hang or lie. We call wait4(-1) directly (no live child)
// rather than going through os/exec, because os/exec only ever wait4's a child
// it actually spawned. A raw wait4 with no children is the clone-without-a-
// matching-execve / no-child shape the DoD names.
//
// It needs every child of the earlier stages to have been reaped. When one of
// those failed and left a child behind, this stage fails too, or times out.
func stageCleanFailure(st *teststage.Stage) bool {
	var ws syscall.WaitStatus
	wpid, err := syscall.Wait4(-1, &ws, 0, nil)
	if err == syscall.ECHILD {
		st.Say("PASS clean failure: ECHILD")
		return true
	}
	st.Say(fmt.Sprintf("FAIL clean failure: wait4(-1) wpid=%d err=%v (want ECHILD; expected to fail when an earlier stage left a child behind)", wpid, err))
	return false
}

// stageExitInHandler runs children that die inside a signal handler (MAZ-228).
// The kernel keeps "this thread is in a signal handler" in the thread's slot,
// and delivers no signal while it is set. A dead child's slots are the first
// free ones, so the next child gets them. If the kernel hands a slot on with
// the old state, that child never sees its signal and exits 68.
func stageExitInHandler() bool {
	for i := 0; i < quitChildren; i++ {
		if !stages.Run(fmt.Sprintf("exit in handler: child %d", i), childLimit, func(st *teststage.Stage) bool {
			cmd := exec.Command(childPath, "--quit")
			wireStdio(cmd)
			// The runtime prints a stack trace on SIGQUIT; keep it short.
			cmd.Env = append(os.Environ(), "GOTRACEBACK=none")
			err := cmd.Run()
			code, pid, ok := exitInfo(cmd, err)
			if !ok {
				st.Say(fmt.Sprintf("FAIL exit in handler: child %d err=%v", i, err))
				return false
			}
			if code != quitExit {
				st.Say(fmt.Sprintf("FAIL exit in handler: child %d pid=%d status=%d want=%d (68: its signal never came)", i, pid, code, quitExit))
				return false
			}
			return true
		}) {
			return false
		}
	}
	stages.Say(fmt.Sprintf("PASS exit in handler: %d children", quitChildren))
	return true
}

// signalKillCases are forkexecchild's --signal cases.
// "no-fp-record" is for ARM64; take it out for x86_64 when a child can start there.
var signalKillCases = [...]string{"bad-pc", "no-frame", "bad-handler", "no-fp-record", "lost-stack-fault", "lost-stack-tgkill"}

// stageSignalKills starts one child for each case and expects the kernel to kill
// it. The children run at the same time, because starting one takes long. The
// limit is per child, as in stageConcurrent.
func stageSignalKills() bool {
	var cmds [len(signalKillCases)]*exec.Cmd
	ok := true
	for i, name := range signalKillCases {
		if !stages.Run("signal kills: start of "+name, childLimit, func(st *teststage.Stage) bool {
			cmd := exec.Command(childPath, "--signal", name)
			wireStdio(cmd)
			if err := cmd.Start(); err != nil {
				st.Say(fmt.Sprintf("FAIL signal kills: %s: %v", name, err))
				return false
			}
			cmds[i] = cmd
			return true
		}) {
			ok = false
		}
	}
	for i, name := range signalKillCases {
		if cmds[i] == nil {
			continue
		}
		if !stages.Run("signal kills: "+name, childLimit, func(st *teststage.Stage) bool {
			err := cmds[i].Wait()
			code, _, exited := exitInfo(cmds[i], err)
			if !exited || code != killedExit {
				st.Say(fmt.Sprintf("FAIL signal kills: %s: status=%d want=%d (72: it went on) err=%v", name, code, killedExit, err))
				return false
			}
			return true
		}) {
			ok = false
		}
	}
	if ok {
		stages.Say(fmt.Sprintf("PASS signal kills: %d children", len(signalKillCases)))
	}
	return ok
}

// stageCoreutils runs programs of /bin one after the other: that they start,
// get memory from malloc and a stack, read the disk, and write to a pipe and to /tmp. The
// results are compared with what Go finds.
func stageCoreutils() bool {
	const file, dir = "/startup.toml", "/tmp/coreutils"
	if _, err := os.Stat("/bin/ls"); err != nil {
		stages.Say("SKIP coreutils: the image has no /bin (tools/coreutils/build.sh makes it)")
		return true
	}
	text, err := os.ReadFile(file)
	if err != nil {
		stages.Say(fmt.Sprintf("FAIL coreutils: %v", err))
		return false
	}
	lines := strings.Count(string(text), "\n")
	copied := dir + "/copy"
	cases := []struct {
		args string
		want string
		code int
	}{
		{"echo hello", "hello\n", 0},
		{"false", "", 1},
		{"cat " + file, string(text), 0},
		{"ls /data", "mail\n", 0},
		{"wc -l " + file, fmt.Sprintf("%d %s\n", lines, file), 0},
		{"seq 3", "1\n2\n3\n", 0},
		{"sha256sum " + file, fmt.Sprintf("%x  %s\n", sha256.Sum256(text), file), 0},
		{"mkdir " + dir, "", 0},
		{"cp " + file + " " + copied, "", 0},
		{"cat " + copied, string(text), 0},
		{"stat -c %s " + copied, fmt.Sprintf("%d\n", len(text)), 0},
		{"dd status=none if=" + file + " of=" + copied, "", 0},
		{"du -b " + copied, fmt.Sprintf("%d\t%s\n", len(text), copied), 0},
		{"chmod -R 700 " + dir, "", 0},
		{"mkdir -p " + dir + "/sub/sub", "", 0},
		{"ls -R " + dir, fmt.Sprintf("%[1]s:\ncopy\nsub\n\n%[1]s/sub:\nsub\n\n%[1]s/sub/sub:\n", dir), 0},
		{"rm -r " + dir, "", 0},
		{"ls " + dir, "", 2},
	}
	ok := true
	for _, c := range cases {
		ok = stages.Run("coreutils: "+c.args, childLimit, func(st *teststage.Stage) bool {
			args := strings.Fields(c.args)
			cmd := exec.Command("/bin/"+args[0], args[1:]...)
			cmd.Stdin = os.Stdin
			cmd.Stderr = os.Stderr
			out, err := cmd.Output()
			code, _, ok := exitInfo(cmd, err)
			if !ok || code != c.code || string(out) != c.want {
				st.Say(fmt.Sprintf("FAIL coreutils: %s: status=%d want=%d err=%v, %d bytes of output, want %d: %.80q", c.args, code, c.code, err, len(out), len(c.want), out))
				return false
			}
			return true
		}) && ok
	}
	if ok {
		stages.Say(fmt.Sprintf("PASS coreutils: %d programs", len(cases)))
	}
	return ok
}

// exitInfo extracts (exitCode, pid, ok) from a finished exec.Cmd. ok is false
// only when the command did not run-and-exit cleanly (a non-ExitError failure
// such as a failed clone/execve). A non-zero EXIT status is a normal exit and
// yields ok=true with that code — the caller decides whether the code is the
// one it wanted.
func exitInfo(cmd *exec.Cmd, err error) (code, pid int, ok bool) {
	if cmd.ProcessState == nil {
		return 0, 0, false
	}
	pid = cmd.ProcessState.Pid()
	if err == nil {
		return 0, pid, true
	}
	// cmd.Run()/cmd.Wait() return *exec.ExitError directly (unwrapped) for a
	// child that ran and exited non-zero; anything else (a failed clone/execve)
	// is a real launch failure.
	if ee, isExit := err.(*exec.ExitError); isExit {
		return ee.ProcessState.ExitCode(), pid, true
	}
	return 0, pid, false
}
