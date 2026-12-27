package std

import (
	"bytes"
	"fmt"
	"image"
	"image/color"
	"math/rand"
	"testing"

	"mazarin/textshape"
	"mazzy/mazarin/mancini"
	"mazzy/mazarin/mancini/impl"
	"mazzy/mazarin/mancini/theme"
)

// testConsole makes the console of the Linux Console window, 80x12, without
// its layout, which needs the kernel. It paints into the picture.
func testConsole() (*Console, *image.RGBA) {
	const size, cols, rows = 22, 80, 12
	fonts := &mancini.FontConfig{FontRegular: "AtkinsonHyperlegibleMono-Regular.otf"}
	pal := theme.NewDefaultPalette()
	c := &Console{charW: 14, lineH: size, cols: cols, rows: rows, maxBuf: 200,
		pal: pal, bgColor: pal.SurfaceTint(), fgColor: pal.Text()}
	for range rows {
		c.lines = append(c.lines, &consoleLine{textFace: impl.NewLatinTextFace(fonts, false, size,
			mancini.TextAlignmentParams{HAlign: mancini.HAlignLeft, VAlign: mancini.VAlignCenter})})
	}
	img := image.NewRGBA(image.Rect(0, 0, 1160, 400))
	dc := mancini.NewDrawContextForImage(img, textshape.NewDirectGlyphProvider("../../../maz/linux"))
	dc.Translate(14, 60)
	c.paint(dc, 3, 40, cols*14, rows*size)
	return c, img
}

func (c *Console) print(s string, fd byte) {
	for _, b := range []byte(s) {
		c.HandleByte(b, fd)
	}
}

// TestConsoleRepaint checks that Repaint gives the picture that a full Draw
// of the same content gives, and leaves the rest of the window alone.
func TestConsoleRepaint(t *testing.T) {
	r := rand.New(rand.NewSource(1))
	text := []string{"|{[(Ajgy_,;)]}|", "ls -l", "", "same", "same", "\u00c5\u00c9\u0178 $@%", "x"}
	part, got := testConsole()
	full, want := testConsole()
	if bytes.Count(got.Pix, []byte{0}) == len(got.Pix) {
		t.Fatal("nothing was painted")
	}
	mark := color.RGBA{9, 8, 7, 255}
	outside := []image.Point{{16, 200}, {17 + 1120, 200}, {200, 99}, {200, 100 + 264}}
	for _, p := range outside {
		got.SetRGBA(p.X, p.Y, mark)
	}
	area := image.Rect(17, 100, 17+1120, 100+264)
	for step := range 300 {
		for range r.Intn(4) * r.Intn(5) {
			s, fd := text[r.Intn(len(text))], byte(1+r.Intn(2))
			if r.Intn(5) > 0 {
				s += "\n"
			}
			part.print(s, fd)
			full.print(s, fd)
		}
		if !part.Repaint() {
			t.Fatal("Repaint did nothing after a Draw")
		}
		full.paint(full.dc, full.x, full.y, full.w, 264)
		for y := area.Min.Y; y < area.Max.Y; y++ {
			a, b := got.PixOffset(area.Min.X, y), got.PixOffset(area.Max.X, y)
			if !bytes.Equal(got.Pix[a:b], want.Pix[a:b]) {
				t.Fatalf("step %d: row %d, pixel line %d differs from a full draw", step, (y-area.Min.Y)/22, (y-area.Min.Y)%22)
			}
		}
	}
	for _, p := range outside {
		if got.RGBAAt(p.X, p.Y) != mark {
			t.Errorf("Repaint changed the pixel at %v, outside the console", p)
		}
	}
	if (&Console{}).Repaint() {
		t.Error("Repaint reports true without a Draw before it")
	}
}

func BenchmarkConsole(b *testing.B) {
	for _, name := range []string{"full", "repaint"} {
		b.Run(name, func(b *testing.B) {
			c, _ := testConsole()
			for i := 0; b.Loop(); i++ {
				c.print(fmt.Sprintf("[uring.Send] target=5 ring=0 retried, attempts=%d\n", i), 1)
				if name == "full" {
					c.paint(c.dc, c.x, c.y, c.w, 264)
				} else {
					c.Repaint()
				}
			}
		})
	}
}
