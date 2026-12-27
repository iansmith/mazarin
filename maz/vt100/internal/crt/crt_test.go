package crt

import (
	"image"
	"image/color"
	"image/draw"
	"image/png"
	"os"
	"testing"

	"golang.org/x/image/font"
	"golang.org/x/image/font/opentype"
	"golang.org/x/image/math/fixed"

	"mazzy/maz/vt100/internal/term"
)

var on = State{Focused: true, CursorOn: true, TextOn: true}

// solid is a font whose characters fill their cell.
func solid(rune, bool) *Glyph {
	g := &Glyph{}
	for i := range g {
		g[i] = 255
	}
	return g
}

func black() image.Image {
	m := image.NewRGBA(image.Rect(0, 0, 1120, 972))
	draw.Draw(m, m.Rect, image.Black, image.Point{}, draw.Src)
	return m
}

func paint(in string, st State) *Painter {
	p, s := New(black(), color.Black, solid, false), term.New()
	s.Write([]byte(in))
	p.Paint(s, st)
	return p
}

// at is the middle of a cell, on a line that no scan line darkens.
func (p *Painter) at(row, col int) color.RGBA {
	return p.Frame.RGBAAt(TextX+col*CellW+CellW/2, TextY+row*CellH+CellH/2+1)
}

func TestPaint(t *testing.T) {
	green := color.RGBA{0x41, 0xF0, 0x7C, 255}
	p := paint("x\x1b[1my\x1b[m \x1b[7m \x1b[m\x1b[5mz", on)
	for col, want := range []color.RGBA{green, {0xB4, 0xFF, 0xC8, 255}, {}, green, green, green} {
		if want.A != 0 && p.at(0, col) != want {
			t.Errorf("cell %d is %v, want %v", col, p.at(0, col), want)
		}
	}
	if c := p.at(5, 40); c != (color.RGBA{0, 0, 0, 255}) {
		t.Errorf("an unlit cell is %v", c)
	}
	off := paint("\x1b[5mz", State{Focused: true})
	if off.at(0, 0).G > 40 || off.at(0, 1).G > 40 {
		t.Errorf("blinking text %v and cursor %v are lit in the dark half", off.at(0, 0), off.at(0, 1))
	}
}

func TestSwapRB(t *testing.T) {
	p, s := New(black(), color.Black, solid, true), term.New()
	s.Write([]byte("x"))
	p.Paint(s, on)
	if c := p.at(0, 0); c.R != 0x7C || c.B != 0x41 {
		t.Errorf("pixel %v is not in BGRA order", c)
	}
}

// A partial repaint must give the same pixels as a full one: the glow reaches
// into the rows next to a changed one.
func TestPartialPaintEqualsFull(t *testing.T) {
	p, s := New(black(), color.Black, solid, false), term.New()
	for _, in := range []string{"a\r\nbcd\r\ne", "\x1b[2;1H\x1b[K", "\x1b[2;3Hq\x1b[24;80Hz", "\x1b[1;1H\x1b[J"} {
		s.Write([]byte(in))
		p.Paint(s, on)
		full := New(black(), color.Black, solid, false)
		s.MarkAll()
		full.Paint(s, on)
		if string(full.Frame.Pix) != string(p.Frame.Pix) {
			t.Fatalf("after %q the partial paint differs", in)
		}
	}
}

func TestGraphicsJoin(t *testing.T) {
	edges := func(r rune) (left, right, top, bottom bool) {
		g := graphic(r)
		return g[12*CellW] > 0, g[12*CellW+CellW-1] > 0, g[5] > 0, g[(CellH-1)*CellW+5] > 0
	}
	if l, r, tp, b := edges('┼'); !(l && r && tp && b) {
		t.Error("┼ does not reach all edges")
	}
	if l, r, tp, b := edges('┌'); l || !r || tp || !b {
		t.Error("┌ reaches the wrong edges")
	}
}

// With VT100_PNG set, this writes a picture of a session with the real font.
func TestPicture(t *testing.T) {
	out := os.Getenv("VT100_PNG")
	if out == "" {
		t.Skip("VT100_PNG is not set")
	}
	f, err := os.Open("../../case.png")
	if err != nil {
		t.Fatal(err)
	}
	housing, err := png.Decode(f)
	if err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile("../../../linux/AtkinsonHyperlegibleMono-Regular.otf")
	if err != nil {
		t.Fatal(err)
	}
	parsed, err := opentype.Parse(data)
	if err != nil {
		t.Fatal(err)
	}
	face, err := opentype.NewFace(parsed, &opentype.FaceOptions{Size: FontSize, DPI: 72})
	if err != nil {
		t.Fatal(err)
	}
	p := New(housing, color.Gray{0xC0}, func(r rune, _ bool) *Glyph {
		m := image.NewAlpha(image.Rect(0, 0, CellW, CellH))
		d := font.Drawer{Dst: m, Src: image.Opaque, Face: face, Dot: fixed.P(0, Baseline)}
		d.DrawString(string(r))
		return (*Glyph)(m.Pix)
	}, false)
	s := term.New()
	s.Write([]byte("/tmp$ ls -l\r\nnotes.txt \x1b[1mbold\x1b[m \x1b[7m reverse \x1b[m \x1b[4munder\x1b[m\r\n\x1b(0lqqwqqk\r\nx  xaax\r\nmqqvqqj`\x1b(B\r\n/tmp$ "))
	p.Paint(s, on)
	w, err := os.Create(out)
	if err != nil {
		t.Fatal(err)
	}
	if err := png.Encode(w, p.Frame); err != nil {
		t.Fatal(err)
	}
	w.Close()
}

func BenchmarkFullPaint(b *testing.B) {
	p, s := New(black(), color.Black, solid, false), term.New()
	for i := 0; i < b.N; i++ {
		p.shown = [term.Rows][term.Cols]look{}
		s.MarkAll()
		p.Paint(s, on)
	}
}
