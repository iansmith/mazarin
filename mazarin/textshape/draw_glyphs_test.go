package textshape

import (
	"bytes"
	"image/color"
	"math"
	"testing"
)

// glyphRun shapes text as DrawText does and returns what DrawGlyphs needs to
// draw it at (x, y).
func glyphRun(t *testing.T, dc *DrawContextImpl, text string, fontID int32, x, y float64) ([]uint32, []Point) {
	t.Helper()
	var glyphs []uint32
	var positions []Point
	var pen int32
	for _, g := range shapeText(t, dc.TextLayout(), ShapingParams{Text: text, FontID: fontID, Script: ScriptLatin}) {
		glyphs = append(glyphs, g.GID)
		positions = append(positions, Point{X: x + float64(pen+g.XOffset)/64, Y: y})
		pen += g.XAdvance
	}
	return glyphs, positions
}

// glyphX is the glyph of 'X', a filled square in Ahem.
func glyphX(t *testing.T, dc *DrawContextImpl, fontID int32) uint32 {
	t.Helper()
	glyphs, _ := glyphRun(t, dc, "X", fontID, 0, 0)
	return glyphs[0]
}

// TestDrawGlyphsMatchesDrawText: drawing the glyphs of a run gives the pixels
// of drawing its text, on every route DrawText has.
func TestDrawGlyphsMatchesDrawText(t *testing.T) {
	for _, tc := range []struct {
		name  string
		size  int32
		x, y  float64
		setup func(dc *DrawContextImpl)
	}{
		{"identity", 24, 20, 60, nil},
		{"sub-pixel origin", 17, 20.37, 60.6, nil},
		{"half a 26.6 unit", 17, 20 + 1.0/128, 60.5, nil},
		{"left of the canvas", 24, -5.3, 60, nil},
		{"translation", 24, 20.25, 60, func(dc *DrawContextImpl) { dc.Translate(3.7, -8.45) }},
		{"uniform scale", 24, 10.3, 30, func(dc *DrawContextImpl) { dc.Scale(1.5, 1.5) }},
		{"stretch", 24, 10.3, 30, func(dc *DrawContextImpl) { dc.Scale(2, 1) }},
		{"rotation", 24, 30, 30, func(dc *DrawContextImpl) { dc.Rotate(0.4) }},
		{"filled as paths", 24, 1, 9, func(dc *DrawContextImpl) { dc.Scale(12, 12) }},
		{"perspective", 24, 20, 60, func(dc *DrawContextImpl) {
			dc.MultiplyProjectiveMatrix(1, 0, 0, 0, 1, 0, 0.001, 0.002, 1)
		}},
		{"translucent", 24, 20.3, 60, func(dc *DrawContextImpl) { dc.SetColor(color.NRGBA{R: 255, A: 200}) }},
		{"translucent paths", 24, 1, 9, func(dc *DrawContextImpl) {
			dc.SetColor(color.NRGBA{R: 255, A: 200})
			dc.Scale(12, 12)
		}},
		{"clip", 24, 20, 60, func(dc *DrawContextImpl) {
			dc.DrawCircle(60, 55, 22)
			dc.Clip()
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			const text = "AVATo fig."
			render := func(draw func(dc *DrawContextImpl, font int32)) *DrawContextImpl {
				dc := newTextTestContext(t, 260, 160)
				font := openTestFont(t, dc, testFontLatin, tc.size)
				if tc.setup != nil {
					tc.setup(dc)
				}
				draw(dc, font)
				return dc
			}
			byText := render(func(dc *DrawContextImpl, font int32) { dc.DrawText(text, font, tc.x, tc.y) })
			if inkBounds(byText).Empty() {
				t.Fatal("DrawText drew nothing to compare with")
			}
			byGlyphs := render(func(dc *DrawContextImpl, font int32) {
				glyphs, positions := glyphRun(t, dc, text, font, tc.x, tc.y)
				dc.DrawGlyphs(font, glyphs, positions)
			})
			if !bytes.Equal(byGlyphs.im.Pix, byText.im.Pix) {
				t.Errorf("DrawGlyphs differs from DrawText: ink %v, want %v", inkBounds(byGlyphs), inkBounds(byText))
			}
		})
	}
}

// TestDrawGlyphsPositions: each glyph is drawn at its own position, in any
// order and direction, on the nearest pixel row.
func TestDrawGlyphsPositions(t *testing.T) {
	dc := newTextTestContext(t, 200, 200)
	font := openTestFont(t, dc, testFontAhem, 20)
	gid := glyphX(t, dc, font)

	dc.DrawGlyphs(font, []uint32{gid, gid}, []Point{{X: 100, Y: 150.6}, {X: 40, Y: 50.4}})

	for _, tc := range []struct {
		x, y int
		want uint8
	}{
		{100, 135, 255}, {119, 154, 255}, {100, 134, 0}, {100, 155, 0}, {99, 140, 0},
		{40, 34, 255}, {59, 53, 255}, {40, 33, 0}, {40, 54, 0}, {60, 40, 0},
	} {
		if got := alphaAt(dc, tc.x, tc.y); got != tc.want {
			t.Errorf("alpha at (%d, %d) = %d, want %d", tc.x, tc.y, got, tc.want)
		}
	}
}

// TestDrawGlyphsDrawsWhatItCan: bad input draws nothing for the glyph at
// fault, and the rest is drawn.
func TestDrawGlyphsDrawsWhatItCan(t *testing.T) {
	for _, transform := range []struct {
		name  string
		scale float64
	}{{"untransformed", 1}, {"transformed", 2}} {
		t.Run(transform.name, func(t *testing.T) {
			dc := newTextTestContext(t, 100, 100)
			font := openTestFont(t, dc, testFontAhem, 10)
			dc.Scale(transform.scale, transform.scale)
			gid := glyphX(t, dc, font)

			dc.DrawGlyphs(font+1, []uint32{gid}, []Point{{X: 20, Y: 20}})
			dc.DrawGlyphs(-1, []uint32{gid}, []Point{{X: 20, Y: 20}})
			dc.DrawGlyphs(font, []uint32{gid}, nil)
			dc.DrawGlyphs(font, nil, []Point{{X: 20, Y: 20}})
			dc.DrawGlyphs(font, []uint32{gid, gid}, []Point{{X: math.NaN(), Y: 20}, {X: math.Inf(1), Y: 20}})
			if got := inkBounds(dc); !got.Empty() {
				t.Fatalf("ink %v, want none", got)
			}

			dc.DrawGlyphs(font, []uint32{gid, gid, gid}, []Point{{X: math.NaN(), Y: 20}, {X: 20, Y: 20}})
			if got := alphaAt(dc, int(25*transform.scale), int(17*transform.scale)); got != 255 {
				t.Errorf("the glyph with a good position was not drawn: alpha %d", got)
			}
		})
	}
}
