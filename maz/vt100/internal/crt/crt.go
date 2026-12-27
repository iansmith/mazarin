// Package crt paints the screen of the terminal as green phosphor on the
// picture of the VT100.
package crt

import (
	"image"
	"image/color"
	"image/draw"
	"runtime"

	"mazzy/maz/vt100/internal/term"
)

// The text area in the picture of the case. design/vt100/gen.py draws the
// picture around the same numbers.
const (
	CellW, CellH = 12, 24
	TextX, TextY = 80, 88
	TextW, TextH = term.Cols * CellW, term.Rows * CellH
	Baseline     = 18 // from the top of a cell
	FontSize     = 18

	halo   = 6 // how far the glow reaches, in pixels
	planeW = TextW + 2*halo
	planeH = TextH + 2*halo
)

var (
	phosphor = [3]int{0x41, 0xF0, 0x7C}
	hot      = [3]int{0xB4, 0xFF, 0xC8} // bold characters
)

// Glyph is the coverage of one character cell, 0 to 255 per pixel.
type Glyph [CellW * CellH]uint8

// GlyphFunc draws one character of the font.
type GlyphFunc func(r rune, bold bool) *Glyph

type glyphKey struct {
	r    rune
	bold bool
}

// Painter holds the picture. Frame is what the window shows.
type Painter struct {
	Frame *image.RGBA

	glass  []uint8 // the unlit text area with its margin, 4 bytes per pixel
	plane  []uint8 // the light of each pixel of that area
	tmp    []uint8
	glow   []uint8
	font   GlyphFunc
	glyphs map[glyphKey]*Glyph
	shown  [term.Rows][term.Cols]look // what the frame shows
	swapRB bool
}

// New prepares the picture of the case, which must show an unlit screen.
// The corners, where the case is transparent, get the color behind. swapRB
// makes a frame in BGRA order, the order of a mazzy window.
func New(housing image.Image, behind color.Color, font GlyphFunc, swapRB bool) *Painter {
	b := housing.Bounds()
	p := &Painter{
		Frame:  image.NewRGBA(image.Rect(0, 0, b.Dx(), b.Dy())),
		glass:  make([]uint8, planeW*planeH*4),
		plane:  make([]uint8, planeW*planeH),
		tmp:    make([]uint8, planeW*planeH),
		glow:   make([]uint8, planeW*planeH),
		font:   font,
		glyphs: map[glyphKey]*Glyph{},
		swapRB: swapRB,
	}
	draw.Draw(p.Frame, p.Frame.Rect, image.NewUniform(behind), image.Point{}, draw.Src)
	draw.Draw(p.Frame, p.Frame.Rect, housing, b.Min, draw.Over)
	if swapRB {
		for i := 0; i < len(p.Frame.Pix); i += 4 {
			p.Frame.Pix[i], p.Frame.Pix[i+2] = p.Frame.Pix[i+2], p.Frame.Pix[i]
		}
	}
	for y := 0; y < planeH; y++ {
		copy(p.glass[y*planeW*4:(y+1)*planeW*4], p.Frame.Pix[p.frameOffset(y):])
	}
	return p
}

func (p *Painter) frameOffset(y int) int {
	return p.Frame.PixOffset(TextX-halo, TextY-halo+y)
}

// State is what the picture shows besides the text.
type State struct {
	Focused  bool // the cursor is a block; otherwise an outline
	CursorOn bool // the cursor is in the lit half of its blink
	TextOn   bool // blinking characters are in the lit half
}

// look is all that decides how one cell is painted.
type look struct {
	cell            term.Cell
	invert, outline bool
	dark            bool // the cell blinks and is in its dark half
	painted         bool
}

// Paint draws the changed cells again and returns the part of the frame that
// changed. It lets other goroutines run now and then: painting is slow on an
// emulated machine, and a program there has only one processor.
func (p *Painter) Paint(s *term.Screen, st State) image.Rectangle {
	dirty := s.TakeDirty()
	var from, to [term.Rows]int // the changed columns of each row
	for r := range dirty {
		if dirty[r] {
			from[r], to[r] = p.lightRow(s, r, st)
		}
	}
	var changed image.Rectangle
	for r := 0; r < term.Rows; r++ {
		if from[r] == to[r] {
			continue
		}
		first, c0, c1 := r, from[r], to[r]
		for ; r < term.Rows && from[r] != to[r]; r++ {
			c0, c1 = min(c0, from[r]), max(c1, to[r])
		}
		area := image.Rect(c0*CellW, first*CellH, c1*CellW+2*halo, r*CellH+2*halo)
		for y := area.Min.Y; y < area.Max.Y; y += CellH {
			strip := area
			strip.Min.Y, strip.Max.Y = y, min(y+CellH, area.Max.Y)
			p.develop(s, strip)
			runtime.Gosched()
		}
		changed = changed.Union(area.Add(image.Pt(TextX-halo, TextY-halo)))
	}
	return changed
}

// lightRow sets the light of the cells of one row that look different now.
// They are all in the columns from to to; from == to means none.
func (p *Painter) lightRow(s *term.Screen, row int, st State) (from, to int) {
	curRow, curCol, visible := s.Cursor()
	for col := 0; col < term.Cols; col++ {
		c := s.Cell(row, col)
		l := look{
			cell:    c,
			invert:  c.Attr&term.Reverse != 0,
			dark:    c.Attr&term.Blink != 0 && !st.TextOn,
			painted: true,
		}
		if visible && row == curRow && col == curCol {
			if !st.Focused {
				l.outline = true
			} else if st.CursorOn {
				l.invert = !l.invert
			}
		}
		if p.shown[row][col] == l {
			continue
		}
		p.shown[row][col] = l
		if from == to {
			from = col
		}
		to = col + 1
		p.lightCell(row, col, l)
	}
	return from, to
}

func (p *Painter) lightCell(row, col int, l look) {
	var g Glyph
	if l.cell.Ch > ' ' && !l.dark {
		g = *p.glyph(l.cell.Ch, l.cell.Attr&term.Bold != 0)
	}
	if l.cell.Attr&term.Underline != 0 {
		for i := 21 * CellW; i < 23*CellW; i++ {
			g[i] = 255
		}
	}
	if l.outline {
		outline(&g)
	}
	if l.invert {
		for i := range g {
			g[i] = 255 - g[i]
		}
	}
	at := (halo+row*CellH)*planeW + halo + col*CellW
	for y := 0; y < CellH; y++ {
		copy(p.plane[at+y*planeW:], g[y*CellW:(y+1)*CellW])
	}
}

func outline(g *Glyph) {
	for x := 0; x < CellW; x++ {
		g[x], g[(CellH-1)*CellW+x] = 255, 255
	}
	for y := 0; y < CellH; y++ {
		g[y*CellW], g[y*CellW+CellW-1] = 255, 255
	}
}

func (p *Painter) glyph(r rune, bold bool) *Glyph {
	k := glyphKey{r, bold}
	g := p.glyphs[k]
	if g == nil {
		if g = graphic(r); g == nil {
			g = p.font(r, bold)
		}
		p.glyphs[k] = g
	}
	return g
}

// develop turns the light of a part of the plane into pixels.
func (p *Painter) develop(s *term.Screen, area image.Rectangle) {
	p.blur(area)
	for y := area.Min.Y; y < area.Max.Y; y++ {
		out := p.Frame.Pix[p.frameOffset(y):]
		base := p.glass[y*planeW*4:]
		lit, glow := p.plane[y*planeW:], p.glow[y*planeW:]
		dim := 256
		if (TextY-halo+y)%2 == 0 {
			dim = 223 // a scan line
		}
		row := (y - halo) / CellH
		text := y >= halo && row < term.Rows
		for x := area.Min.X; x < area.Max.X; x++ {
			i := x * 4
			if lit[x]|glow[x] == 0 {
				copy(out[i:i+4], base[i:i+4])
				continue
			}
			ink := &phosphor
			cov := int(lit[x])
			if cov > 0 {
				if s.Cell(row, (x-halo)/CellW).Attr&term.Bold != 0 {
					ink = &hot
				}
			}
			halation := int(glow[x]) * 3 / 5
			if text && x >= halo && x < halo+TextW && p.shown[row][(x-halo)/CellW].invert {
				halation = 0 // it would drown the dark character
			}
			for c := 0; c < 3; c++ {
				j := c
				if p.swapRB {
					j = 2 - c
				}
				v := int(base[i+j])
				v += (phosphor[c]*dim>>8 - v) * halation / 255
				v += (ink[c]*dim>>8 - v) * cov / 255
				out[i+j] = uint8(v)
			}
			out[i+3] = 255
		}
	}
}

// blur sets the glow of a part of the plane: the light, spread by two box
// filters of 5 pixels in each direction. Each filter needs 2 pixels around
// its result, so it starts with 4 more on every side.
func (p *Painter) blur(area image.Rectangle) {
	area = area.Inset(-4).Intersect(image.Rect(0, 0, planeW, planeH))
	w, h := area.Dx(), area.Dy()
	for y := area.Min.Y; y < area.Max.Y; y++ {
		at := y*planeW + area.Min.X
		box(p.tmp[at:], p.plane[at:], 1, w)
		box(p.glow[at:], p.tmp[at:], 1, w)
	}
	for x := area.Min.X; x < area.Max.X; x++ {
		at := area.Min.Y*planeW + x
		box(p.tmp[at:], p.glow[at:], planeW, h)
		box(p.glow[at:], p.tmp[at:], planeW, h)
	}
}

// box averages 5 neighbors over n values that are step apart.
func box(dst, src []uint8, step, n int) {
	sum := int(src[0]) + int(src[step])
	for i := 0; i < n; i++ {
		if i+2 < n {
			sum += int(src[(i+2)*step])
		}
		if i >= 3 {
			sum -= int(src[(i-3)*step])
		}
		dst[i*step] = uint8(sum / 5)
	}
}

// graphic draws the characters that must fill their cell to join, which no
// font can promise. It returns nil for all others.
func graphic(r rune) *Glyph {
	const (
		up = 1 << iota
		down
		left
		right
	)
	g := &Glyph{}
	fill := func(x0, y0, x1, y1 int) {
		for y := y0; y < y1; y++ {
			for x := x0; x < x1; x++ {
				g[y*CellW+x] = 255
			}
		}
	}
	arms := map[rune]int{
		'─': left | right, '│': up | down, '┌': down | right, '┐': down | left,
		'└': up | right, '┘': up | left, '├': up | down | right, '┤': up | down | left,
		'┬': left | right | down, '┴': left | right | up, '┼': up | down | left | right,
	}[r]
	if arms != 0 {
		if arms&up != 0 {
			fill(5, 0, 7, 13)
		}
		if arms&down != 0 {
			fill(5, 11, 7, CellH)
		}
		if arms&left != 0 {
			fill(0, 11, 7, 13)
		}
		if arms&right != 0 {
			fill(5, 11, CellW, 13)
		}
		return g
	}
	switch r {
	case '⎺':
		fill(0, 1, CellW, 3)
	case '⎻':
		fill(0, 6, CellW, 8)
	case '⎼':
		fill(0, 16, CellW, 18)
	case '⎽':
		fill(0, 21, CellW, 23)
	case '█':
		fill(0, 0, CellW, CellH)
	case '▒':
		for y := 0; y < CellH; y += 2 {
			for x := y % 4; x < CellW; x += 4 {
				fill(x, y, x+2, y+2)
			}
		}
	case '◆':
		for d := 0; d < 6; d++ {
			fill(5-d, 6+d, 7+d, 7+d)
			fill(5-d, 17-d, 7+d, 18-d)
		}
	default:
		return nil
	}
	return g
}
