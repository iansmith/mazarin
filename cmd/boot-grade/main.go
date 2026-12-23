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
//     FAILURE.
//
// The log may be the raw file QEMU wrote (-serial file:...): ANSI escapes,
// carriage returns, control bytes and invalid UTF-8 are removed before lines
// are compared or printed. Unlike safe-serial-read, the whole file is read.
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
	"strings"
	"unicode/utf8"
)

// maxShownFailLines bounds what a boot stuck printing FAIL in a loop can
// write to the terminal. The count printed is always the full count.
const maxShownFailLines = 40

// maxShownLineLen bounds one printed FAIL line.
const maxShownLineLen = 300

// result is the grade of one log.
type result struct {
	markers   int      // how many markers were required
	missing   []string // required markers found on no line, in file order
	failLines []string // cleaned lines holding the word FAIL, in log order
}

func (r result) ok() bool { return len(r.missing) == 0 && len(r.failLines) == 0 }

// report writes the verdict: one summary line, then what was wrong.
func (r result) report(w io.Writer, logPath, markersPath string) {
	if r.ok() {
		fmt.Fprintf(w, "boot-grade: PASS %s: all %d markers of %s present, no failing line\n",
			logPath, r.markers, markersPath)
		return
	}
	fmt.Fprintf(w, "boot-grade: FAIL %s: %d of %d markers of %s missing, %d FAIL lines\n",
		logPath, len(r.missing), r.markers, markersPath, len(r.failLines))
	if len(r.missing) > 0 {
		fmt.Fprintf(w, "missing markers (the program did not start, did not finish, or the boot was stopped too early):\n")
		for _, m := range r.missing {
			fmt.Fprintf(w, "  %s\n", m)
		}
	}
	if len(r.failLines) > 0 {
		fmt.Fprintf(w, "FAIL lines:\n")
		for i, l := range r.failLines {
			if i == maxShownFailLines {
				fmt.Fprintf(w, "  ... and %d more\n", len(r.failLines)-i)
				break
			}
			if len(l) > maxShownLineLen {
				l = strings.ToValidUTF8(l[:maxShownLineLen], "") + "..."
			}
			fmt.Fprintf(w, "  %s\n", l)
		}
	}
}

// grade checks log against the required markers.
func grade(log []byte, markers []string) result {
	r := result{markers: len(markers)}
	found := make([]bool, len(markers))
	for len(log) > 0 {
		var raw []byte
		if i := bytes.IndexByte(log, '\n'); i >= 0 {
			raw, log = log[:i], log[i+1:]
		} else {
			raw, log = log, nil
		}
		line := cleanLine(raw)
		if line == "" {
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
	}
	for i, m := range markers {
		if !found[i] {
			r.missing = append(r.missing, m)
		}
	}
	return r
}

// cleanLine turns one raw serial line into printable text: ANSI escape
// sequences, control bytes (including the CR of CRLF) and invalid UTF-8 are
// dropped, and spaces at either end are trimmed.
func cleanLine(raw []byte) string {
	var sb strings.Builder
	for i := 0; i < len(raw); {
		c := raw[i]
		if c == 0x1b {
			i = skipEscape(raw, i)
			continue
		}
		if c == '\t' {
			sb.WriteByte(' ')
			i++
			continue
		}
		if c < 0x20 || c == 0x7f {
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
// raw[i] (which is ESC). CSI sequences (ESC [ parameters final) are skipped
// whole; any other escape is taken as ESC plus one byte.
func skipEscape(raw []byte, i int) int {
	i++ // ESC
	if i >= len(raw) {
		return i
	}
	if raw[i] != '[' {
		return i + 1
	}
	i++
	for i < len(raw) {
		c := raw[i]
		i++
		if c >= 0x40 && c <= 0x7e { // final byte
			break
		}
	}
	return i
}

// hasWordFAIL reports whether line holds FAIL as a whole word, the way
// `grep -w FAIL` decides it: not next to a letter, a digit or an underscore.
func hasWordFAIL(line string) bool {
	const word = "FAIL"
	for from := 0; ; {
		i := strings.Index(line[from:], word)
		if i < 0 {
			return false
		}
		start := from + i
		end := start + len(word)
		if (start == 0 || !isWordByte(line[start-1])) && (end == len(line) || !isWordByte(line[end])) {
			return true
		}
		from = start + 1
	}
}

func isWordByte(c byte) bool {
	return c == '_' || c >= '0' && c <= '9' || c >= 'A' && c <= 'Z' || c >= 'a' && c <= 'z'
}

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
		markers = append(markers, l)
	}
	if len(markers) == 0 {
		return nil, errors.New("no markers: a list with none would pass a machine that never booted")
	}
	return markers, nil
}

func main() {
	if len(os.Args) != 3 {
		fmt.Fprintf(os.Stderr, "usage: boot-grade <markers-file> <serial-log>\n")
		os.Exit(2)
	}
	markersPath, logPath := os.Args[1], os.Args[2]
	mdata, err := os.ReadFile(markersPath)
	if err != nil {
		fmt.Fprintf(os.Stderr, "boot-grade: cannot grade: %v\n", err)
		os.Exit(2)
	}
	markers, err := parseMarkers(mdata)
	if err != nil {
		fmt.Fprintf(os.Stderr, "boot-grade: cannot grade: %s: %v\n", markersPath, err)
		os.Exit(2)
	}
	log, err := os.ReadFile(logPath)
	if err != nil {
		fmt.Fprintf(os.Stderr, "boot-grade: cannot grade: %v\n", err)
		os.Exit(2)
	}
	r := grade(log, markers)
	r.report(os.Stdout, logPath, markersPath)
	if !r.ok() {
		os.Exit(1)
	}
}
