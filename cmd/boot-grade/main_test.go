package main

import (
	"reflect"
	"strings"
	"testing"
)

const goodLog = "[xfertest] start\n" +
	"[xfertest] PASS TransferDMAClump dstVA=0x7f0000001000\n" +
	"[xfertest] PASS all checks done\n" +
	"[forkexectest] PASS all checks done\n"

var twoMarkers = []string{
	"[xfertest] PASS all checks done",
	"[forkexectest] PASS all checks done",
}

func TestGoodLogPasses(t *testing.T) {
	r := grade([]byte(goodLog), twoMarkers)
	if !r.ok() {
		t.Fatalf("good log graded as failed: missing=%q fails=%q crashes=%q", r.missing, r.failLines, r.crashLines)
	}
}

func TestMissingMarkerFails(t *testing.T) {
	// A test program that never started prints nothing at all.
	markers := append([]string{"[sharetest] all stages PASS"}, twoMarkers...)
	r := grade([]byte(goodLog), markers)
	if r.ok() {
		t.Fatal("log without the sharetest marker graded as passed")
	}
	if want := []string{"[sharetest] all stages PASS"}; !reflect.DeepEqual(r.missing, want) {
		t.Fatalf("missing = %q, want %q", r.missing, want)
	}
}

func TestTruncatedLogFails(t *testing.T) {
	// QEMU stopped before the last program finished.
	cut := goodLog[:strings.Index(goodLog, "[forkexectest]")]
	r := grade([]byte(cut), twoMarkers)
	if want := []string{"[forkexectest] PASS all checks done"}; !reflect.DeepEqual(r.missing, want) {
		t.Fatalf("missing = %q, want %q", r.missing, want)
	}
}

func TestFailLineFailsEvenWithEveryMarker(t *testing.T) {
	// The bug this tool exists for: a stage prints FAIL and the program
	// still prints its summary marker.
	log := goodLog + "[pipe2test] FAIL short write: 3/28\n" + "[bwstress] FAIL: read round 12: bad address\n"
	r := grade([]byte(log), twoMarkers)
	if r.ok() {
		t.Fatal("log with FAIL lines graded as passed")
	}
	if len(r.missing) != 0 {
		t.Fatalf("missing = %q, want none", r.missing)
	}
	want := []string{
		"[pipe2test] FAIL short write: 3/28",
		"[bwstress] FAIL: read round 12: bad address",
	}
	if !reflect.DeepEqual(r.failLines, want) {
		t.Fatalf("failLines = %q, want %q", r.failLines, want)
	}
}

func TestOnlyUpperCaseWholeWordFAILCounts(t *testing.T) {
	// The firmware prints lower-case "failed" on every boot, and FAILED,
	// FAILURE or a FAIL inside an identifier are not test verdicts.
	log := goodLog +
		"Image Start failed: Not Found\n" +
		"BdsDxe: failed to load Boot0001\n" +
		"3 checks FAILED\n" +
		"FAILURE is not an option\n" +
		"ERR_FAIL_CODE=3 xFAILy FAIL9 _FAIL\n"
	r := grade([]byte(log), twoMarkers)
	if !r.ok() {
		t.Fatalf("graded as failed: missing=%q fails=%q", r.missing, r.failLines)
	}
}

func TestFAILWordBoundaries(t *testing.T) {
	for _, line := range []string{"FAIL", "FAIL: x", "x FAIL", "[t] FAIL(3)", "a-FAIL-b", "FAILED then FAIL"} {
		if !hasWordFAIL(line) {
			t.Errorf("hasWordFAIL(%q) = false, want true", line)
		}
	}
	for _, line := range []string{"", "fail", "Fail", "FAILED", "FAILURE", "UNFAIL", "FAIL_", "FAIL1", "_FAIL"} {
		if hasWordFAIL(line) {
			t.Errorf("hasWordFAIL(%q) = true, want false", line)
		}
	}
}

func TestRawSerialLog(t *testing.T) {
	// The run targets' log is what QEMU wrote: CRLF line ends, ANSI escapes
	// from the firmware, NUL and other binary bytes, invalid UTF-8.
	raw := "\x1b[2J\x1b[01;01H\x1b[=3h\x1b[0m\x1b[37m\x1b[40mBdsDxe: loading\r\n" +
		"\x00\x00\xff\xfe garbage \x80\x81\r\n" +
		"\x1b[1m[xfertest] PASS all checks done\x1b[0m\r\n" +
		"[forkexectest] \x1b[32mPASS\x1b[0m all checks done\r\n" +
		"\x1b[31m[pipe2test] FAIL\x1b[0m short\x07write\xff\r\n"
	r := grade([]byte(raw), twoMarkers)
	if len(r.missing) != 0 {
		t.Fatalf("missing = %q, want none (escapes and CR must not hide a marker)", r.missing)
	}
	want := []string{"[pipe2test] FAIL short write"}
	if !reflect.DeepEqual(r.failLines, want) {
		t.Fatalf("failLines = %q, want %q (must be printable)", r.failLines, want)
	}
}

func TestLongRunOfOneCharacterDoesNotEndGrading(t *testing.T) {
	// safe-serial-read cuts its output at 50 repeats of one character; a
	// banner like that must not hide a FAIL or a marker printed after it.
	log := strings.Repeat("=", 200) + "\n" + goodLog + "[x] FAIL late\n"
	r := grade([]byte(log), twoMarkers)
	if len(r.missing) != 0 || len(r.failLines) != 1 {
		t.Fatalf("missing=%q failLines=%q, want no missing and one FAIL", r.missing, r.failLines)
	}
}

func TestLastLineWithoutNewline(t *testing.T) {
	r := grade([]byte("[a] PASS one\n[b] FAIL two"), []string{"[a] PASS one"})
	if want := []string{"[b] FAIL two"}; !reflect.DeepEqual(r.failLines, want) {
		t.Fatalf("failLines = %q, want %q", r.failLines, want)
	}
}

func TestMarkerMustBeOnOneLine(t *testing.T) {
	r := grade([]byte("[a] PASS\nall checks done\n"), []string{"[a] PASS all checks done"})
	if len(r.missing) != 1 {
		t.Fatal("a marker split over two lines counted as present")
	}
}

func TestEmptyLogFailsWithEveryMarkerMissing(t *testing.T) {
	r := grade(nil, twoMarkers)
	if !reflect.DeepEqual(r.missing, twoMarkers) {
		t.Fatalf("missing = %q, want %q", r.missing, twoMarkers)
	}
}

func TestParseMarkers(t *testing.T) {
	in := "# required on arm64\n" +
		"\n" +
		"[xfertest] PASS all checks done\r\n" +
		"   [sharetest] all stages PASS   \n" +
		"  # indented comment\n" +
		"[test-fixture-http] PASS chain A→B→C\n" +
		"[x] PASS issue #3\n"
	got, err := parseMarkers([]byte(in))
	if err != nil {
		t.Fatal(err)
	}
	want := []string{
		"[xfertest] PASS all checks done",
		"[sharetest] all stages PASS",
		"[test-fixture-http] PASS chain A→B→C",
		"[x] PASS issue #3",
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("parseMarkers = %q, want %q", got, want)
	}
}

func TestParseMarkersRejectsEmptyList(t *testing.T) {
	// A list with no markers would pass any log that has no FAIL line and
	// no crash line, including the log of a machine that never booted.
	if _, err := parseMarkers([]byte("# nothing\n\n")); err == nil {
		t.Fatal("empty marker list accepted")
	}
}

func TestParseMarkersRejectsMarkerThatIsAFailLine(t *testing.T) {
	// A required marker containing the word FAIL could never grade green.
	if _, err := parseMarkers([]byte("[x] FAIL expected\n")); err == nil {
		t.Fatal("marker containing FAIL accepted")
	}
}

func TestReportNamesMissingMarkersAndFailLines(t *testing.T) {
	r := grade([]byte("[a] FAIL: boom\n"), []string{"[b] PASS done"})
	var sb strings.Builder
	r.report(&sb, "serial.log", "markers.txt")
	out := sb.String()
	for _, want := range []string{"[b] PASS done", "[a] FAIL: boom", "serial.log", "markers.txt", "boot-grade: FAIL"} {
		if !strings.Contains(out, want) {
			t.Errorf("report lacks %q:\n%s", want, out)
		}
	}
	sb.Reset()
	grade([]byte("[b] PASS done\n"), []string{"[b] PASS done"}).report(&sb, "serial.log", "markers.txt")
	if !strings.Contains(sb.String(), "boot-grade: PASS") || strings.Contains(sb.String(), "FAIL") {
		t.Errorf("passing report wrong:\n%s", sb.String())
	}
}

func TestBareCRIsALineBreak(t *testing.T) {
	// A progress display rewrites its line with a bare CR. What follows the
	// CR is a new line; dropping the CR would glue "42" to "FAIL" and the
	// word would no longer be a whole word.
	r := grade([]byte("progress 42\rFAIL: disk check\n"), twoMarkers)
	if want := []string{"FAIL: disk check"}; !reflect.DeepEqual(r.failLines, want) {
		t.Fatalf("failLines = %q, want %q", r.failLines, want)
	}
	// A marker must be on one line: text before a CR is another line.
	r = grade([]byte("[a] PASS\rall checks done\n"), []string{"[a] PASSall checks done", "[a] PASS all checks done"})
	if len(r.missing) != 2 {
		t.Fatalf("missing = %q, want both (a CR must neither glue nor join)", r.missing)
	}
	// CRLF is still one line end, not a line plus an empty one that matters.
	r = grade([]byte("[a] PASS one\r\n[b] FAIL two\r\n"), []string{"[a] PASS one"})
	if want := []string{"[b] FAIL two"}; len(r.missing) != 0 || !reflect.DeepEqual(r.failLines, want) {
		t.Fatalf("missing=%q failLines=%q, want none and %q", r.missing, r.failLines, want)
	}
}

func TestControlByteDoesNotGlueText(t *testing.T) {
	// A NUL, BEL or other control byte between two words becomes a space;
	// removing it would make one word of them.
	for _, raw := range []string{"count 7\x00FAIL\x07now", "x\x08FAIL", "FAIL\x7fy", "a\tFAIL\tb"} {
		r := grade([]byte(raw+"\n"), twoMarkers)
		if len(r.failLines) != 1 {
			t.Errorf("grade(%q): failLines = %q, want one FAIL line", raw, r.failLines)
		}
	}
	r := grade([]byte("count 7\x00FAIL\x07now\n"), twoMarkers)
	if want := []string{"count 7 FAIL now"}; !reflect.DeepEqual(r.failLines, want) {
		t.Fatalf("failLines = %q, want %q", r.failLines, want)
	}
	// An ANSI escape is removed whole and leaves no space: colour codes sit
	// inside words and next to brackets.
	r = grade([]byte("[x] \x1b[32mPA\x1b[1mSS\x1b[0m done\n"), []string{"[x] PASS done"})
	if len(r.missing) != 0 {
		t.Fatalf("missing = %q, want none (an escape must not split a word)", r.missing)
	}
}

func TestCrashLineFailsEvenWithEveryMarker(t *testing.T) {
	// A shepherd that panics after the test programs have passed prints no
	// FAIL line (seen on a real boot: maildb, 2026-12-23).
	log := goodLog +
		"panic: string(\"[maildb] FATAL: fti: shepherd exists but is not ready\")\n" +
		"fatal error: all goroutines are asleep - deadlock!\n" +
		"[kernel] PANIC in handler\n" +
		"[fs] FATAL: no root\n"
	r := grade([]byte(log), twoMarkers)
	if r.ok() {
		t.Fatal("log with crash lines graded as passed")
	}
	if len(r.missing) != 0 || len(r.failLines) != 0 {
		t.Fatalf("missing=%q failLines=%q, want none of either", r.missing, r.failLines)
	}
	want := []string{
		`panic: string("[maildb] FATAL: fti: shepherd exists but is not ready")`,
		"fatal error: all goroutines are asleep - deadlock!",
		"[kernel] PANIC in handler",
		"[fs] FATAL: no root",
	}
	if !reflect.DeepEqual(r.crashLines, want) {
		t.Fatalf("crashLines = %q, want %q", r.crashLines, want)
	}
}

func TestIsCrashLine(t *testing.T) {
	for _, line := range []string{
		"panic: runtime error: index out of range",
		"fatal error: unexpected signal during runtime execution",
		"PANIC", "x PANIC: y", "[maildb] FATAL: z", "FATAL",
	} {
		if !isCrashLine(line) {
			t.Errorf("isCrashLine(%q) = false, want true", line)
		}
	}
	for _, line := range []string{
		"",
		"the panic: handler is installed", // the runtime prints it at line start
		"no fatal error: all fine",
		"panic", "Panic: x", "panicked", "kernel panic handler ready", "fatal", "Fatal: x", "non-fatal",
		"PANICKED", "FATALITY", "PANIC_COUNT=0", "_FATAL", "FATAL1",
	} {
		if isCrashLine(line) {
			t.Errorf("isCrashLine(%q) = true, want false", line)
		}
	}
}

func TestCrashLineAfterEscapeOrCRIsAtLineStart(t *testing.T) {
	r := grade([]byte("\x1b[31mpanic: boom\x1b[0m\r\nspinner\rfatal error: stack overflow\n"), twoMarkers)
	want := []string{"panic: boom", "fatal error: stack overflow"}
	if !reflect.DeepEqual(r.crashLines, want) {
		t.Fatalf("crashLines = %q, want %q", r.crashLines, want)
	}
}

func TestReportListsCrashLinesApartFromFailLines(t *testing.T) {
	r := grade([]byte("[a] FAIL: boom\npanic: bang\n[b] PASS done\n"), []string{"[b] PASS done"})
	var sb strings.Builder
	r.report(&sb, "serial.log", "markers.txt")
	out := sb.String()
	fi, ci := strings.Index(out, "FAIL lines:\n  [a] FAIL: boom\n"), strings.Index(out, "crash lines:\n  panic: bang\n")
	if fi < 0 || ci < 0 {
		t.Fatalf("report must list FAIL lines and crash lines under their own headings:\n%s", out)
	}
	if !strings.Contains(out, "1 FAIL lines, 1 crash lines") {
		t.Errorf("summary line lacks both counts:\n%s", out)
	}
}

func TestParseMarkersRejectsMarkerThatIsACrashLine(t *testing.T) {
	// A required marker that is itself a crash line could never grade green.
	if _, err := parseMarkers([]byte("[x] PANIC expected\n")); err == nil {
		t.Fatal("marker holding PANIC accepted")
	}
}

func TestKernelDeathLinesAreCrashLines(t *testing.T) {
	// What the kernel itself prints when a shepherd or the machine dies:
	//   [KILLED] shepherd PID=...   PrintProcessDeathDiag, signal.go
	//   E:xx EL=n                   unknown exception, exceptions_arm64.s
	//   F:<addr>@<rip>, KX=<rip>    unhandled page fault, exceptions_amd64.s
	// The exception dumps are written byte by byte with no newline first,
	// so they can follow other text on the same line.
	crash := []string{
		"[KILLED] shepherd PID=12 SIGSEGV(11) PC=0x0000000000401000",
		"E:00 EL=1",
		"[status] uptime=3E:3C EL=1",
		"E:2F EL=0",
		"F:0000000000000008@FFFFFFFF80123456CS=08",
		"!F:0000000000000008@FFFFFFFF80123456",
		"KX=0000000000401000 CR2=0000000000401000",
	}
	for _, line := range crash {
		if !isCrashLine(line) {
			t.Errorf("isCrashLine(%q) = false, want true", line)
		}
	}
	for _, line := range []string{
		"KILLED", "[killed] shepherd", "shepherd PID=12",
		"E:0 EL=1", "E:zz EL=1", "E:00 EL=", "E:00 EL=x", "e:00 el=1",
		"F:8@12", "PDF:0000@", "KX=1", "INDEX=0000000000401000",
		"goroutine 16 [running]:", // debug.Stack() on a good boot ([localRect] NEGATIVE)
	} {
		if isCrashLine(line) {
			t.Errorf("isCrashLine(%q) = true, want false", line)
		}
	}
	r := grade([]byte(goodLog+strings.Join(crash, "\n")+"\n"), twoMarkers)
	if !reflect.DeepEqual(r.crashLines, crash) || len(r.failLines) != 0 {
		t.Fatalf("crashLines=%q failLines=%q, want the %d crash lines and no FAIL line", r.crashLines, r.failLines, len(crash))
	}
}

func TestKernelDumpGluedToTextIsACrashLine(t *testing.T) {
	// The kernel's fatal dumps are written byte by byte with no newline
	// first, so they can follow a letter or digit of a half-written line.
	// Such a line must still fail the boot.
	for _, line := range []string{
		"console-backpressure fillerFAIL EL=1 FAR=0000000000000008",
		"progress 42F:0000000000000008@FFFFFFFF80123456",
		"progress_42KX=0000000000401000",
	} {
		if !isCrashLine(line) {
			t.Errorf("isCrashLine(%q) = false, want true", line)
		}
		r := grade([]byte(line+"\n[a] PASS one\n"), []string{"[a] PASS one"})
		if r.ok() {
			t.Errorf("grade of %q passed, want a failed boot", line)
		}
	}
}

func TestNonCSIEscapesAreRemovedWhole(t *testing.T) {
	cases := []struct{ raw, want string }{
		// ESC ( B selects a character set: one intermediate, one final byte.
		{"\x1b(BFAIL: charset", "FAIL: charset"},
		{"[x] \x1b(0FAIL\x1b(B now", "[x] FAIL now"},
		// Two intermediates.
		{"\x1b $@FAIL: two", "FAIL: two"},
		// ESC and one final byte, no intermediate (ESC c, ESC 7, ESC =).
		{"\x1bcFAIL: reset", "FAIL: reset"},
		{"\x1b7FAIL\x1b8: saved", "FAIL: saved"},
		// OSC ends at BEL or at ST (ESC \): the window title is not log text.
		{"\x1b]0;title\x07FAIL: bel", "FAIL: bel"},
		{"\x1b]0;title\x1b\\FAIL: st", "FAIL: st"},
		// An OSC with no end on its line is not an OSC: only ESC ] goes, so
		// one stray byte pair cannot hide the rest of the line.
		{"\x1b]FAIL: open", "FAIL: open"},
		// CSI as before.
		{"\x1b[1;31mFAIL\x1b[0m: csi", "FAIL: csi"},
	}
	for _, c := range cases {
		if got := cleanLine([]byte(c.raw)); got != c.want {
			t.Errorf("cleanLine(%q) = %q, want %q", c.raw, got, c.want)
		}
	}
	// Text inside an OSC is not graded.
	r := grade([]byte("\x1b]0;FAIL in a title\x07[a] PASS one\n"), []string{"[a] PASS one"})
	if !r.ok() {
		t.Fatalf("missing=%q failLines=%q, want a pass", r.missing, r.failLines)
	}
}
