package textshape

import (
	"bytes"
	"fmt"
	"image"
	"image/color"
	"math"
	"testing"
)

// The Ahem test font draws 'X' as its whole em box: at size s the ink is an
// s×s square, 0.8s above the baseline and 0.2s below it, and the advance is
// s. That makes the size, place and orientation of drawn text readable from
// the ink's bounding box.
const testFontAhem = "Ahem"

// kernFeature makes DrawTextWithFeatures take its own drawing loop.
var kernFeature = []FontFeature{{Tag: [4]byte{'k', 'e', 'r', 'n'}, Value: 1}}

// newTextTestContext returns a w×h context drawing opaque black text.
func newTextTestContext(t *testing.T, w, h int) *DrawContextImpl {
	t.Helper()
	dc := NewDrawContext(w, h, NewDirectGlyphProvider(fontDir(t)))
	dc.SetColor(color.Black)
	return dc
}

func openTestFont(t *testing.T, dc *DrawContextImpl, family string, size int32) int32 {
	t.Helper()
	m, err := dc.OpenFont(family, 0, size)
	if err != nil {
		t.Fatalf("OpenFont %s %dpx: %v", family, size, err)
	}
	return m.FontID
}

// inkBounds is the bounding box of the pixels at least half covered.
func inkBounds(dc *DrawContextImpl) image.Rectangle { return boundsOfAlpha(dc, 128) }

// boundsOfAlpha is the bounding box of the pixels of at least alpha least.
func boundsOfAlpha(dc *DrawContextImpl, least uint8) image.Rectangle {
	im := dc.im
	var r image.Rectangle
	for y := im.Rect.Min.Y; y < im.Rect.Max.Y; y++ {
		for x := im.Rect.Min.X; x < im.Rect.Max.X; x++ {
			if alphaAt(dc, x, y) >= least {
				r = r.Union(image.Rect(x, y, x+1, y+1))
			}
		}
	}
	return r
}

// rectsWithin reports whether got's edges are each within tol of want's.
func rectsWithin(got, want image.Rectangle, tol int) bool {
	near := func(a, b int) bool { return a-b <= tol && b-a <= tol }
	return near(got.Min.X, want.Min.X) && near(got.Min.Y, want.Min.Y) &&
		near(got.Max.X, want.Max.X) && near(got.Max.Y, want.Max.Y)
}

// TestDrawTextScaleScalesGlyphs: the draw matrix applies to the glyphs, not
// only to the text origin. 80px text under scale(0.5) is 40px text, as in
// Skia, whose glyph strike is built from the position matrix
// (GlyphRunListPainter::drawForBitmapDevice, src/core/SkGlyphRunPainter.cpp:324-335
// @ skia d19e557ac3175dc4f9e52d86dd1476c4dfe06a3e). LOU-1169.
func TestDrawTextScaleScalesGlyphs(t *testing.T) {
	scaled := newTextTestContext(t, 200, 150)
	big := openTestFont(t, scaled, testFontAhem, 80)
	scaled.Scale(0.5, 0.5)
	scaled.DrawText("X", big, 40, 200)

	want := image.Rect(20, 68, 60, 108)
	if got := inkBounds(scaled); got != want {
		t.Errorf("80px Ahem 'X' under scale(0.5): ink %v, want %v", got, want)
	}

	// A scale by a power of two leaves no rounding to differ by: the pixels
	// are those of the font opened at the scaled size.
	plain := newTextTestContext(t, 200, 150)
	plain.DrawText("X", openTestFont(t, plain, testFontAhem, 40), 20, 100)
	if !bytes.Equal(scaled.im.Pix, plain.im.Pix) {
		t.Errorf("80px text under scale(0.5) differs from 40px text; ink %v vs %v", inkBounds(scaled), inkBounds(plain))
	}
}

// TestDrawTextScaleMatchesScaledFont: the same on a font with curves, where
// the outline is rasterized through the matrix rather than resampled.
func TestDrawTextScaleMatchesScaledFont(t *testing.T) {
	scaled := newTextTestContext(t, 200, 80)
	scaled.Scale(0.5, 0.5)
	scaled.DrawText("Hamburg", openTestFont(t, scaled, testFontLatin, 36), 20, 80)

	plain := newTextTestContext(t, 200, 80)
	plain.DrawText("Hamburg", openTestFont(t, plain, testFontLatin, 18), 10, 40)

	got, want := inkBounds(scaled), inkBounds(plain)
	if want.Empty() {
		t.Fatal("the unscaled text drew nothing")
	}
	if !rectsWithin(got, want, 1) {
		t.Errorf("36px text under scale(0.5): ink %v, want within 1px of 18px text's %v", got, want)
	}
}

// TestDrawTextScaleScalesAdvances: the pen advance between glyphs is mapped
// through the matrix too.
func TestDrawTextScaleScalesAdvances(t *testing.T) {
	dc := newTextTestContext(t, 200, 150)
	fontID := openTestFont(t, dc, testFontAhem, 80)
	dc.Scale(0.5, 0.5)
	dc.DrawText("X X", fontID, 40, 200)

	for _, c := range []struct {
		x    int
		want bool
	}{{19, false}, {20, true}, {59, true}, {60, false}, {99, false}, {100, true}, {139, true}, {140, false}} {
		if got := alphaAt(dc, c.x, 90) >= 128; got != c.want {
			t.Errorf("column %d inked = %v, want %v (glyphs at x 20-60 and 100-140)", c.x, got, c.want)
		}
	}
}

// TestDrawTextRotationRotatesGlyphs: under a quarter turn the line runs down
// the page and each glyph is turned with it.
func TestDrawTextRotationRotatesGlyphs(t *testing.T) {
	dc := newTextTestContext(t, 200, 200)
	fontID := openTestFont(t, dc, testFontAhem, 20)
	dc.Translate(100, 50)
	dc.Rotate(math.Pi / 2)
	dc.DrawText("XXX", fontID, 0, 0)

	// Local (x, y) maps to (100-y, 50+x): the 60px advance runs down from
	// y=50, the 16px ascent points right and the 4px descent left.
	want := image.Rect(96, 50, 116, 110)
	if got := inkBounds(dc); !rectsWithin(got, want, 1) {
		t.Errorf("rotated 'XXX': ink %v, want within 1px of %v", got, want)
	}
}

// TestDrawTextQuarterTurnGridFitsAcrossTheLine: a glyph turned a quarter turn
// is grid-fitted across its line, whatever its scale and whichever side its top
// is on: the ink of an Ahem 'X' has whole pixels at both edges, its ascent and
// its descent rounded from the baseline.
func TestDrawTextQuarterTurnGridFitsAcrossTheLine(t *testing.T) {
	provider := NewDirectGlyphProvider(fontDir(t))
	for _, tt := range []struct {
		name      string
		angle     float64
		sx, sy    float64
		topIsLeft bool
	}{
		{"clockwise", math.Pi / 2, 1, 1, false},
		{"counterclockwise", -math.Pi / 2, 1, 1, true},
		{"clockwise, stretched", math.Pi / 2, 1.5, 1.3, false},
		{"counterclockwise, stretched", -math.Pi / 2, 1.5, 1.3, true},
		{"clockwise, mirrored", math.Pi / 2, 1, -1, true},
		{"clockwise, a rounded angle", 1.5708, 1, 1, false},
	} {
		for size := 11; size <= 24; size++ {
			t.Run(fmt.Sprintf("%s, %dpx", tt.name, size), func(t *testing.T) {
				dc, ink := quarterTurnedInk(t, provider, testFontAhem, "X", size, tt.angle, tt.sx, tt.sy)
				across := float64(size) * math.Abs(tt.sy)
				left, right := int(math.Round(0.2*across)), int(math.Round(0.8*across))
				if tt.topIsLeft {
					left, right = right, left
				}
				if ink.Min.X != turnBaseline-left || ink.Max.X != turnBaseline+right {
					t.Errorf("the ink is in columns %d to %d, want %d to %d",
						ink.Min.X, ink.Max.X, turnBaseline-left, turnBaseline+right)
				}
				wantWholeEdges(t, dc, ink)
			})
		}
	}
}

// turnBaseline is the column of the baseline in quarterTurnedInk.
const turnBaseline = 50

// quarterTurnedInk draws text turned by angle about its baseline and scaled by
// sx along its line and sy across it, and returns the context and the bounds of
// the ink. Tests that draw many share the provider, which opens each size once.
func quarterTurnedInk(t *testing.T, provider GlyphProvider, family, text string, size int, angle, sx, sy float64) (*DrawContextImpl, image.Rectangle) {
	t.Helper()
	dc := NewDrawContext(100, 100, provider)
	dc.SetColor(color.Black)
	fontID := openTestFont(t, dc, family, int32(size))
	dc.Translate(turnBaseline, turnBaseline)
	dc.Rotate(angle)
	dc.Scale(sx, sy)
	dc.DrawText(text, fontID, 0, 0)
	return dc, boundsOfAlpha(dc, 1)
}

// wantWholeEdges checks that ink has whole pixels at its left and right edges,
// halfway down.
func wantWholeEdges(t *testing.T, dc *DrawContextImpl, ink image.Rectangle) {
	t.Helper()
	y := (ink.Min.Y + ink.Max.Y) / 2
	wantAlpha(t, dc, ink.Min.X, y, true, "the left edge")
	wantAlpha(t, dc, ink.Max.X-1, y, true, "the right edge")
}

// TestDrawTextQuarterTurnKeepsTheBaseline: grid-fitting a glyph under a quarter
// turn leaves its baseline where it is, so the glyphs of a word share one, those
// of round letters ('o') too.
func TestDrawTextQuarterTurnKeepsTheBaseline(t *testing.T) {
	provider := NewDirectGlyphProvider(fontDir(t))
	for size := 11; size <= 24; size++ {
		for _, text := range []string{"H", "x", "z", "o"} {
			_, ink := quarterTurnedInk(t, provider, testFontLatin, text, size, math.Pi/2, 1, 1)
			if ink.Min.X != turnBaseline {
				t.Errorf("%q at %dpx clockwise starts in column %d, want %d", text, size, ink.Min.X, turnBaseline)
			}
			_, ink = quarterTurnedInk(t, provider, testFontLatin, text, size, -math.Pi/2, 1, 1)
			if ink.Max.X != turnBaseline {
				t.Errorf("%q at %dpx counterclockwise ends before column %d, want %d", text, size, ink.Max.X, turnBaseline)
			}
		}
	}
}

// TestDrawTextQuarterTurnKeepsTheThicknessOfABar: a hyphen under a quarter turn
// has its top edge on a whole pixel and the thickness of its outline, as Chrome
// draws it, so it does not jump between one, two and three pixels as the font
// grows. The text is stretched along its line, so that even a short bar covers
// whole pixels there.
func TestDrawTextQuarterTurnKeepsTheThicknessOfABar(t *testing.T) {
	provider := NewDirectGlyphProvider(fontDir(t))
	for size := 6; size <= 30; size++ {
		for _, angle := range []float64{math.Pi / 2, -math.Pi / 2} {
			t.Run(fmt.Sprintf("%dpx, turned %.2f", size, angle), func(t *testing.T) {
				dc, ink := quarterTurnedInk(t, provider, testFontLatin, "-", size, angle, 4, 1)
				fontID := openTestFont(t, dc, testFontLatin, int32(size))
				glyphs, _ := glyphRun(t, dc, "-", fontID, 0, 0)
				thickness := dc.tl.GlyphBounds(fontID, glyphs[0]).Height
				if thickness <= 0 {
					t.Fatal("the hyphen has no outline")
				}

				top, inward := ink.Max.X-1, -1
				if angle < 0 {
					top, inward = ink.Min.X, 1
				}
				y := (ink.Min.Y + ink.Max.Y) / 2
				for x, left := top, thickness; left > 0; x, left = x+inward, left-1 {
					want := 255 * min(left, 1)
					if got := float64(alphaAt(dc, x, y)); math.Abs(got-want) > 2 {
						t.Errorf("alpha in column %d = %v, want %.0f of a bar %.2fpx thick", x, got, want, thickness)
					}
				}
			})
		}
	}
}

// TestDrawTextQuarterTurnFitsGlyphsOnOneSideOfTheBaseline: a glyph that lies on
// one side of the baseline is fitted at both edges: '=' and the upright stroke
// of a quote above it, and '_' from it down, which stays at least a pixel thick.
func TestDrawTextQuarterTurnFitsGlyphsOnOneSideOfTheBaseline(t *testing.T) {
	provider := NewDirectGlyphProvider(fontDir(t))
	for _, tt := range []struct {
		text    string
		minSize int // from which its strokes cover whole pixels both ways
	}{{"_", 6}, {"'", 11}, {"=", 16}} {
		for size := tt.minSize; size <= 24; size++ {
			for _, angle := range []float64{math.Pi / 2, -math.Pi / 2} {
				t.Run(fmt.Sprintf("%s, %dpx, turned %.2f", tt.text, size, angle), func(t *testing.T) {
					dc, ink := quarterTurnedInk(t, provider, testFontLatin, tt.text, size, angle, 4, 1)
					wantWholeEdges(t, dc, ink)
				})
			}
		}
	}
}

// TestGlyphMatrixTinyTurnIsNoQuarterTurn: a 2×2 that rounds to nothing in
// 1024ths does not become a quarter turn by it.
func TestGlyphMatrixTinyTurnIsNoQuarterTurn(t *testing.T) {
	const s = 1.0 / 4096
	m := Matrix{XX: s, XY: -s, YX: s, YY: s}
	for _, m := range []Matrix{m, m.relaxed()} {
		if gm := newGlyphMatrix(m); gm.isQuarterTurn() {
			t.Errorf("%+v is taken as a quarter turn", gm)
		}
	}
}

// TestDrawTextSkewSlantsGlyphs: a matrix that is neither a scale nor a
// rotation reaches the outline as well.
func TestDrawTextSkewSlantsGlyphs(t *testing.T) {
	dc := newTextTestContext(t, 200, 150)
	fontID := openTestFont(t, dc, testFontAhem, 40)
	// x' = x - y/2 around the baseline at y=100: the top of the box, 32px
	// up, moves 16px right and the bottom, 8px down, 4px left.
	dc.Translate(50, 100)
	dc.MultiplyMatrix(1, 0, -0.5, 1, 0, 0)
	dc.DrawText("X", fontID, 0, 0)

	want := image.Rect(46, 68, 106, 108)
	if got := inkBounds(dc); !rectsWithin(got, want, 1) {
		t.Errorf("skewed 'X': ink %v, want within 1px of %v", got, want)
	}
}

// TestDrawTextWithFeaturesScalesGlyphs: the entry point with OpenType
// features follows the matrix the same way.
func TestDrawTextWithFeaturesScalesGlyphs(t *testing.T) {
	dc := newTextTestContext(t, 200, 150)
	fontID := openTestFont(t, dc, testFontAhem, 80)
	dc.Scale(0.5, 0.5)
	dc.DrawTextWithFeatures("X", fontID, 40, 200, kernFeature)

	want := image.Rect(20, 68, 60, 108)
	if got := inkBounds(dc); got != want {
		t.Errorf("80px Ahem 'X' with features under scale(0.5): ink %v, want %v", got, want)
	}
}

// TestDrawTextLargeDeviceSizeDrawsPaths: above a device size of 256 Skia
// keeps no glyph mask and fills the outline (SkStrikeSpec::ShouldDrawAsPath,
// src/core/SkStrikeSpec.cpp:101-127 @ skia d19e557ac3175dc4f9e52d86dd1476c4dfe06a3e).
// The text must still be the right size and in the right place.
func TestDrawTextLargeDeviceSizeDrawsPaths(t *testing.T) {
	dc := newTextTestContext(t, 500, 500)
	fontID := openTestFont(t, dc, testFontAhem, 40)
	dc.Scale(10, 10)
	dc.DrawText("X", fontID, 5, 40)

	want := image.Rect(50, 80, 450, 480)
	if got := inkBounds(dc); !rectsWithin(got, want, 1) {
		t.Errorf("40px 'X' under scale(10): ink %v, want within 1px of %v", got, want)
	}
}

// TestDrawTextPerspectiveProjectsGlyphs: under perspective the glyph
// outlines are projected (ShouldDrawAsPath, as above), so text narrows away
// from the camera.
func TestDrawTextPerspectiveProjectsGlyphs(t *testing.T) {
	dc := newTextTestContext(t, 200, 200)
	fontID := openTestFont(t, dc, testFontAhem, 40)
	// w = 1 + x/200, so x' = x/w and y' = y/w.
	dc.MultiplyProjectiveMatrix(1, 0, 0, 0, 1, 0, 0.005, 0, 1)
	dc.DrawText("X", fontID, 100, 132)

	// The box's corners (100..140, 100..140) land on x 66.7..82.4 and
	// y 58.8..93.3.
	want := image.Rect(67, 59, 82, 93)
	if got := inkBounds(dc); !rectsWithin(got, want, 1) {
		t.Errorf("'X' under perspective: ink %v, want within 1px of %v", got, want)
	}
}

// TestDrawTextProjectiveModeWithoutPerspective: a context in projective mode
// whose homography is affine draws text as the affine matrix does.
func TestDrawTextProjectiveModeWithoutPerspective(t *testing.T) {
	proj := newTextTestContext(t, 200, 150)
	fontID := openTestFont(t, proj, testFontLatin, 36)
	proj.MultiplyProjectiveMatrix(0.5, 0, 0, 0, 0.5, 0, 0, 0, 1)
	proj.DrawText("Hamburg", fontID, 20, 80)

	affine := newTextTestContext(t, 200, 150)
	affine.Scale(0.5, 0.5)
	affine.DrawText("Hamburg", openTestFont(t, affine, testFontLatin, 36), 20, 80)

	if inkBounds(affine).Empty() {
		t.Fatal("the affine context drew nothing")
	}
	if !bytes.Equal(proj.im.Pix, affine.im.Pix) {
		t.Errorf("projective-mode scale(0.5) differs from the affine one; ink %v vs %v", inkBounds(proj), inkBounds(affine))
	}
}

// TestDrawTextTransformedHonorsClip: transformed text is clipped like
// untransformed text, on the mask route and on the path route.
func TestDrawTextTransformedHonorsClip(t *testing.T) {
	for _, c := range []struct {
		name  string
		scale float64
		size  int32
	}{{"masks", 0.5, 80}, {"paths", 10, 40}} {
		t.Run(c.name, func(t *testing.T) {
			dc := newTextTestContext(t, 500, 500)
			fontID := openTestFont(t, dc, testFontAhem, c.size)
			dc.DrawRectangle(30, 30, 10, 400)
			dc.Clip()
			dc.Scale(c.scale, c.scale)
			dc.DrawText("X", fontID, 20/c.scale, 100/c.scale)

			got := inkBounds(dc)
			if got.Empty() {
				t.Fatal("clipped text drew nothing")
			}
			if got.Min.X < 30 || got.Max.X > 40 {
				t.Errorf("ink %v leaves the clip's columns 30-40", got)
			}
		})
	}
}

// TestDrawTextTranslationKeepsUntransformedPixels: a translation is not a
// glyph transform. Text under it has the pixels of the same text drawn at the
// translated origin, fractional offsets included, and a matrix that comes
// back to a translation counts as one.
func TestDrawTextTranslationKeepsUntransformedPixels(t *testing.T) {
	draw := func(setup func(dc *DrawContextImpl), x, y float64) []byte {
		dc := newTextTestContext(t, 240, 100)
		fontID := openTestFont(t, dc, testFontLatin, 18)
		if setup != nil {
			setup(dc)
		}
		dc.DrawText("Hamburgefonts", fontID, x, y)
		dc.DrawTextWithFeatures("AVATAR To", fontID, x, y+30, kernFeature)
		return dc.im.Pix
	}

	want := draw(nil, 20.3, 37.6)
	if bytes.Equal(want, make([]byte, len(want))) {
		t.Fatal("the untransformed text drew nothing")
	}
	for _, c := range []struct {
		name  string
		setup func(dc *DrawContextImpl)
		x, y  float64
	}{
		{"translate", func(dc *DrawContextImpl) { dc.Translate(10.3, 7.6) }, 10, 30},
		{"scale and back", func(dc *DrawContextImpl) { dc.Scale(2, 2); dc.Scale(0.5, 0.5); dc.Translate(10.3, 7.6) }, 10, 30},
	} {
		if got := draw(c.setup, c.x, c.y); !bytes.Equal(got, want) {
			t.Errorf("%s: pixels differ from the text drawn at the translated origin", c.name)
		}
	}
}

// TestDrawTextFarOriginDrawsNothing: an origin too far away to be a pixel
// coordinate, or not finite, draws nothing on either route.
func TestDrawTextFarOriginDrawsNothing(t *testing.T) {
	for _, scale := range []float64{1, 2} {
		for _, at := range [][2]float64{
			{-1e30, 40}, {1e30, 40}, {40, -1e30}, {40, 1e30},
			{math.Inf(1), 40}, {40, math.Inf(-1)}, {math.NaN(), 40}, {40, math.NaN()},
		} {
			dc := newTextTestContext(t, 100, 100)
			fontID := openTestFont(t, dc, testFontLatin, 18)
			dc.Scale(scale, scale)
			dc.DrawText("Hamburgefonts jgy", fontID, at[0], at[1])
			dc.DrawTextWithFeatures("Hamburgefonts jgy", fontID, at[0], at[1], kernFeature)
			if got := inkBounds(dc); !got.Empty() {
				t.Errorf("scale %v, origin %v: ink %v, want none", scale, at, got)
			}
		}
	}
}

// TestDrawTextScaleIgnoresRoundingNoise: a matrix composed back to a plain
// scale through rotations draws the pixels of the plain scale; the residue
// of sin(2π) does not take the text off the grid-fitted route.
func TestDrawTextScaleIgnoresRoundingNoise(t *testing.T) {
	draw := func(family string, turn func(dc *DrawContextImpl)) []byte {
		dc := newTextTestContext(t, 300, 120)
		fontID := openTestFont(t, dc, family, 13)
		dc.Scale(1.5, 1.5)
		turn(dc)
		dc.DrawText("Hamburg XX", fontID, 10.3, 60.4)
		return dc.im.Pix
	}
	for _, family := range []string{testFontAhem, testFontLatin} {
		want := draw(family, func(*DrawContextImpl) {})
		for name, turn := range map[string]func(dc *DrawContextImpl){
			"full turn":      func(dc *DrawContextImpl) { dc.Rotate(2 * math.Pi) },
			"there and back": func(dc *DrawContextImpl) { dc.Rotate(0.3); dc.Rotate(-0.3) },
			"two half turns": func(dc *DrawContextImpl) { dc.Rotate(math.Pi); dc.Rotate(math.Pi) },
		} {
			if got := draw(family, turn); !bytes.Equal(got, want) {
				t.Errorf("%s, scale(1.5) then %s: pixels differ from scale(1.5)", family, name)
			}
		}
	}
}

// TestTransformedGlyphCacheIsBounded: glyphs without a mask count against
// the cache's bound too, so a matrix that changes every frame cannot grow it
// without limit.
func TestTransformedGlyphCacheIsBounded(t *testing.T) {
	dc := newTextTestContext(t, 50, 50)
	fontID := openTestFont(t, dc, testFontLatin, 18)
	for i := range 2 * transformedGlyphCacheBytes / transformedGlyphEntryBytes {
		dc.Push()
		dc.Rotate(float64(i+1) * 1e-6)
		dc.DrawText(" ", fontID, 10, 10)
		dc.Pop()
	}
	if n, limit := len(dc.tl.transformed.glyphs), transformedGlyphCacheBytes/transformedGlyphEntryBytes; n > limit {
		t.Errorf("cache holds %d entries, want at most %d", n, limit)
	}
}

// TestDrawTextProjectiveResidueIsNotPerspective: a homography whose
// perspective row is only the rounding residue of its composition (a full
// turn in 3D, a perspective times its inverse) is affine for text, which
// keeps its grid-fitted masks.
func TestDrawTextProjectiveResidueIsNotPerspective(t *testing.T) {
	draw := func(setup func(dc *DrawContextImpl)) []byte {
		dc := newTextTestContext(t, 240, 80)
		fontID := openTestFont(t, dc, testFontAhem, 16)
		setup(dc)
		dc.DrawText("XpX", fontID, 10.3, 40.6)
		dc.DrawText("Hamburg", openTestFont(t, dc, testFontLatin, 18), 80.3, 40.6)
		return dc.im.Pix
	}
	want := draw(func(*DrawContextImpl) {})
	got := draw(func(dc *DrawContextImpl) { dc.MultiplyProjectiveMatrix(1, 0, 0, 0, 1, 0, 1e-17, -1e-17, 1) })
	if !bytes.Equal(got, want) {
		t.Error("text under a homography with a 1e-17 perspective residue differs from untransformed text")
	}
}

// TestDrawTextUniformScaleIsFontSize: one glyph under scale(s) has exactly
// the mask of the font opened at the scaled size, also for scales that are
// not powers of two.
func TestDrawTextUniformScaleIsFontSize(t *testing.T) {
	for _, c := range []struct {
		size, scaled int32
	}{{10, 13}, {10, 17}, {15, 18}, {20, 23}, {30, 37}, {7, 9}, {12, 55}, {50, 21}} {
		s := float64(c.scaled) / float64(c.size)
		scaled := newTextTestContext(t, 120, 120)
		scaled.Scale(s, s)
		scaled.DrawText("g", openTestFont(t, scaled, testFontLatin, c.size), 40/s, 60/s)

		plain := newTextTestContext(t, 120, 120)
		plain.DrawText("g", openTestFont(t, plain, testFontLatin, c.scaled), 40, 60)
		if !bytes.Equal(scaled.im.Pix, plain.im.Pix) {
			t.Errorf("%dpx 'g' under scale(%d/%d) differs from the %dpx font's; ink %v vs %v",
				c.size, c.scaled, c.size, c.scaled, inkBounds(scaled), inkBounds(plain))
		}
	}
}

// TestTransformedGlyphCacheDropsReplacedFont: when a closed font's slot goes
// to another font the layout lets go of the old face, and so does the cache,
// whose keys hold it.
func TestTransformedGlyphCacheDropsReplacedFont(t *testing.T) {
	dc := newTextTestContext(t, 100, 100)
	old, err := dc.OpenTemporaryFont(testFontLatin, 0, 18)
	if err != nil {
		t.Fatalf("OpenTemporaryFont: %v", err)
	}
	dc.Scale(2, 2)
	dc.DrawText("Hamburg", old.FontID, 5, 20)
	if len(dc.tl.transformed.glyphs) == 0 {
		t.Fatal("drawing scaled text cached no glyph: the test no longer exercises the cache")
	}
	if err := dc.CloseTemporaryFont(old.FontID); err != nil {
		t.Fatalf("CloseTemporaryFont: %v", err)
	}
	got, err := dc.OpenTemporaryFont(testFontAhem, 0, 18)
	if err != nil {
		t.Fatalf("OpenTemporaryFont: %v", err)
	}
	if got.FontID != old.FontID {
		t.Fatalf("second font got fontID %d, want the recycled %d: the test no longer exercises slot reuse", got.FontID, old.FontID)
	}
	if n := len(dc.tl.transformed.glyphs); n != 0 {
		t.Errorf("cache holds %d glyphs of the replaced font, want 0", n)
	}
}
