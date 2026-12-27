package shell

import (
	"bytes"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"mazzy/maz/vt100/internal/term"
)

type fixture struct {
	*testing.T
	dir string
	out bytes.Buffer
	in  chan byte
	sh  *Shell
}

// setup makes a directory with a file, a hidden file and a tree.
func setup(t *testing.T) *fixture {
	f := &fixture{T: t, dir: t.TempDir(), in: make(chan byte, 4096)}
	f.sh = New(f.in, &f.out, f.dir)
	f.put("a.txt", "alpha\n")
	f.put(".hidden", "h")
	f.put("tree/one", "1")
	f.put("tree/sub/two", "2")
	return f
}

func (f *fixture) put(name, data string) {
	f.Helper()
	p := filepath.Join(f.dir, name)
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		f.Fatal(err)
	}
	if err := os.WriteFile(p, []byte(data), 0o644); err != nil {
		f.Fatal(err)
	}
}

func (f *fixture) run(line string) string {
	f.out.Reset()
	f.sh.Exec(line)
	return strings.ReplaceAll(f.out.String(), "\r\n", "\n")
}

func (f *fixture) ok(line string) {
	f.Helper()
	if out := f.run(line); out != "" {
		f.Errorf("%s: printed %q", line, out)
	}
}

// refused runs a line that must print an error with the given text.
func (f *fixture) refused(line, want string) {
	f.Helper()
	if out := f.run(line); !strings.Contains(out, want) {
		f.Errorf("%s: printed %q, want %q", line, out, want)
	}
}

// has checks a file; want "" means that it must not exist.
func (f *fixture) has(name, want string) {
	f.Helper()
	got, err := os.ReadFile(filepath.Join(f.dir, name))
	if want == "" {
		if !os.IsNotExist(err) {
			f.Errorf("%s still exists", name)
		}
	} else if err != nil || string(got) != want {
		f.Errorf("%s holds %q (%v), want %q", name, got, err, want)
	}
}

func TestCopy(t *testing.T) {
	f := setup(t)
	f.ok("cp a.txt b.txt")
	f.has("b.txt", "alpha\n")
	f.ok("cp a.txt b.txt tree")
	f.has("tree/b.txt", "alpha\n")
	f.refused("cp tree copy", "use cp -r")
	f.ok("cp -r tree copy")
	f.has("copy/sub/two", "2")
	f.ok("cp -r tree copy") // into it, as copy exists now
	f.has("copy/tree/sub/two", "2")

	f.refused("cp a.txt ./a.txt", "the same")
	f.has("a.txt", "alpha\n")
	f.refused("cp -r tree tree/sub", "inside itself")
	f.refused("cp a.txt b.txt none", "not a directory")
	f.refused("cp gone x", "no such file")
	f.refused("cp a.txt", "not enough")
	big := strings.Repeat("0123456789", 20000)
	f.put("big", big)
	f.ok("cp big big2")
	f.has("big2", big)
}

func TestMove(t *testing.T) {
	f := setup(t)
	f.ok("mv a.txt b.txt")
	f.has("a.txt", "")
	f.has("b.txt", "alpha\n")
	f.ok("mv b.txt tree")
	f.has("tree/b.txt", "alpha\n")
	f.ok("mv tree wood")
	f.has("wood/sub/two", "2")
	f.refused("mv wood wood/sub", "inside itself")
	f.refused("mv wood wood", "inside itself")
	f.has("wood/sub/two", "2")

	f.put("x", "x")
	f.put("dir/x/keep", "k")
	f.refused("mv x dir", "is a directory")
	f.has("x", "x")
	f.refused("mv wood x", "not a directory")
	f.has("x", "x")
	f.ok("cd wood")
	f.refused("mv ../wood ../other", "you are in")
}

func TestRemove(t *testing.T) {
	f := setup(t)
	f.refused("rm tree", "use rm -r")
	f.refused("rmdir tree", "tree")
	f.refused("rmdir a.txt", "not a directory")
	f.has("tree/one", "1")
	f.refused("rm gone a.txt", "no such file") // the others are still removed
	f.has("a.txt", "")
	f.ok("rm -f gone")
	f.ok("rm -r tree")
	f.has("tree/one", "")
	f.refused("rm -r .", "you are in")
	f.refused("rm -r ..", "you are in")
	f.refused("rm -r /", "will not")
	f.refused("rm -x a", "unknown option")
	f.refused("rm *", "no such file") // a pattern is only a name
	f.has(".hidden", "h")
}

func TestDirectories(t *testing.T) {
	f := setup(t)
	f.ok("mkdir d")
	f.refused("mkdir d", "exists")
	f.refused("mkdir p/q", "no such file")
	f.ok("mkdir -p p/q")
	f.ok("cd p/q")
	if got := f.run("pwd"); got != f.dir+"/p/q\n" {
		t.Errorf("pwd = %q", got)
	}
	f.ok("cd ../..")
	f.ok("rmdir p/q d")
	f.refused("cd a.txt", "not a directory")
	f.refused("cd gone", "no such file")
	if got := f.run("pwd"); got != f.dir+"\n" {
		t.Errorf("a failed cd moved to %q", got)
	}
}

func TestList(t *testing.T) {
	f := setup(t)
	for line, want := range map[string]string{
		"ls":      "a.txt  tree/\n",
		"ls -a":   ".hidden  a.txt    tree/\n",
		"ls tree": "one   sub/\n",
	} {
		if got := f.run(line); got != want {
			t.Errorf("%s = %q, want %q", line, got, want)
		}
	}
	if got := f.run("ls -l a.txt"); !regexp.MustCompile(`^-rw\S+ +6  \d{4}-\d\d-\d\d \d\d:\d\d  a.txt\n$`).MatchString(got) {
		t.Errorf("ls -l = %q", got)
	}
	f.put("esc\x1b[2J", "x")
	if got := f.run("ls"); strings.Contains(got, "\x1b") {
		t.Errorf("ls sends an escape sequence from a file name: %q", got)
	}
	f.refused("ls gone", "no such file")
}

func TestCommandLine(t *testing.T) {
	f := setup(t)
	for line, want := range map[string]string{
		"cat a.txt":            "alpha\n",
		"  cat   a.txt a.txt ": "alpha\nalpha\n",
		"echo 'a  b' > c":      "'a b' > c\n",
		"":                     "",
	} {
		if got := f.run(line); got != want {
			t.Errorf("%s = %q, want %q", line, got, want)
		}
	}
	f.has("c", "")
	f.refused("nope", "no such command")
	f.refused("cat tree", "is a directory")
	f.refused("cat", "not enough")
}

func TestTouch(t *testing.T) {
	f := setup(t)
	p := filepath.Join(f.dir, "a.txt")
	old := time.Unix(1000000000, 0)
	if err := os.Chtimes(p, old, old); err != nil {
		t.Fatal(err)
	}
	f.ok("touch a.txt empty")
	f.has("a.txt", "alpha\n")
	if fi, err := os.Stat(p); err != nil || time.Since(fi.ModTime()) > time.Hour {
		t.Errorf("touch did not set the time: %v %v", fi.ModTime(), err)
	}
	if fi, err := os.Stat(filepath.Join(f.dir, "empty")); err != nil || fi.Size() != 0 {
		t.Errorf("touch did not make a file: %v", err)
	}
}

// typed runs the shell on keys and returns the screen it leaves.
func (f *fixture) typed(keys string) string {
	f.Helper()
	scr := term.New()
	f.sh = New(f.in, scr, f.dir)
	for _, b := range []byte(keys) {
		f.in <- b
	}
	close(f.in)
	done := make(chan bool)
	go func() { f.sh.Run(); close(done) }()
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		f.Fatal("the shell hangs")
	}
	var b strings.Builder
	for r := 0; r < term.Rows; r++ {
		var line strings.Builder
		for c := 0; c < term.Cols; c++ {
			ch := scr.Cell(r, c).Ch
			if ch == 0 {
				ch = ' '
			}
			line.WriteRune(ch)
		}
		b.WriteString(strings.TrimRight(line.String(), " ") + "\n")
	}
	return b.String()
}

func TestEditing(t *testing.T) {
	left := strings.Repeat("\x1b[D", 3)
	for name, c := range map[string]struct{ keys, file string }{
		"backspace":     {"touch abx\x7fc\r", "abc"},
		"insert":        {"touch abde" + left[:6] + "c\r", "abcde"},
		"home and end":  {"ouch a\x1b[Ht\x1b[Fb\r", "ab"},
		"delete":        {"xtouch abc\x1b[H\x1b[3~\r", "abc"},
		"history":       {"touch old\rrm old\r\x1b[A\x1b[A\r", "old"},
		"history down":  {"touch old\rtouch new\x1b[A\x1b[B\r", "new"},
		"kill":          {"junk\x15touch x\r", "x"},
		"word":          {"touch bad\x17c\r", "c"},
		"utf-8":         {"touch é\u00fc\x7f\r", "é"},
		"interrupt":     {"rm -r tree\x03touch x\r", "x"},
		"complete":      {"tou\tx\r", "x"},
		"complete path": {"cp tr\ton\t tree/three\r", "tree/three"},
		"long line":     {"echo " + strings.Repeat("y", 300) + "\x15touch x\r", "x"},
	} {
		t.Run(name, func(t *testing.T) {
			f := setup(t)
			f.typed(c.keys)
			if _, err := os.Stat(filepath.Join(f.dir, c.file)); err != nil {
				t.Error(err)
			}
			f.has("tree/one", "1")
		})
	}
}

// The edited line stays right on the screen when it wraps.
func TestLongLineOnScreen(t *testing.T) {
	f := setup(t)
	p := New(nil, nil, f.dir).prompt()
	n := 2*cols - len(p) // ends exactly at the last column
	scr := f.typed(strings.Repeat("z", n-1) + "\x1b[D\x1b[Dq")
	lines := strings.Split(scr, "\n")
	at := -1
	for i, l := range lines {
		if strings.HasPrefix(l, p) {
			at = i
		}
	}
	if at < 0 || lines[at] != p+strings.Repeat("z", cols-len(p)) ||
		lines[at+1] != strings.Repeat("z", cols-3)+"qzz" || lines[at+2] != "" {
		t.Errorf("screen:\n%s", scr)
	}
	if strings.Count(scr, p) != 1 {
		t.Errorf("the prompt is shown more than once:\n%s", scr)
	}
}

func TestMore(t *testing.T) {
	f := setup(t)
	var text strings.Builder
	for i := 1; i <= 60; i++ {
		text.WriteString("line " + string(rune('a'+i%26)) + "\n")
	}
	f.put("long", text.String())
	f.put("done", "finished\n")
	for keys, last := range map[string]int{"": 23, "\r": 24, " ": 46, "  ": 60} {
		f.in = make(chan byte, 100)
		scr := f.typed("more long\r" + keys)
		want := "line " + string(rune('a'+last%26)) + "\n" + f.sh.prompt()[:4]
		if !strings.Contains(scr, want) {
			t.Errorf("after keys %q line %d is not the last:\n%s", keys, last, scr)
		}
	}
	f.in = make(chan byte, 100)
	scr := f.typed("more long\rq" + "cat done\r")
	if strings.Contains(scr, "--More--") || !strings.Contains(scr, "\nfinished\n") {
		t.Errorf("q does not leave:\n%s", scr)
	}
}

func TestInterruptStopsACommand(t *testing.T) {
	f := setup(t)
	f.sh.Interrupt()
	f.refused("rm -r tree", "^C")
	f.has("tree/one", "1")
}

func TestEscapeKeyAlone(t *testing.T) {
	f := setup(t)
	f.in <- 0x1b
	if key, err := f.sh.readKey(); key != "\x1b" || err != nil {
		t.Errorf("readKey = %q, %v", key, err)
	}
}
