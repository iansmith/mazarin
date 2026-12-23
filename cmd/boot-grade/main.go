// boot-grade grades the serial log of one boot.
//
// The boot-time test programs (xfertest, forkexectest, sharetest, ...) print
// PASS and FAIL lines to the serial console. This tool turns such a log into
// an exit code, so that a run target, a script or a person can tell a good
// boot from a bad one without reading the log.
//
// Usage:
//
//	go tool boot-grade <markers-file> <serial-log>
//
// The markers file (config/boot-markers.<arch>.txt) lists the lines a good
// boot must print: one marker per line, blank lines and lines starting with
// '#' ignored. A marker is plain text that must appear inside one line of
// the log.
//
// The boot fails when:
//
//   - a marker is missing: the program never started, hung, or QEMU was
//     stopped before it finished; or
//   - any line holds the upper-case whole word FAIL. Lower-case "failed" does
//     not count (the firmware prints it on every boot), nor do FAILED or
//     FAILURE; or
//   - any line reports a crash: it starts with the Go runtime's `panic: ` or
//     `fatal error: `, or holds the upper-case whole word PANIC or FATAL (the
//     kernel and the shepherds print those), or holds one of the kernel's own
//     death reports: `[KILLED] shepherd PID=`, the arm64 exception dump
//     `E:xx EL=n`, the amd64 fault dumps `F:<addr>@<rip>` and `KX=<rip>`. A
//     program can crash after its checks have passed and print no FAIL line.
//
// The verdict lists missing markers, FAIL lines and crash lines separately.
//
// The log may be the raw file QEMU wrote (-serial file:...). Before lines are
// compared or printed, ANSI escapes and invalid UTF-8 are removed, a carriage
// return ends a line like a newline does, and any other control byte becomes
// a space (so the text on its two sides stays two words). Unlike
// safe-serial-read, the whole file is read.
//
// Exit status: 0 the boot passed, 1 it failed, 2 the tool could not grade
// (bad arguments, unreadable file, bad markers file).
package main

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"os"
	"regexp"
	"strings"
	"unicode/utf8"
)

// maxShownLines bounds what a boot stuck printing FAIL (or a panic) in a loop
// can write to the terminal, per list. The count printed is always the full
// count.
const maxShownLines = 40

// maxShownLineLen bounds one printed line.
const maxShownLineLen = 300

// result is the grade of one log.
type result struct {
	markers    int      // how many markers were required
	missing    []string // required markers found on no line, in file order
	failLines  []string // cleaned lines holding the word FAIL, in log order
	crashLines []string // cleaned lines that report a crash, in log order
}

func (r result) ok() bool {
	return len(r.missing) == 0 && len(r.failLines) == 0 && len(r.crashLines) == 0
}

// report writes the verdict: one summary line, then what was wrong.
func (r result) report(w io.Writer, logPath, markersPath string) {
	if r.ok() {
		fmt.Fprintf(w, "boot-grade: PASS %s: all %d markers of %s present, no failing line and no crash line\n",
			logPath, r.markers, markersPath)
		return
	}
	fmt.Fprintf(w, "boot-grade: FAIL %s: %d of %d markers of %s missing, %d FAIL lines, %d crash lines\n",
		logPath, len(r.missing), r.markers, markersPath, len(r.failLines), len(r.crashLines))
	if len(r.missing) > 0 {
		fmt.Fprintf(w, "missing markers (the program did not start, did not finish, or the boot was stopped too early):\n")
		for _, m := range r.missing {
			fmt.Fprintf(w, "  %s\n", m)
		}
	}
	showLines(w, "FAIL lines:", r.failLines)
	showLines(w, "crash lines:", r.crashLines)
}

// showLines prints a heading and the lines under it, bounded in number and
// in length; nothing when there are no lines.
func showLines(w io.Writer, heading string, lines []string) {
	if len(lines) == 0 {
		return
	}
	fmt.Fprintf(w, "%s\n", heading)
	for i, l := range lines {
		if i == maxShownLines {
			fmt.Fprintf(w, "  ... and %d more\n", len(lines)-i)
			break
		}
		if len(l) > maxShownLineLen {
			l = strings.ToValidUTF8(l[:maxShownLineLen], "") + "..."
		}
		fmt.Fprintf(w, "  %s\n", l)
	}
}

// grade checks log against the required markers.
func grade(log []byte, markers []string) result {
	r := result{markers: len(markers)}
	found := make([]bool, len(markers))
	// A bare CR ends a line like LF does: a progress display rewrites its
	// line that way, and what follows the CR is new text. FieldsFuncSeq
	// yields no empty field, so CRLF is one line end.
	for raw := range bytes.FieldsFuncSeq(log, func(c rune) bool { return c == '\n' || c == '\r' }) {
		line := cleanLine(raw)
		if line == "" { // nothing but escapes, control bytes and spaces
			continue
		}
		for i, m := range markers {
			if !found[i] && strings.Contains(line, m) {
				found[i] = true
			}
		}
		if hasWordFAIL(line) {
			r.failLines = append(r.failLines, line)
		}
		if isCrashLine(line) {
			r.crashLines = append(r.crashLines, line)
		}
	}
	for i, m := range markers {
		if !found[i] {
			r.missing = append(r.missing, m)
		}
	}
	return r
}

// cleanLine turns one raw serial line into printable text. ANSI escape
// sequences and invalid UTF-8 are dropped. Every other control byte becomes
// a space, never nothing: dropping it would glue the text on its two sides
// into one word. Spaces at either end are trimmed.
func cleanLine(raw []byte) string {
	var sb strings.Builder
	for i := 0; i < len(raw); {
		c := raw[i]
		if c == 0x1b {
			i = skipEscape(raw, i)
			continue
		}
		if c < 0x20 || c == 0x7f {
			sb.WriteByte(' ')
			i++
			continue
		}
		if c < utf8.RuneSelf {
			sb.WriteByte(c)
			i++
			continue
		}
		r, size := utf8.DecodeRune(raw[i:])
		if r != utf8.RuneError || size > 1 {
			sb.Write(raw[i : i+size])
		}
		i += size
	}
	return strings.TrimSpace(sb.String())
}

// skipEscape returns the index just past the escape sequence starting at
// raw[i] (which is ESC):
//   - CSI, ESC [ ... final byte 0x40-0x7E (colours, cursor moves);
//   - OSC, ESC ] ... ended by BEL or by ST (ESC \) (window titles). An OSC
//     with no end on its line is taken as just ESC ], so that one stray byte
//     pair in binary noise cannot hide the rest of the line;
//   - any other escape: ESC, intermediate bytes 0x20-0x2F, one final byte
//     (ESC ( B selects a character set, ESC c resets).
func skipEscape(raw []byte, i int) int {
	i++ // ESC
	if i >= len(raw) {
		return i
	}
	switch raw[i] {
	case '[':
		i++
		for i < len(raw) {
			c := raw[i]
			i++
			if c >= 0x40 && c <= 0x7e { // final byte
				break
			}
		}
		return i
	case ']':
		for j := i + 1; j < len(raw); j++ {
			if raw[j] == 0x07 {
				return j + 1
			}
			if raw[j] == 0x1b && j+1 < len(raw) && raw[j+1] == '\\' {
				return j + 2
			}
		}
		return i + 1
	}
	for i < len(raw) && raw[i] >= 0x20 && raw[i] <= 0x2f {
		i++
	}
	if i < len(raw) {
		i++ // final byte
	}
	return i
}

// failWord matches FAIL as a whole word, the way `grep -w FAIL` decides it:
// not next to a letter, a digit or an underscore (\b is the ASCII boundary).
var failWord = regexp.MustCompile(`\bFAIL\b`)

func hasWordFAIL(line string) bool { return failWord.MatchString(line) }

// crashLine matches a line that reports a crash:
//   - the Go runtime's `panic: ` or `fatal error: ` at the start of the line,
//     which is where the runtime prints them;
//   - the upper-case whole word PANIC or FATAL anywhere, which is how the
//     kernel and the shepherds announce one (`[maildb] FATAL: ...`);
//   - `[KILLED] shepherd PID=`, the kernel's line for a shepherd killed by a
//     signal (PrintProcessDeathDiag, kmazarin/kmazarin/signal.go);
//   - `E:xx EL=n`, the arm64 kernel's dump for an exception it cannot handle
//     (exceptions_arm64.s: two upper-case hex digits of the exception class,
//     then the exception level). It is written byte by byte with no newline
//     first, so it may follow other text on its line and is matched anywhere;
//   - `F:<16 hex>@<16 hex>` and `KX=<16 hex>`, the amd64 kernel's dumps for a
//     page fault nobody handled and for a kernel jump to a user address
//     (exceptions_amd64.s).
//
// Lower-case "panic" or "fatal" elsewhere in a line is not a crash. Neither
// is a goroutine trace (`goroutine N [running]:`): the linux shepherd prints
// one from debug.Stack() on boots that are otherwise good.
//
// The arm64 dump for a data abort nobody handled is `FAIL EL=n`
// (exceptions_arm64.s). Like the other kernel dumps it is written byte by
// byte with no newline first, so it can follow the letters of a
// half-written line, where the whole-word FAIL check misses it; it is
// matched anywhere, as are the amd64 dumps, whose 16-hex-digit shape is
// specific enough without a word boundary.
var crashLine = regexp.MustCompile(`^panic: |^fatal error: |\bPANIC\b|\bFATAL\b` +
	`|\[KILLED\] shepherd PID=` +
	`|E:[0-9A-F]{2} EL=[0-3]|FAIL EL=[0-3]` +
	`|F:[0-9A-F]{16}@[0-9A-F]{16}|KX=[0-9A-F]{16}`)

func isCrashLine(line string) bool { return crashLine.MatchString(line) }

// parseMarkers reads a markers file: one marker per line, spaces trimmed,
// blank lines and lines whose first non-space character is '#' ignored.
func parseMarkers(data []byte) ([]string, error) {
	var markers []string
	for n, l := range strings.Split(string(data), "\n") {
		l = strings.TrimSpace(l)
		if l == "" || strings.HasPrefix(l, "#") {
			continue
		}
		if hasWordFAIL(l) {
			return nil, fmt.Errorf("line %d: marker %q holds the word FAIL, so no log could pass", n+1, l)
		}
		if isCrashLine(l) {
			return nil, fmt.Errorf("line %d: marker %q is a crash line, so no log could pass", n+1, l)
		}
		markers = append(markers, l)
	}
	if len(markers) == 0 {
		return nil, errors.New("no markers: a list with none would pass a machine that never booted")
	}
	return markers, nil
}

// cannotGrade reports why there is no grade and exits with status 2.
func cannotGrade(format string, args ...any) {
	fmt.Fprintf(os.Stderr, "boot-grade: cannot grade: "+format+"\n", args...)
	os.Exit(2)
}

func main() {
	if len(os.Args) != 3 {
		fmt.Fprintf(os.Stderr, "usage: boot-grade <markers-file> <serial-log>\n")
		os.Exit(2)
	}
	markersPath, logPath := os.Args[1], os.Args[2]
	mdata, err := os.ReadFile(markersPath)
	if err != nil {
		cannotGrade("%v", err)
	}
	markers, err := parseMarkers(mdata)
	if err != nil {
		cannotGrade("%s: %v", markersPath, err)
	}
	log, err := os.ReadFile(logPath)
	if err != nil {
		cannotGrade("%v", err)
	}
	r := grade(log, markers)
	r.report(os.Stdout, logPath, markersPath)
	if !r.ok() {
		os.Exit(1)
	}
}
