package crt

import (
	"bytes"
	"fmt"
	"image"
	"math/rand"
	"testing"

	"mazzy/maz/vt100/internal/term"
)

// Painting only what changed must give the same picture as painting it all.
func TestPaintPartial(t *testing.T) {
	housing := image.NewRGBA(image.Rect(0, 0, 1120, 972))
	rnd := rand.New(rand.NewSource(1))
	rnd.Read(housing.Pix)
	font := func(r rune, bold bool) *Glyph {
		g := &Glyph{}
		rand.New(rand.NewSource(int64(r))).Read(g[:])
		return g
	}
	pieces := []string{"a", "word ", "\r\n", "\x1b[7mrev\x1b[m", "\x1b[1;4mbold\x1b[m", "\x1b[5mblink\x1b[m",
		"\x1b[K", "\x1b[3L", "\x1b[2M", "\b\b", "\x1bM", "\x1b[?25l", "\x1b[?25h"}
	s, st := term.New(), State{TextOn: true}
	p := New(housing, image.Black, font, true)
	for i := 0; i < 60; i++ {
		for n := rnd.Intn(4); n >= 0; n-- {
			if rnd.Intn(4) == 0 {
				s.Write([]byte(fmt.Sprintf("\x1b[%d;%dH", 1+rnd.Intn(24), 1+rnd.Intn(80))))
			}
			s.Write([]byte(pieces[rnd.Intn(len(pieces))]))
		}
		st = State{Focused: rnd.Intn(3) > 0, CursorOn: rnd.Intn(2) > 0, TextOn: rnd.Intn(2) > 0}
		for r := 0; r < term.Rows; r++ {
			s.MarkRow(r)
		}
		before := bytes.Clone(p.Frame.Pix)
		changed := p.Paint(s, st)
		for y := 0; y < 972; y++ {
			for x := 0; x < 1120; x++ {
				at := p.Frame.PixOffset(x, y)
				if !image.Pt(x, y).In(changed) && !bytes.Equal(before[at:at+4], p.Frame.Pix[at:at+4]) {
					t.Fatalf("step %d: pixel %d,%d changed outside %v", i, x, y, changed)
				}
			}
		}
		for r := 0; r < term.Rows; r++ {
			s.MarkRow(r)
		}
		full := New(housing, image.Black, font, true)
		full.Paint(s, st)
		if !bytes.Equal(full.Frame.Pix, p.Frame.Pix) {
			t.Fatalf("step %d: the picture differs from a full one", i)
		}
	}
}
