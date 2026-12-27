// Package term is the screen of a VT100: a grid of 80 by 24 cells and the
// control sequences that change it. It draws nothing.
package term

import "unicode/utf8"

// Cols and Rows are the size of the screen in characters.
const (
	Cols = 80
	Rows = 24
)

// Attr is the set of video attributes of a cell.
type Attr uint8

const (
	Bold Attr = 1 << iota
	Underline
	Blink
	Reverse
)

// Cell is one character position. The zero Cell is blank.
type Cell struct {
	Ch   rune
	Attr Attr
}

type cursor struct {
	row, col int
	wrap     bool // the last column was written; the next character wraps
	attr     Attr
	graphics [2]bool // G0 and G1: special graphics instead of ASCII
	shift    int     // 0 after SI, 1 after SO
	origin   bool
}

type parseState uint8

const (
	ground parseState = iota
	escape
	escapeInter // ESC and an intermediate character
	csi
)

// Screen is the state of the terminal. It is not safe for concurrent use.
type Screen struct {
	cells       [Rows][Cols]Cell
	dirty       [Rows]bool
	cur, saved  cursor
	top, bottom int // scrolling region, inclusive
	tabs        [Cols]bool
	autowrap    bool
	hideCursor  bool

	// AppCursor is set while the arrow keys send ESC O x, not ESC [ x.
	AppCursor bool
	// Reply receives the answers to status requests. It may be nil.
	Reply func(string)

	state   parseState
	inter   byte
	private bool
	params  []int
	partial []byte // the start of a UTF-8 sequence
}

// New returns a cleared screen.
func New() *Screen {
	s := &Screen{}
	s.reset()
	return s
}

func (s *Screen) reset() {
	reply := s.Reply
	*s = Screen{bottom: Rows - 1, autowrap: true, Reply: reply}
	for i := 8; i < Cols; i += 8 {
		s.tabs[i] = true
	}
	s.MarkAll()
}

// Cell returns the cell at row and col.
func (s *Screen) Cell(row, col int) Cell { return s.cells[row][col] }

// Cursor returns the cursor position and whether it is shown.
func (s *Screen) Cursor() (row, col int, visible bool) {
	return s.cur.row, s.cur.col, !s.hideCursor
}

// MarkAll notes that every row must be drawn again.
func (s *Screen) MarkAll() {
	for r := range s.dirty {
		s.dirty[r] = true
	}
}

// MarkRow notes that one row must be drawn again.
func (s *Screen) MarkRow(r int) { s.dirty[r] = true }

// TakeDirty returns the rows changed since the last call.
func (s *Screen) TakeDirty() [Rows]bool {
	d := s.dirty
	s.dirty = [Rows]bool{}
	return d
}

// Write feeds output of a program to the terminal. It never fails.
func (s *Screen) Write(p []byte) (int, error) {
	s.dirty[s.cur.row] = true // the cursor leaves this row, or the row changes
	for _, b := range p {
		s.put(b)
	}
	s.dirty[s.cur.row] = true
	return len(p), nil
}

func (s *Screen) put(b byte) {
	if len(s.partial) > 0 {
		if b&0xC0 == 0x80 {
			s.partial = append(s.partial, b)
			if utf8.FullRune(s.partial) {
				r, _ := utf8.DecodeRune(s.partial)
				s.partial = s.partial[:0]
				s.print(r)
			}
			return
		}
		s.partial = s.partial[:0]
		s.print(utf8.RuneError)
	}
	// Control characters act even inside a sequence, as on the VT100.
	if b < 0x20 || b == 0x7F {
		s.control(b)
		return
	}
	switch s.state {
	case escape:
		s.escape(b)
	case escapeInter:
		s.state = ground
		if s.inter == '(' || s.inter == ')' {
			s.cur.graphics[s.inter-'('] = b == '0'
		} else if s.inter == '#' && b == '8' {
			s.alignment()
		}
	case csi:
		s.csi(b)
	default:
		if b < 0x80 {
			s.print(rune(b))
		} else if utf8.RuneStart(b) && b >= 0xC2 && b <= 0xF4 {
			s.partial = append(s.partial, b)
		} else {
			s.print(utf8.RuneError)
		}
	}
}

func (s *Screen) control(b byte) {
	switch b {
	case '\b':
		s.moveTo(s.cur.row, s.cur.col-1)
	case '\t':
		c := s.cur.col + 1
		for c < Cols-1 && !s.tabs[c] {
			c++
		}
		s.moveTo(s.cur.row, c)
	case '\n', '\v', '\f':
		s.lineFeed()
	case '\r':
		s.moveTo(s.cur.row, 0)
	case 0x0E:
		s.cur.shift = 1
	case 0x0F:
		s.cur.shift = 0
	case 0x18, 0x1A: // CAN, SUB
		s.state = ground
	case 0x1B:
		s.state = escape
	}
}

// moveTo places the cursor, held inside the screen.
func (s *Screen) moveTo(row, col int) {
	s.dirty[s.cur.row] = true
	s.cur.row = min(max(row, 0), Rows-1)
	s.cur.col = min(max(col, 0), Cols-1)
	s.cur.wrap = false
	s.dirty[s.cur.row] = true
}

func (s *Screen) lineFeed() {
	switch s.cur.row {
	case s.bottom:
		s.scroll(s.top, 1)
	case Rows - 1:
	default:
		s.moveTo(s.cur.row+1, s.cur.col)
	}
	s.cur.wrap = false
}

func (s *Screen) reverseLineFeed() {
	switch s.cur.row {
	case s.top:
		s.scroll(s.top, -1)
	case 0:
	default:
		s.moveTo(s.cur.row-1, s.cur.col)
	}
	s.cur.wrap = false
}

// scroll moves the rows from top to the end of the region up by one (n = 1)
// or down by one (n = -1).
func (s *Screen) scroll(top, n int) {
	if n > 0 {
		copy(s.cells[top:s.bottom], s.cells[top+1:s.bottom+1])
		s.cells[s.bottom] = [Cols]Cell{}
	} else {
		copy(s.cells[top+1:s.bottom+1], s.cells[top:s.bottom])
		s.cells[top] = [Cols]Cell{}
	}
	for r := top; r <= s.bottom; r++ {
		s.dirty[r] = true
	}
}

func (s *Screen) print(r rune) {
	if s.cur.wrap && s.autowrap {
		s.moveTo(s.cur.row, 0)
		s.lineFeed()
	}
	if s.cur.graphics[s.cur.shift] && r >= '_' && r <= '~' {
		r = specialGraphics[r-'_']
	}
	s.cells[s.cur.row][s.cur.col] = Cell{Ch: r, Attr: s.cur.attr}
	s.dirty[s.cur.row] = true
	if s.cur.col == Cols-1 {
		s.cur.wrap = true
	} else {
		s.cur.col++
	}
}

// specialGraphics is what the characters '_' to '~' show in the special
// graphics set.
var specialGraphics = [...]rune{
	' ', '◆', '▒', '␉', '␌', '␍', '␊', '°', '±', '␤', '␋', '┘', '┐', '┌', '└', '┼',
	'⎺', '⎻', '─', '⎼', '⎽', '├', '┤', '┴', '┬', '│', '≤', '≥', 'π', '≠', '£', '·',
}

func (s *Screen) escape(b byte) {
	s.state = ground
	switch b {
	case '[':
		s.state, s.private, s.params = csi, false, append(s.params[:0], 0)
	case '(', ')', '#', '*', '+', ' ':
		s.state, s.inter = escapeInter, b
	case '7':
		s.saved = s.cur
	case '8':
		s.dirty[s.cur.row] = true
		s.cur = s.saved
		s.dirty[s.cur.row] = true
	case 'D':
		s.lineFeed()
	case 'E':
		s.moveTo(s.cur.row, 0)
		s.lineFeed()
	case 'M':
		s.reverseLineFeed()
	case 'H':
		s.tabs[s.cur.col] = true
	case 'Z':
		s.reply("\x1b[?1;2c")
	case 'c':
		s.reset()
	}
}

func (s *Screen) reply(a string) {
	if s.Reply != nil {
		s.Reply(a)
	}
}

// alignment fills the screen with E (DECALN).
func (s *Screen) alignment() {
	for r := range s.cells {
		for c := range s.cells[r] {
			s.cells[r][c] = Cell{Ch: 'E'}
		}
	}
	s.MarkAll()
}

const (
	maxParams = 16
	maxParam  = 9999
)

func (s *Screen) csi(b byte) {
	switch {
	case b >= '0' && b <= '9':
		p := &s.params[len(s.params)-1]
		*p = min(*p*10+int(b-'0'), maxParam)
	case b == ';':
		if len(s.params) < maxParams {
			s.params = append(s.params, 0)
		}
	case b == '?':
		s.private = true
	case b >= 0x40:
		s.state = ground
		s.command(b)
	}
}

// arg returns parameter i, where 0 and an absent one stand for def.
func (s *Screen) arg(i, def int) int {
	if i < len(s.params) && s.params[i] != 0 {
		return s.params[i]
	}
	return def
}

func (s *Screen) command(b byte) {
	if s.private {
		if b == 'h' || b == 'l' {
			for _, p := range s.params {
				s.setMode(p, b == 'h')
			}
		}
		return
	}
	row, col := s.cur.row, s.cur.col
	switch b {
	case 'A', 'B': // stops at the margin when it starts inside the region
		n := s.arg(0, 1)
		if b == 'A' {
			limit := 0
			if row >= s.top {
				limit = s.top
			}
			s.moveTo(max(row-n, limit), col)
		} else {
			limit := Rows - 1
			if row <= s.bottom {
				limit = s.bottom
			}
			s.moveTo(min(row+n, limit), col)
		}
	case 'C':
		s.moveTo(row, col+s.arg(0, 1))
	case 'D':
		s.moveTo(row, col-s.arg(0, 1))
	case 'H', 'f':
		s.position(s.arg(0, 1)-1, s.arg(1, 1)-1)
	case 'J':
		switch s.arg(0, 0) {
		case 0:
			s.erase(row, col, Rows-1, Cols-1)
		case 1:
			s.erase(0, 0, row, col)
		case 2:
			s.erase(0, 0, Rows-1, Cols-1)
		}
	case 'K':
		switch s.arg(0, 0) {
		case 0:
			s.erase(row, col, row, Cols-1)
		case 1:
			s.erase(row, 0, row, col)
		case 2:
			s.erase(row, 0, row, Cols-1)
		}
	case 'm':
		for _, p := range s.params {
			switch p {
			case 0:
				s.cur.attr = 0
			case 1:
				s.cur.attr |= Bold
			case 4:
				s.cur.attr |= Underline
			case 5:
				s.cur.attr |= Blink
			case 7:
				s.cur.attr |= Reverse
			}
		}
	case 'r':
		top, bottom := s.arg(0, 1)-1, min(s.arg(1, Rows), Rows)-1
		if top < bottom {
			s.top, s.bottom = top, bottom
			s.position(0, 0)
		}
	case 'g':
		if s.arg(0, 0) == 0 {
			s.tabs[col] = false
		} else if s.arg(0, 0) == 3 {
			s.tabs = [Cols]bool{}
		}
	case 'c':
		s.reply("\x1b[?1;2c")
	case 'n':
		if s.arg(0, 0) == 5 {
			s.reply("\x1b[0n")
		} else if s.arg(0, 0) == 6 {
			if s.cur.origin {
				row -= s.top
			}
			s.reply("\x1b[" + itoa(row+1) + ";" + itoa(col+1) + "R")
		}
	}
}

func itoa(n int) string {
	if n >= 10 {
		return itoa(n/10) + string(rune('0'+n%10))
	}
	return string(rune('0' + n))
}

// position moves the cursor to an address, which counts from the scrolling
// region in origin mode.
func (s *Screen) position(row, col int) {
	if s.cur.origin {
		row = min(row+s.top, s.bottom)
	}
	s.moveTo(row, col)
}

func (s *Screen) setMode(p int, on bool) {
	switch p {
	case 1:
		s.AppCursor = on
	case 6:
		s.cur.origin = on
		s.position(0, 0)
	case 7:
		s.autowrap = on
	case 25:
		s.hideCursor = !on
		s.dirty[s.cur.row] = true
	}
}

// erase blanks the cells from one position to another, both included.
func (s *Screen) erase(r0, c0, r1, c1 int) {
	for r := r0; r <= r1; r++ {
		from, to := 0, Cols-1
		if r == r0 {
			from = c0
		}
		if r == r1 {
			to = c1
		}
		clear(s.cells[r][from : to+1])
		s.dirty[r] = true
	}
	s.cur.wrap = false
}
