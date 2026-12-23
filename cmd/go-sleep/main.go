// go-sleep pauses for a specified duration, similar to sleep.
//
// Usage:
//
//	go tool go-sleep seconds
//	go tool go-sleep 0.5
//	go tool go-sleep 1.5s
//	go tool go-sleep 100ms
//
// Supports integer or decimal seconds, or duration strings (s, ms, us, ns).
// A zero duration (0, 0.0, 0s, or a bare unit) waits until interrupted.
//
//	go tool go-sleep -forever duration
//
// does not sleep: it exits 0 if that duration would wait until interrupted,
// 1 if it would not, 2 if it cannot be parsed. The run targets use it to
// tell an interactive run (TIMEOUT=0) from a timed one.
package main

import (
	"flag"
	"fmt"
	"os"
	"os/signal"
	"strconv"
	"time"
)

func main() {
	flag.Usage = func() {
		fmt.Fprintf(os.Stderr, "Usage: go-sleep duration\n")
		fmt.Fprintf(os.Stderr, "       go-sleep -forever duration\n")
		fmt.Fprintf(os.Stderr, "Pause for specified duration. With -forever, do not sleep: exit 0 if\n")
		fmt.Fprintf(os.Stderr, "the duration would wait until interrupted, 1 if not, 2 on a bad argument.\n\n")
		fmt.Fprintf(os.Stderr, "Duration can be:\n")
		fmt.Fprintf(os.Stderr, "  N      Seconds (integer or decimal)\n")
		fmt.Fprintf(os.Stderr, "  Ns     Seconds\n")
		fmt.Fprintf(os.Stderr, "  Nms    Milliseconds\n")
		fmt.Fprintf(os.Stderr, "  Nus    Microseconds\n")
	}
	forever := flag.Bool("forever", false, "do not sleep; exit 0 if the duration would wait until interrupted, 1 if not")
	flag.Parse()

	if flag.NArg() != 1 {
		flag.Usage()
		if *forever {
			os.Exit(2) // 1 means "would not wait forever"
		}
		os.Exit(1)
	}

	if *forever {
		is, err := waitsForever(flag.Arg(0))
		if err != nil {
			fmt.Fprintf(os.Stderr, "go-sleep: invalid duration: %v\n", err)
			os.Exit(2)
		}
		if !is {
			os.Exit(1)
		}
		return
	}

	duration, err := parseDuration(flag.Arg(0))
	if err != nil {
		fmt.Fprintf(os.Stderr, "go-sleep: invalid duration: %v\n", err)
		os.Exit(1)
	}

	if duration == 0 {
		// Sleep forever (block until killed via signal)
		sig := make(chan os.Signal, 1)
		signal.Notify(sig, os.Interrupt)
		<-sig
		return
	}
	time.Sleep(duration)
}

// waitsForever reports whether go-sleep would block until interrupted when
// given s, which is every spelling of a zero duration.
func waitsForever(s string) (bool, error) {
	d, err := parseDuration(s)
	return d == 0, err
}

func parseDuration(s string) (time.Duration, error) {
	// Bare unit suffix with no number (e.g., "s" from empty TIMEOUT= expansion)
	// means wait forever (duration 0).
	if s == "s" || s == "ms" || s == "us" || s == "ns" || s == "" {
		return 0, nil
	}

	// Try parsing as Go duration first (e.g., "1s", "100ms")
	if d, err := time.ParseDuration(s); err == nil {
		return d, nil
	}

	// Try parsing as plain number (seconds)
	if f, err := strconv.ParseFloat(s, 64); err == nil {
		return time.Duration(f * float64(time.Second)), nil
	}

	return 0, fmt.Errorf("cannot parse %q as duration", s)
}
