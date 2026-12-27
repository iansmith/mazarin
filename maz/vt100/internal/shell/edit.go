package shell

import (
	"errors"
	"fmt"
	"io"
	"path"
	"strings"
	"time"
	"unicode/utf8"
)

// errQuit ends a command early without a message.
var errQuit = errors.New("quit")

const escapeTime = 100 * time.Millisecond

func (s *Shell) prompt() string {
	p := []rune(clean(s.cwd))
	if len(p) > 40 {
		p = append([]rune("..."), p[len(p)-37:]...)
	}
	return string(p) + "$ "
}

func (s *Shell) readLine() (string, error) { return s.edit(s.prompt()) }

// editor is the line being typed. The prompt starts in the first column.
type editor struct {
	s      *Shell
	prompt string
	line   []rune
	pos    int
	row    int // the row of the cursor, from the row of the prompt
}

// redraw writes the prompt and the line again and places the cursor.
func (e *editor) redraw() {
	var b strings.Builder
	if e.row > 0 {
		fmt.Fprintf(&b, "\x1b[%dA", e.row)
	}
	b.WriteString("\r" + e.prompt + clean(string(e.line)))
	start := utf8.RuneCountInString(e.prompt)
	end, at := start+len(e.line), start+e.pos
	if end%cols == 0 && end > 0 {
		b.WriteString("\n") // the terminal has not wrapped yet
	}
	b.WriteString("\x1b[J")
	if up := end/cols - at/cols; up > 0 {
		fmt.Fprintf(&b, "\x1b[%dA", up)
	}
	b.WriteString("\r")
	if at%cols > 0 {
		fmt.Fprintf(&b, "\x1b[%dC", at%cols)
	}
	e.row = at / cols
	io.WriteString(e.s.screen, b.String())
}

func (e *editor) set(line string) {
	e.line = []rune(line)
	e.pos = len(e.line)
}

func (e *editor) insert(text string) {
	add := []rune(text)
	if len(e.line)+len(add) > maxLine {
		return
	}
	e.line = append(e.line[:e.pos:e.pos], append(add, e.line[e.pos:]...)...)
	e.pos += len(add)
}

// remove deletes the characters from a to b.
func (e *editor) remove(a, b int) {
	e.line = append(e.line[:a:a], e.line[b:]...)
	e.pos = a
}

// edit reads one line. It returns io.EOF when the input is closed.
func (s *Shell) edit(prompt string) (string, error) {
	e := &editor{s: s, prompt: prompt}
	hist, typed := len(s.hist), ""
	recall := func(to int) {
		if to < 0 || to > len(s.hist) {
			return
		}
		if hist == len(s.hist) {
			typed = string(e.line)
		}
		if hist = to; hist == len(s.hist) {
			e.set(typed)
		} else {
			e.set(s.hist[hist])
		}
	}
	e.redraw()
	for {
		key, err := s.readKey()
		if err != nil {
			return "", err
		}
		switch key {
		case "\r", "\n":
			e.pos = len(e.line)
			e.redraw()
			fmt.Fprint(s.screen, "\n")
			return string(e.line), nil
		case "\x03":
			e.pos = len(e.line)
			e.redraw()
			fmt.Fprint(s.screen, "^C\n")
			return "", errInterrupted
		case "\x7f", "\b":
			if e.pos > 0 {
				e.remove(e.pos-1, e.pos)
			}
		case "\x04", "\x1b[3~":
			if e.pos < len(e.line) {
				e.remove(e.pos, e.pos+1)
			}
		case "\x15": // Ctrl-U
			e.remove(0, e.pos)
		case "\x0b": // Ctrl-K
			e.remove(e.pos, len(e.line))
		case "\x17": // Ctrl-W
			a := e.pos
			for a > 0 && e.line[a-1] == ' ' {
				a--
			}
			for a > 0 && e.line[a-1] != ' ' {
				a--
			}
			e.remove(a, e.pos)
		case "\x0c": // Ctrl-L
			fmt.Fprint(s.screen, "\x1b[2J\x1b[H")
			e.row = 0
		case "\x01", "\x1b[H", "\x1bOH":
			e.pos = 0
		case "\x05", "\x1b[F", "\x1bOF":
			e.pos = len(e.line)
		case "\x02", "\x1b[D", "\x1bOD":
			e.pos = max(e.pos-1, 0)
		case "\x06", "\x1b[C", "\x1bOC":
			e.pos = min(e.pos+1, len(e.line))
		case "\x10", "\x1b[A", "\x1bOA":
			recall(hist - 1)
		case "\x0e", "\x1b[B", "\x1bOB":
			recall(hist + 1)
		case "\t":
			s.complete(e)
		default:
			if key[0] < 0x20 {
				continue
			}
			e.insert(key)
		}
		e.redraw()
	}
}

// readKey returns one character or the whole sequence of one special key.
func (s *Shell) readKey() (string, error) {
	b, ok := <-s.in
	if !ok {
		return "", io.EOF
	}
	key := []byte{b}
	next := func() bool {
		b, ok = <-s.in
		key = append(key, b)
		return ok
	}
	if b >= 0x80 {
		for !utf8.FullRune(key) {
			if !next() {
				return "", io.EOF
			}
		}
		return string(key), nil
	}
	if b != 0x1b {
		return string(key), nil
	}
	// The bytes of a special key come together, so a pause means that this is
	// the Escape key.
	select {
	case b, ok = <-s.in:
		if !ok {
			return "", io.EOF
		}
		key = append(key, b)
	case <-time.After(escapeTime):
		return string(key), nil
	}
	if b == 'O' {
		if !next() {
			return "", io.EOF
		}
	} else if b == '[' {
		for {
			if !next() {
				return "", io.EOF
			}
			if b >= 0x40 && b <= 0x7E {
				break
			}
		}
	}
	return string(key), nil
}

// complete finishes the command or path before the cursor. If more than one
// name fits and none of them adds a character, it lists them. It leaves out
// names with a space, which the shell cannot take.
func (s *Shell) complete(e *editor) {
	start := e.pos
	for start > 0 && e.line[start-1] != ' ' {
		start--
	}
	typed := string(e.line[start:e.pos])
	first := strings.TrimSpace(string(e.line[:start])) == ""

	var names []string
	prefix, dir := typed, ""
	if first && !strings.Contains(typed, "/") {
		names = commandNames()
	} else {
		if i := strings.LastIndexByte(typed, '/'); i >= 0 {
			dir, prefix = typed[:i+1], typed[i+1:]
		}
		names, _ = readDir(s.abs(dir)) // nothing to offer on an error
	}
	var fit []string
	for _, n := range names {
		if strings.HasPrefix(n, prefix) && (prefix != "" || n[0] != '.') && !strings.ContainsAny(n, " \t") {
			fit = append(fit, n)
		}
	}
	if len(fit) == 0 {
		return
	}
	common := fit[0]
	for _, n := range fit[1:] {
		for !strings.HasPrefix(n, common) {
			_, size := utf8.DecodeLastRuneInString(common)
			common = common[:len(common)-size]
		}
	}
	add := common[len(prefix):]
	if len(fit) == 1 {
		if !first && isDir(path.Join(s.abs(dir), common)) {
			add += "/"
		} else {
			add += " "
		}
	}
	if add != "" {
		e.insert(add)
		return
	}
	pos := e.pos
	e.pos = len(e.line)
	e.redraw()
	shown := make([]string, len(fit))
	for i, n := range fit {
		shown[i] = clean(n)
	}
	fmt.Fprintf(s.screen, "\n%s\n", strings.Join(shown, "  "))
	e.pos, e.row = pos, 0
}
