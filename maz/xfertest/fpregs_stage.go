package main

import (
	"runtime"
	"sync/atomic"
	"syscall"
	"time"

	"mazzy/maz/xfertest/fpregs"
	"mazzy/mazarin/mem"
	"mazzy/mazarin/sys"
)

// MAZ-226 stage: the kernel must give a thread back its floating-point and
// SIMD registers after a timer preemption, a page fault, a system call and a
// signal. Each case holds known values in every register in assembly
// (package fpregs) on several threads at once, each thread with its own
// values, so a register that leaks from one thread to another, or from the
// kernel, shows as a mismatch.
const (
	fpTag = "[fpregs] "

	// fpWorkers threads hold registers at the same time in every case.
	fpWorkers = 4
	// fpSpinFor is how long each worker spins in the preempt and signal
	// cases. The machine has one CPU, so the workers only make progress by
	// being preempted in turn: 300 ms is tens of timer quanta each.
	fpSpinFor = 300 * time.Millisecond
	// One Hold call in the spin cases: fpSpinSteps checks, fpSpinTurns loop
	// turns between two checks. A call lasts a few milliseconds, which is
	// how long the garbage collector can be kept waiting for this thread.
	fpSpinSteps = 200
	fpSpinTurns = 5000
	// fpFaultPages fresh pages are touched by each worker in the fault case.
	fpFaultPages = 256
	// System calls each worker makes in the syscall case.
	fpGetpidCalls = 2000
	fpYieldCalls  = 500
	// fpDeadline bounds the whole stage. The cases take about a second.
	fpDeadline = 30 * time.Second
)

// fpResult is one worker's report: "" for no mismatch, plus what it counted.
type fpResult struct {
	fail  string
	calls uint64
	gaps  uint64
}

// testFPRegs runs the four cases and prints one line per case.
func testFPRegs() bool {
	done := make(chan bool, 1)
	go func() { done <- runFPRegs() }()
	select {
	case ok := <-done:
		return ok
	case <-time.After(fpDeadline):
		sys.UartWriteString(fpTag + "FAIL deadline: stage did not finish in " +
			sys.Itoa(int64(fpDeadline/time.Second)) + " s\n")
		return false
	}
}

func runFPRegs() bool {
	ok := fpCasePreempt()
	ok = fpCaseFault() && ok
	ok = fpCaseSyscall() && ok
	ok = fpCaseSignal() && ok
	if ok {
		sys.UartWriteString(fpTag + "PASS all cases\n")
	}
	return ok
}

// fpRun starts fpWorkers locked threads, each running body with its own
// register pattern, and returns their results. It prints a FAIL line for each
// worker that saw a mismatch.
func fpRun(name string, seedBase uint64, body func(worker int, want *fpregs.Regs) fpResult) (total fpResult, ok bool) {
	results := make(chan fpResult, fpWorkers)
	for w := 0; w < fpWorkers; w++ {
		go func(w int) {
			runtime.LockOSThread()
			defer runtime.UnlockOSThread()
			want := fpregs.Pattern(seedBase + uint64(w))
			r := body(w, &want)
			if r.fail != "" {
				r.fail = "worker " + sys.Itoa(int64(w)) + " " + r.fail
			}
			results <- r
		}(w)
	}
	ok = true
	for w := 0; w < fpWorkers; w++ {
		r := <-results
		total.calls += r.calls
		total.gaps += r.gaps
		if r.fail != "" {
			sys.UartWriteString(fpTag + "FAIL " + name + ": " + r.fail + "\n")
			ok = false
		}
	}
	return total, ok
}

// fpDescribe turns a failed Hold into the text after the worker number.
func fpDescribe(what string, want *fpregs.Regs, r *fpregs.Result) string {
	return what + " step " + sys.Itoa(int64(r.BadStep)) + ": " + fpregs.Diff(want, &r.Got)
}

// fpSpin holds the registers in the spin loop until d has passed.
func fpSpin(want *fpregs.Regs, d time.Duration) fpResult {
	var res fpResult
	start := time.Now()
	for time.Since(start) < d {
		r := fpregs.Hold(want, fpregs.Spin, fpSpinSteps, fpSpinTurns)
		res.calls++
		res.gaps += uint64(r.Gaps)
		if r.BadStep != 0 {
			res.fail = fpDescribe("spin", want, &r)
			break
		}
	}
	return res
}

// fpSink keeps the plain-Go worker's results alive.
var fpSink [][]float64

// fpCasePreempt: every worker spins with its registers loaded while one more
// goroutine does ordinary Go work (allocation, copying, float arithmetic).
// That work uses the same registers in Go code and keeps the collector busy,
// and the collector signals the spinning threads (SIGURG) to stop them.
func fpCasePreempt() bool {
	var stop atomic.Bool
	goDone := make(chan uint64, 1)
	go func() {
		var rounds uint64
		for !stop.Load() {
			s := make([]float64, 4096)
			for i := range s {
				s[i] = float64(i) * 1.0000001
			}
			t := make([]float64, len(s))
			copy(t, s)
			fpSink = append(fpSink[:0], t)
			rounds++
		}
		goDone <- rounds
	}()
	total, ok := fpRun("preempt", 0x10, func(_ int, want *fpregs.Regs) fpResult {
		return fpSpin(want, fpSpinFor)
	})
	stop.Store(true)
	rounds := <-goDone
	if !ok {
		return false
	}
	if total.gaps == 0 {
		sys.UartWriteString(fpTag + "FAIL preempt: no interruption seen in " +
			sys.Itoa(int64(total.calls)) + " calls, so nothing was tested\n")
		return false
	}
	sys.UartWriteString(fpTag + "PASS preempt workers=" + sys.Itoa(fpWorkers) +
		" calls=" + sys.Itoa(int64(total.calls)) +
		" interruptions=" + sys.Itoa(int64(total.gaps)) +
		" goRounds=" + sys.Itoa(int64(rounds)) + "\n")
	return true
}

// fpCaseFault: every worker maps fresh memory and stores to each page with
// its registers loaded; each first store is a page fault. A second pass over
// the same pages faults on none, and both times are printed so the log shows
// the first pass really did fault.
func fpCaseFault() bool {
	const size = fpFaultPages * 4096
	var firstNs, againNs atomic.Int64
	_, ok := fpRun("fault", 0x20, func(_ int, want *fpregs.Regs) fpResult {
		base, err := mem.Mmap(0, size, syscall.PROT_READ|syscall.PROT_WRITE,
			syscall.MAP_PRIVATE|0x20 /* MAP_ANONYMOUS */)
		if err != nil {
			return fpResult{fail: "mmap: " + err.Error()}
		}
		defer mem.Munmap(base, size)
		t0 := time.Now()
		r := fpregs.Hold(want, fpregs.Fault, fpFaultPages, base)
		t1 := time.Now()
		if r.BadStep != 0 {
			return fpResult{fail: fpDescribe("first touch", want, &r)}
		}
		r = fpregs.Hold(want, fpregs.Fault, fpFaultPages, base)
		t2 := time.Now()
		if r.BadStep != 0 {
			return fpResult{fail: fpDescribe("second touch", want, &r)}
		}
		firstNs.Add(int64(t1.Sub(t0)))
		againNs.Add(int64(t2.Sub(t1)))
		return fpResult{}
	})
	if !ok {
		return false
	}
	sys.UartWriteString(fpTag + "PASS fault workers=" + sys.Itoa(fpWorkers) +
		" pages=" + sys.Itoa(fpFaultPages) +
		" firstTouchUs=" + sys.Itoa(firstNs.Load()/1000) +
		" secondTouchUs=" + sys.Itoa(againNs.Load()/1000) + "\n")
	return true
}

// fpCaseSyscall: every worker makes system calls from the assembly with its
// registers loaded. getpid returns at once; sched_yield switches to another
// thread, which here is another worker with other values in the registers.
func fpCaseSyscall() bool {
	_, ok := fpRun("syscall", 0x30, func(_ int, want *fpregs.Regs) fpResult {
		r := fpregs.Hold(want, fpregs.Syscall, fpGetpidCalls, syscall.SYS_GETPID)
		if r.BadStep != 0 {
			return fpResult{fail: fpDescribe("getpid", want, &r)}
		}
		r = fpregs.Hold(want, fpregs.Syscall, fpYieldCalls, syscall.SYS_SCHED_YIELD)
		if r.BadStep != 0 {
			return fpResult{fail: fpDescribe("sched_yield", want, &r)}
		}
		return fpResult{}
	})
	if !ok {
		return false
	}
	sys.UartWriteString(fpTag + "PASS syscall workers=" + sys.Itoa(fpWorkers) +
		" getpid=" + sys.Itoa(fpGetpidCalls) + " sched_yield=" + sys.Itoa(fpYieldCalls) + "\n")
	return true
}

// fpCaseSignal: every worker spins with its registers loaded while another
// thread sends it a signal whose handler overwrites every one of those
// registers. After the handler returns the worker must see its own values.
// The handler counts its runs; no run means nothing was tested.
func fpCaseSignal() bool {
	if !fpregs.SignalCase {
		sys.UartWriteString(fpTag + "SKIP signal: no handler for this architecture\n")
		return true
	}
	restore, err := fpregs.InstallClobberHandler()
	if err != nil {
		sys.UartWriteString(fpTag + "FAIL signal: rt_sigaction: " + err.Error() + "\n")
		return false
	}
	defer restore()

	pid, _, _ := syscall.RawSyscall(syscall.SYS_GETPID, 0, 0, 0)
	var tids [fpWorkers]atomic.Uintptr
	var stop atomic.Bool
	sent := make(chan uint64, 1)
	go func() {
		runtime.LockOSThread()
		defer runtime.UnlockOSThread()
		var n uint64
		for !stop.Load() {
			for w := range tids {
				if tid := tids[w].Load(); tid != 0 {
					if r, _, e := syscall.RawSyscall(syscall.SYS_TGKILL, pid, tid,
						uintptr(fpregs.TestSignal)); e == 0 && int64(r) == 0 {
						n++
					}
				}
			}
			time.Sleep(time.Millisecond)
		}
		sent <- n
	}()

	before := fpregs.SignalsHandled()
	_, ok := fpRun("signal", 0x40, func(w int, want *fpregs.Regs) fpResult {
		tid, _, _ := syscall.RawSyscall(syscall.SYS_GETTID, 0, 0, 0)
		tids[w].Store(tid)
		r := fpSpin(want, fpSpinFor)
		// No more signals for this thread: it goes back to running Go code.
		tids[w].Store(0)
		return r
	})
	stop.Store(true)
	nSent := <-sent
	// A signal sent just before its worker finished may still be pending;
	// let it be delivered while the handler is still installed.
	time.Sleep(20 * time.Millisecond)
	handled := fpregs.SignalsHandled() - before
	if !ok {
		return false
	}
	if handled == 0 {
		sys.UartWriteString(fpTag + "FAIL signal: handler never ran (sent=" +
			sys.Itoa(int64(nSent)) + "), so nothing was tested\n")
		return false
	}
	sys.UartWriteString(fpTag + "PASS signal workers=" + sys.Itoa(fpWorkers) +
		" sent=" + sys.Itoa(int64(nSent)) + " handled=" + sys.Itoa(int64(handled)) + "\n")
	return true
}
