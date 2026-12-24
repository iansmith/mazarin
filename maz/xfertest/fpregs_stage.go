package main

import (
	"runtime"
	"sync/atomic"
	"syscall"
	"time"
	"unsafe"

	"mazzy/maz/xfertest/fpregs"
	"mazzy/mazarin/mem"
	"mazzy/mazarin/sys"
)

// MAZ-226 stage: the kernel must give a thread back its floating-point and
// SIMD registers after a timer preemption, a page fault, a system call and a
// signal. Each case holds known values in every register in assembly
// (package fpregs) on several threads, each thread with its own values, so a
// register that leaks from another thread, or from the kernel, shows as a
// mismatch.
//
// Two limits, both because the probe is assembly the Go scheduler cannot see
// into, and this process has one Go processor (the machine has one CPU):
//
//   - The workers take turns. While one is in the probe the others are parked
//     inside the Go runtime, so what a worker is switched against is the
//     kernel, the other processes' threads and this process's runtime threads,
//     not another worker in the probe.
//   - A worker that never comes back from a system call made inside the probe
//     keeps the processor, and then the goroutine that enforces fpStallLimit
//     cannot run either: no FAIL line is printed and the boot is red by its
//     missing [fpregs] and [xfertest] markers. Seen once in a soak of 20
//     boots: the signal case, a nanosleep that did not return, in a boot
//     where the fti shepherd also never became ready.
const (
	fpTag = "[fpregs] "

	// fpWorkers threads, each with its own values, run every case.
	fpWorkers = 4
	// fpSpinFor is how long each worker spins in the preempt case: three
	// of the kernel's 100 ms quanta, shared with every other thread.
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
	// The signal case: fpSignalWorkers threads send themselves the signal and
	// sleep fpSignalSleepNs, fpSignalBatch times per Hold call, until the
	// handler has run fpSignalWant times in all or fpSignalFor has passed. If
	// it has not run at all by then they go on, up to fpSignalMax: see
	// fpCaseSignal for why a delivery can take seconds. In 50 boots of the
	// MAZ-279 kernel the handler ran 1 to 9 times in fpSignalFor, and 4 times
	// not once.
	fpSignalWorkers = 2
	fpSignalWant    = 4 * fpSignalWorkers
	fpSignalBatch   = 10
	fpSignalSleepNs = 200_000
	fpSignalFor     = 8 * time.Second
	fpSignalMax     = 60 * time.Second
	// fpStallLimit is how long the stage waits without any worker finishing a
	// probe call before it gives up. It is a limit on NO PROGRESS, not on the
	// whole stage, as in the [bwstress] stage: the syscall case gives up the
	// processor 2000 times, and each time every other ready thread of the
	// machine runs first, so its length is set by what else is starting. In
	// 13 emulated boots with the other programs still loading it took 5 to
	// 29 s, and a 30 s limit on the stage failed 7 of them, all of which went
	// on to pass every case. The longest single probe call is one worker's
	// 500 yields, about a quarter of that.
	fpStallLimit = 30 * time.Second
)

// fpProgress counts finished probe calls. testFPRegs watches it.
var fpProgress atomic.Int64

// fpHold is fpregs.Hold, counted as progress. Every case calls the probe
// through it.
func fpHold(want *fpregs.Regs, mode fpregs.Mode, n, arg uintptr) fpregs.Result {
	r := fpregs.Hold(want, mode, n, arg)
	fpProgress.Add(1)
	return r
}

// fpRaiseArgs holds each signal worker's RaiseArgs, so that they are heap
// objects (see fpCaseSignal).
var fpRaiseArgs [fpSignalWorkers]*fpregs.RaiseArgs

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

	last, lastMove := fpProgress.Load(), time.Now()
	tick := time.NewTicker(time.Second)
	defer tick.Stop()
	for {
		select {
		case ok := <-done:
			return ok
		case <-tick.C:
			if n := fpProgress.Load(); n != last {
				last, lastMove = n, time.Now()
				continue
			}
			if time.Since(lastMove) < fpStallLimit {
				continue
			}
			sys.UartWriteString(fpTag + "FAIL stall: no probe call finished in " +
				sys.Itoa(int64(fpStallLimit/time.Second)) + " s (" + sys.Itoa(last) + " finished before)\n")
			return false
		}
	}
}

func runFPRegs() bool {
	start := time.Now()
	ok := fpCasePreempt()
	ok = fpCaseFault() && ok
	ok = fpCaseSyscall() && ok
	ok = fpCaseSignal() && ok
	if ok {
		sys.UartWriteString(fpTag + "PASS all cases ms=" +
			sys.Itoa(int64(time.Since(start)/time.Millisecond)) + "\n")
	}
	return ok
}

// fpRun starts workers locked threads, each running body with its own
// register pattern, and returns their results. It prints a FAIL line for each
// worker that saw a mismatch.
func fpRun(name string, workers int, seedBase uint64, body func(worker int, want *fpregs.Regs) fpResult) (total fpResult, ok bool) {
	results := make(chan fpResult, workers)
	for w := 0; w < workers; w++ {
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
	for w := 0; w < workers; w++ {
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
		r := fpHold(want, fpregs.Spin, fpSpinSteps, fpSpinTurns)
		res.calls++
		res.gaps += uint64(r.Gaps)
		if r.BadStep != 0 {
			res.fail = fpDescribe("spin", want, &r)
			break
		}
	}
	return res
}

// fpCasePreempt: every worker spins with its registers loaded while one more
// goroutine does float arithmetic and copies in ordinary Go code, which uses
// the same registers on another thread.
//
// That goroutine allocates nothing and gives up the processor every round.
// An earlier version made two fresh 32 KB slices a round and relied on the Go
// scheduler to take the processor away from it. In 4 of 20 boots on a busy
// host it kept running long after the workers were done (up to 361228 rounds
// and 24 s against the usual 60000 and 0.3 s), and in 2 of those the process
// grew to 1.6 GB and the kernel ran out of pages.
func fpCasePreempt() bool {
	var stop atomic.Bool
	goDone := make(chan uint64, 1)
	go func() {
		var rounds uint64
		s := make([]float64, 4096)
		t := make([]float64, len(s))
		for !stop.Load() {
			for i := range s {
				s[i] = float64(i)*1.0000001 + t[i]
			}
			copy(t, s)
			rounds++
			runtime.Gosched()
		}
		goDone <- rounds
	}()
	total, ok := fpRun("preempt", fpWorkers, 0x10, func(_ int, want *fpregs.Regs) fpResult {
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
	_, ok := fpRun("fault", fpWorkers, 0x20, func(_ int, want *fpregs.Regs) fpResult {
		base, err := mem.Mmap(0, size, syscall.PROT_READ|syscall.PROT_WRITE,
			syscall.MAP_PRIVATE|0x20 /* MAP_ANONYMOUS */)
		if err != nil {
			return fpResult{fail: "mmap: " + err.Error()}
		}
		defer mem.Munmap(base, size)
		t0 := time.Now()
		r := fpHold(want, fpregs.Fault, fpFaultPages, base)
		t1 := time.Now()
		if r.BadStep != 0 {
			return fpResult{fail: fpDescribe("first touch", want, &r)}
		}
		r = fpHold(want, fpregs.Fault, fpFaultPages, base)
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
// registers loaded. getpid returns at once; sched_yield lets the kernel switch
// to another thread: a runtime thread of this process or a thread of another
// process, not another worker in the probe (see the limits above).
func fpCaseSyscall() bool {
	_, ok := fpRun("syscall", fpWorkers, 0x30, func(_ int, want *fpregs.Regs) fpResult {
		r := fpHold(want, fpregs.Syscall, fpGetpidCalls, syscall.SYS_GETPID)
		if r.BadStep != 0 {
			return fpResult{fail: fpDescribe("getpid", want, &r)}
		}
		r = fpHold(want, fpregs.Syscall, fpYieldCalls, syscall.SYS_SCHED_YIELD)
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

// fpCaseSignal: every worker, with its registers loaded, sends itself a
// signal and then sleeps for a moment, over and over. The handler overwrites
// every one of those registers and counts its runs. After each sleep the
// worker must see its own values, whether or not the handler ran in between.
// No handler run at all means nothing was tested, and fails.
//
// Why the sleep: the kernel delivers a pending signal only when it switches
// the thread in from the timer path, from thread 0's yield or onto an idle
// CPU, not when another thread's system call switches it in and not while it
// keeps running. A thread that spins is, on a busy machine, nearly always
// switched in by another thread's system call: with two spinning workers and
// a third thread sending 5288 signals in 8 s, the handler ran 0 times. A
// thread that sleeps is often picked up by an idle CPU when it wakes.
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
	before := fpregs.SignalsHandled()
	total, ok := fpRun("signal", fpSignalWorkers, 0x40, func(w int, want *fpregs.Regs) fpResult {
		tid, _, _ := syscall.RawSyscall(syscall.SYS_GETTID, 0, 0, 0)
		// The probe gets the address of args as a number, and a goroutine
		// stack can move, so args must be on the heap. Storing the pointer
		// in fpRaiseArgs is what puts it there: converting it to uintptr
		// does not.
		args := &fpregs.RaiseArgs{PID: uint64(pid), TID: uint64(tid),
			Sig: uint64(fpregs.TestSignal), Nsec: fpSignalSleepNs}
		fpRaiseArgs[w] = args
		var res fpResult
		start := time.Now()
		for {
			ran, took := fpregs.SignalsHandled()-before, time.Since(start)
			if ran >= fpSignalWant || took >= fpSignalMax || (ran > 0 && took >= fpSignalFor) {
				break
			}
			r := fpHold(want, fpregs.Raise, fpSignalBatch, uintptr(unsafe.Pointer(args)))
			res.calls += fpSignalBatch
			if r.BadStep != 0 {
				res.fail = fpDescribe("raise", want, &r)
				break
			}
		}
		runtime.KeepAlive(args)
		return res
	})
	handled := fpregs.SignalsHandled() - before
	if !ok {
		return false
	}
	if handled == 0 {
		sys.UartWriteString(fpTag + "FAIL signal: handler never ran (raised=" +
			sys.Itoa(int64(total.calls)) + "), so nothing was tested\n")
		return false
	}
	sys.UartWriteString(fpTag + "PASS signal workers=" + sys.Itoa(fpSignalWorkers) +
		" raised=" + sys.Itoa(int64(total.calls)) + " handled=" + sys.Itoa(int64(handled)) + "\n")
	return true
}
