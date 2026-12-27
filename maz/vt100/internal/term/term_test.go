package term

import (
	"strings"
	"testing"
)

func row(s *Screen, r int) string {
	var b strings.Builder
	for c := 0; c < Cols; c++ {
		ch := s.Cell(r, c).Ch
		if ch == 0 {
			ch = ' '
		}
		b.WriteRune(ch)
	}
	return strings.TrimRight(b.String(), " ")
}

func screen(in string) *Screen {
	s := New()
	s.Write([]byte(in))
	return s
}

func TestScreen(t *testing.T) {
	full := strings.Repeat("x", Cols)
	for _, c := range []struct {
		name, in string
		rows     map[int]string
		row, col int
	}{
		{"text", "ab\r\ncd", map[int]string{0: "ab", 1: "cd"}, 1, 2},
		{"tab", "a\tb", map[int]string{0: "a       b"}, 0, 9},
		{"last column holds the cursor", full, map[int]string{0: full, 1: ""}, 0, 79},
		{"then wraps", full + "y", map[int]string{0: full, 1: "y"}, 1, 1},
		{"no wrap mode", "\x1b[?7l" + full + "y", map[int]string{0: full[1:] + "y", 1: ""}, 0, 79},
		{"address", "\x1b[5;10Hq", map[int]string{4: "         q"}, 4, 10},
		{"address is held on the screen", "\x1b[99;999H", nil, 23, 79},
		{"moves", "\x1b[5;5H\x1b[2A\x1b[3C\x1b[B\x1b[D", nil, 3, 6},
		{"erase to end of line", "abcdef\x1b[3D\x1b[K", map[int]string{0: "abc"}, 0, 3},
		{"erase to end of screen", "ab\r\ncd\r\nef\x1b[2;2H\x1b[J", map[int]string{0: "ab", 1: "c", 2: ""}, 1, 1},
		{"erase screen", "ab\x1b[2J", map[int]string{0: ""}, 0, 2},
		{"scroll", "top\x1b[24;1Hend\r\nnew", map[int]string{0: "", 22: "end", 23: "new"}, 23, 3},
		{"region", "keep\x1b[2;3r\x1b[2;1Ha\r\nb\r\nc", map[int]string{0: "keep", 1: "b", 2: "c", 3: ""}, 2, 1},
		{"reverse index", "a\x1b[H\x1bMb", map[int]string{0: "b", 1: "a"}, 0, 1},
		{"line drawing", "\x1b(0lqk\x1b(Bl", map[int]string{0: "┌─┐l"}, 0, 4},
		{"shift out", "\x1b)0x\x0ex\x0fx", map[int]string{0: "x│x"}, 0, 3},
		{"utf-8", "é│", map[int]string{0: "é│"}, 0, 2},
		{"broken utf-8", "\xc3a\xff", map[int]string{0: "\ufffda\ufffd"}, 0, 3},
		{"unknown sequence is not shown", "\x1b[12;3xa\x1b[>1mb", map[int]string{0: "ab"}, 0, 2},
		{"save and restore", "ab\x1b7\x1b[9;9H\x1b8c", map[int]string{0: "abc"}, 0, 3},
		{"bad region is ignored", "\x1b[5;5r\x1b[30;40rz", map[int]string{0: "z"}, 0, 1},
	} {
		s := screen(c.in)
		for r, want := range c.rows {
			if got := row(s, r); got != want {
				t.Errorf("%s: row %d = %q, want %q", c.name, r, got, want)
			}
		}
		if r, col, _ := s.Cursor(); r != c.row || col != c.col {
			t.Errorf("%s: cursor %d,%d, want %d,%d", c.name, r, col, c.row, c.col)
		}
	}
}

func TestAttributes(t *testing.T) {
	s := screen("\x1b[1;4ma\x1b[7mb\x1b[mc")
	for i, want := range []Attr{Bold | Underline, Bold | Underline | Reverse, 0} {
		if got := s.Cell(0, i).Attr; got != want {
			t.Errorf("cell %d has attributes %b, want %b", i, got, want)
		}
	}
}

func TestReplies(t *testing.T) {
	s := New()
	var got string
	s.Reply = func(a string) { got += a }
	s.Write([]byte("\x1b[3;12H\x1b[6n\x1b[5n\x1b[c"))
	if want := "\x1b[3;12R\x1b[0n\x1b[?1;2c"; got != want {
		t.Errorf("replies %q, want %q", got, want)
	}
}

func TestDirtyRows(t *testing.T) {
	s := New()
	s.TakeDirty()
	s.Write([]byte("\x1b[4;1Hx"))
	d := s.TakeDirty()
	for r := range d {
		if want := r == 0 || r == 3; d[r] != want {
			t.Errorf("row %d dirty = %v, want %v", r, d[r], want)
		}
	}
}

// No input may stop the terminal: a user can cat any file.
func FuzzWrite(f *testing.F) {
	f.Add([]byte("\x1b[24;80Hx\x1b[1;1r\x1bM\x1b[?6h\x1b[99;99H\n"))
	f.Add([]byte("\x1b[10;20r\x1b[?6h\x1bD\x1bM\xe2\x94\x1b#8"))
	f.Fuzz(func(t *testing.T, p []byte) { New().Write(p) })
}
