package textshape

import (
	"bytes"
	"encoding/json"
	"fmt"
	"image"
	"image/color"
	"image/png"
	"math"
	"regexp"
	"testing"
)

// The colour test fonts (testdata/README.md). In ColorStrikes a glyph's
// bitmap is one em square, a quarter em of it below the baseline.
const (
	testFontEmoji   = "NotoColorEmoji-Subset.ttf"
	testFontStrikes = "ColorStrikes.ttf"
)

var (
	strikeRed   = color.RGBA{R: 255, A: 255} // 'A' in the strike of 16
	strikeBlue  = color.RGBA{B: 255, A: 255} // 'A' in the strike of 32
	strikeGreen = color.RGBA{G: 255, A: 255}
	halfBlack   = color.RGBA{A: 128}
)

// openTestdataFont opens a font of testdata at size pixels.
func openTestdataFont(t *testing.T, dc *DrawContextImpl, name string, size int32) int32 {
	t.Helper()
	return openTestFont(t, dc, testdataFont(t, name), size)
}

// newStrikesContext returns a context with ColorStrikes open at size. Its
// text colour is no glyph's: what is drawn in it was drawn as a mask.
func newStrikesContext(t *testing.T, w, h int, size int32) (*DrawContextImpl, int32) {
	t.Helper()
	dc := newTextTestContext(t, w, h)
	dc.SetColor(color.RGBA{R: 255, G: 255, A: 255})
	return dc, openTestdataFont(t, dc, testFontStrikes, size)
}

// wantPixels checks single pixels of what dc has drawn.
func wantPixels(t *testing.T, dc *DrawContextImpl, want map[image.Point]color.RGBA) {
	t.Helper()
	for at, c := range want {
		if got := dc.im.RGBAAt(at.X, at.Y); got != c {
			t.Errorf("pixel %v is %v, want %v", at, got, c)
		}
	}
}

// wantInk checks the box of what dc has drawn, faint pixels included.
func wantInk(t *testing.T, dc *DrawContextImpl, want image.Rectangle) {
	t.Helper()
	if got := boundsOfAlpha(dc, 1); got != want {
		t.Errorf("ink %v, want %v", got, want)
	}
}

// TestColorGlyphsMatchChrome draws the cases of testdata/color_glyphs.html
// and compares them with Chrome's picture of the page.
func TestColorGlyphsMatchChrome(t *testing.T) {
	page := readFont(t, testdataFont(t, "color_glyphs.html"))
	script := regexp.MustCompile(`(?s)<script id="cases"[^>]*>(.*?)</script>`).FindSubmatch(page)
	if script == nil {
		t.Fatal("the page has no cases")
	}
	var cases []struct {
		Name, Font, Text string
		Size             int32
		Alpha            *float64
		Clip             []float64
		M                [6]float64
	}
	if err := json.Unmarshal(script[1], &cases); err != nil {
		t.Fatal(err)
	}
	shot, err := png.Decode(bytes.NewReader(readFont(t, testdataFont(t, "color_glyphs.png"))))
	if err != nil {
		t.Fatal(err)
	}

	dc := newTextTestContext(t, shot.Bounds().Dx(), shot.Bounds().Dy())
	dc.SetColor(color.White)
	dc.Clear()
	fonts := map[string]string{"NotoColorEmoji": testFontEmoji, "ColorStrikes": testFontStrikes}
	owner := make([]int, len(dc.im.Pix)/4) // pixel to case + 1
	for i, c := range cases {
		before := bytes.Clone(dc.im.Pix)
		dc.Push()
		if c.Clip != nil {
			dc.DrawRectangle(c.Clip[0], c.Clip[1], c.Clip[2], c.Clip[3])
			dc.Clip()
		}
		alpha := 1.0
		if c.Alpha != nil {
			alpha = *c.Alpha
		}
		dc.SetColor(color.NRGBA{G: 170, A: uint8(math.Round(alpha * 255))})
		dc.MultiplyMatrix(c.M[0], c.M[1], c.M[2], c.M[3], c.M[4], c.M[5])
		dc.DrawText(c.Text, openTestdataFont(t, dc, fonts[c.Font], c.Size), 0, 0)
		dc.Pop()
		for p := 0; p < len(before); p += 4 {
			if !bytes.Equal(before[p:p+4], dc.im.Pix[p:p+4]) {
				owner[p/4] = i + 1
			}
		}
	}

	// What a channel may differ by, for the rounding of the blend.
	const tolerance = 1
	differ := make([]int, len(cases)+1)
	worst := 0
	for y := range shot.Bounds().Dy() {
		for x := range shot.Bounds().Dx() {
			want := color.RGBAModel.Convert(shot.At(x, y)).(color.RGBA)
			got := dc.im.RGBAAt(x, y)
			d := max(absDiff8(got.R, want.R), absDiff8(got.G, want.G), absDiff8(got.B, want.B))
			worst = max(worst, int(d))
			if d > tolerance {
				differ[owner[y*shot.Bounds().Dx()+x]]++
			}
		}
	}
	t.Logf("largest difference of a channel: %d", worst)
	for i, n := range differ {
		if n == 0 {
			continue
		}
		name := "where nothing was drawn"
		if i > 0 {
			name = "in " + cases[i-1].Name
		}
		t.Errorf("%d pixels differ from Chrome's %s", n, name)
	}
}

// TestColorGlyphKeepsItsColors: a colour bitmap is drawn in its own colours
// on each of the calls that draw text, plain and with the matrix at work on
// the glyphs.
func TestColorGlyphKeepsItsColors(t *testing.T) {
	for _, call := range []struct {
		name string
		draw func(dc *DrawContextImpl, font int32, x, y float64)
	}{
		{"DrawText", func(dc *DrawContextImpl, font int32, x, y float64) { dc.DrawText("B", font, x, y) }},
		{"DrawTextWithFeatures", func(dc *DrawContextImpl, font int32, x, y float64) {
			dc.DrawTextWithFeatures("B", font, x, y, kernFeature)
		}},
		{"DrawGlyphs", func(dc *DrawContextImpl, font int32, x, y float64) {
			glyphs, positions := glyphRun(t, dc, "B", font, x, y)
			dc.DrawGlyphs(font, glyphs, positions)
		}},
	} {
		t.Run(call.name, func(t *testing.T) {
			dc, font := newStrikesContext(t, 80, 60, 16)
			call.draw(dc, font, 10.4, 20.3)
			wantInk(t, dc, image.Rect(10, 8, 26, 24))
			wantPixels(t, dc, map[image.Point]color.RGBA{
				{10, 8}: strikeRed, {25, 8}: strikeGreen, {25, 23}: strikeBlue, {10, 23}: halfBlack,
			})

			scaled, font := newStrikesContext(t, 80, 60, 8)
			scaled.Scale(2, 2)
			call.draw(scaled, font, 5.2, 10.15)
			if !bytes.Equal(scaled.im.Pix, dc.im.Pix) {
				t.Error("8px text at scale 2 differs from 16px text")
			}
		})
	}
}

// TestColorGlyphStrike: the size on screen, along the font's vertical axis,
// picks the strike: the nearest that is not smaller, else the largest.
func TestColorGlyphStrike(t *testing.T) {
	for _, tc := range []struct {
		name string
		size int32
		m    Matrix
		want color.RGBA
	}{
		{"smaller than all", 8, IdentityMatrix(), strikeRed},
		{"equal to one", 16, IdentityMatrix(), strikeRed},
		{"between two", 17, IdentityMatrix(), strikeBlue},
		{"larger than all", 40, IdentityMatrix(), strikeBlue},
		{"scaled to one", 10, Matrix{XX: 1.6, YY: 1.6}, strikeRed},
		{"scaled past one", 10, Matrix{XX: 1.7, YY: 1.7}, strikeBlue},
		{"stretched along x", 16, Matrix{XX: 2, YY: 1}, strikeRed},
		{"stretched along y", 16, Matrix{XX: 1, YY: 2}, strikeBlue},
		{"mirrored", 16, Matrix{XX: 1, YY: -1}, strikeRed},
		{"rotated", 16, Matrix{XX: 0.8, YX: 0.6, XY: -0.6, YY: 0.8}, strikeRed},
		{"rotated and scaled", 16, Matrix{XX: 1.6, YX: 1.2, XY: -1.2, YY: 1.6}, strikeBlue},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dc, font := newStrikesContext(t, 100, 100, tc.size)
			dc.Translate(50, 50)
			dc.MultiplyMatrix(tc.m.XX, tc.m.YX, tc.m.XY, tc.m.YY, 0, 0)
			dc.DrawText("A", font, 0, 0)
			// A point inside the glyph: half an em right, a quarter up.
			em := float64(tc.size)
			x, y := dc.transformPoint(em/2, -em/4)
			wantPixels(t, dc, map[image.Point]color.RGBA{{int(x), int(y)}: tc.want})
		})
	}
}

// TestColorGlyphOrientation: the bitmap turns, mirrors and slants with the
// matrix. Each case names the colours of the quadrants of 'B', 32px, around
// its middle at (50, 50): top left, top right, bottom right, bottom left.
func TestColorGlyphOrientation(t *testing.T) {
	for _, tc := range []struct {
		name string
		m    Matrix
		want [4]color.RGBA
	}{
		{"upright", IdentityMatrix(), [4]color.RGBA{strikeRed, strikeGreen, strikeBlue, halfBlack}},
		{"quarter turn", Matrix{YX: 1, XY: -1}, [4]color.RGBA{halfBlack, strikeRed, strikeGreen, strikeBlue}},
		{"mirrored along x", Matrix{XX: -1, YY: 1}, [4]color.RGBA{strikeGreen, strikeRed, halfBlack, strikeBlue}},
		{"mirrored along y", Matrix{XX: 1, YY: -1}, [4]color.RGBA{halfBlack, strikeBlue, strikeGreen, strikeRed}},
		{"skewed", Matrix{XX: 1, XY: -0.25, YY: 1}, [4]color.RGBA{strikeRed, strikeGreen, strikeBlue, halfBlack}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dc, font := newStrikesContext(t, 100, 100, 32)
			dc.Translate(50, 50)
			dc.MultiplyMatrix(tc.m.XX, tc.m.YX, tc.m.XY, tc.m.YY, 0, 0)
			dc.DrawText("B", font, -16, 8)
			wantPixels(t, dc, map[image.Point]color.RGBA{
				{42, 42}: tc.want[0], {57, 42}: tc.want[1], {57, 57}: tc.want[2], {42, 57}: tc.want[3],
			})
		})
	}
}

// TestColorGlyphWithoutBitmap: what a strike has no bitmap for, and a bitmap
// that does not decode, leaves its advance blank.
func TestColorGlyphWithoutBitmap(t *testing.T) {
	for _, size := range []int32{16, 32} {
		dc, font := newStrikesContext(t, 200, 60, size)
		dc.DrawText("C E\u4e00", font, 10, 40)
		wantInk(t, dc, image.Rectangle{})

		s := int(size)
		dc.DrawText("CA", font, 10, 40)
		wantInk(t, dc, image.Rect(10+s, 40-s*3/4, 10+2*s, 40+s/4))
	}
}

// TestColorGlyphOwnSize: the bitmap's size is the PNG's, whatever the glyph's
// metrics say: 'D' is 8 pixels square in the strike of 16.
func TestColorGlyphOwnSize(t *testing.T) {
	dc, font := newStrikesContext(t, 60, 60, 16)
	dc.DrawText("D", font, 10, 40)
	wantInk(t, dc, image.Rect(10, 28, 18, 36))
	wantPixels(t, dc, map[image.Point]color.RGBA{{17, 35}: strikeRed})
}

// TestColorGlyphAlpha: of the text colour only the alpha applies.
func TestColorGlyphAlpha(t *testing.T) {
	for _, tc := range []struct {
		scale float64
		half  color.RGBA
	}{{1, color.RGBA{R: 128, A: 128}}, {2, color.RGBA{B: 128, A: 128}}, {20, color.RGBA{B: 128, A: 128}}} {
		at := func(alpha uint8) color.RGBA {
			dc, font := newStrikesContext(t, 100, 100, 16)
			dc.SetColor(color.NRGBA{G: 255, A: alpha})
			dc.Scale(tc.scale, tc.scale)
			dc.DrawText("A", font, 0, 12)
			return dc.im.RGBAAt(10, 10)
		}
		if got := at(0); got != (color.RGBA{}) {
			t.Errorf("scale %g: transparent text is %v, want nothing", tc.scale, got)
		}
		if got := at(128); got != tc.half {
			t.Errorf("scale %g: text at half alpha is %v, want %v", tc.scale, got, tc.half)
		}
	}
}

// TestColorGlyphClip: the clip rectangle and the clip mask cut a colour glyph
// on every route.
func TestColorGlyphClip(t *testing.T) {
	for _, tc := range []struct {
		name        string
		scale       float64
		perspective float64
	}{
		{"plain", 1, 0},
		{"scaled", 2, 0},
		{"larger than a mask", 20, 0},
		{"perspective", 1, 0.001},
	} {
		t.Run(tc.name, func(t *testing.T) {
			draw := func(clip func(dc *DrawContextImpl)) *DrawContextImpl {
				dc, font := newStrikesContext(t, 100, 100, 32)
				clip(dc)
				dc.Scale(tc.scale, tc.scale)
				if tc.perspective != 0 {
					dc.MultiplyProjectiveMatrix(1, 0, 0, 0, 1, 0, tc.perspective, 0, 1)
				}
				dc.DrawText("A", font, 20/tc.scale, 60/tc.scale)
				return dc
			}
			full := draw(func(*DrawContextImpl) {})
			byRect := draw(func(dc *DrawContextImpl) {
				dc.DrawRectangle(30, 45, 10, 5)
				dc.Clip()
			})
			byMask := draw(func(dc *DrawContextImpl) {
				dc.DrawCircle(35, 50, 6)
				dc.ClipPath(ClipOpIntersect, true)
			})
			for y := range 100 {
				for x := range 100 {
					all, inRect, inMask := full.im.RGBAAt(x, y), byRect.im.RGBAAt(x, y), byMask.im.RGBAAt(x, y)
					want := color.RGBA{}
					if (image.Point{x, y}).In(image.Rect(30, 45, 40, 50)) {
						want = all
						if all != strikeBlue {
							t.Fatalf("pixel (%d, %d) is %v without a clip, want %v", x, y, all, strikeBlue)
						}
					}
					if inRect != want {
						t.Fatalf("pixel (%d, %d) is %v in the clip rectangle, want %v", x, y, inRect, want)
					}
					switch d := math.Hypot(float64(x)-34.5, float64(y)-49.5); {
					case d < 5 && inMask != all, d > 7 && inMask != (color.RGBA{}):
						t.Fatalf("pixel (%d, %d), %.1f from the clip circle's centre, is %v", x, y, d, inMask)
					}
				}
			}
			if got := byMask.im.RGBAAt(29, 48); got.A == 0 || got.A == 255 {
				t.Errorf("a pixel on the clip circle's edge has alpha %d, want a partial one", got.A)
			}
		})
	}
}

// TestColorGlyphGroup: a colour glyph takes the opacity of its group.
func TestColorGlyphGroup(t *testing.T) {
	dc, font := newStrikesContext(t, 60, 60, 16)
	dc.PushGroup()
	dc.DrawText("A", font, 10, 40)
	dc.PopGroupWithAlpha(0.5)
	wantInk(t, dc, image.Rect(10, 28, 26, 44))
	wantPixels(t, dc, map[image.Point]color.RGBA{{15, 35}: {R: 127, A: 127}})
}

// TestColorGlyphLargerThanTheCache: a glyph too large to keep is drawn where
// it shows, and is not kept.
func TestColorGlyphLargerThanTheCache(t *testing.T) {
	dc, font := newStrikesContext(t, 120, 120, 32)
	dc.Scale(100, 100) // 3200 pixels square, its middle at (60, 60)
	dc.DrawText("B", font, -15.4, 8.6)
	wantInk(t, dc, dc.im.Rect)
	wantPixels(t, dc, map[image.Point]color.RGBA{
		{0, 0}: strikeRed, {119, 0}: strikeGreen, {119, 119}: strikeBlue, {0, 119}: halfBlack,
	})
	if got := dc.tl.transformed.bytes; got > 1<<10 {
		t.Errorf("the cache counts %d bytes for the glyph", got)
	}
}

// TestColorGlyphCacheIsBounded: pixels in colour count in full.
func TestColorGlyphCacheIsBounded(t *testing.T) {
	dc, font := newStrikesContext(t, 100, 100, 32)
	const side = 200
	for i := range 2 * transformedGlyphCacheBytes / (4 * side * side) {
		dc.Push()
		dc.Scale(float64(side)/32+float64(i)/1000, float64(side)/32)
		dc.DrawText("A", font, 0, 8)
		dc.Pop()
	}
	c := &dc.tl.transformed
	if n := len(c.glyphs); n == 0 || c.bytes < n*4*side*side || c.bytes > transformedGlyphCacheBytes {
		t.Errorf("the cache counts %d bytes for %d glyphs of %d×%d pixels, and may hold %d",
			c.bytes, n, side, side, transformedGlyphCacheBytes)
	}
}

// TestColorGlyphVanishes: a scale of next to nothing leaves nothing.
func TestColorGlyphVanishes(t *testing.T) {
	for _, m := range []Matrix{
		{XX: 1e-5, YY: 1e-5}, {XX: 1, YY: 1e-5}, {XX: 1e-5, YY: 1}, {XX: 1, YX: 1, XY: 1, YY: 1}, {},
	} {
		dc, font := newStrikesContext(t, 60, 60, 16)
		dc.MultiplyMatrix(m.XX, m.YX, m.XY, m.YY, 30, 30)
		dc.DrawText("AB", font, 0, 0)
		wantInk(t, dc, image.Rectangle{})
	}
}

// TestColorGlyphPerspective: under a perspective the bitmap is projected.
func TestColorGlyphPerspective(t *testing.T) {
	dc, font := newStrikesContext(t, 200, 200, 32)
	// x' = 200x/(100+x), y' = 200y/(100+x): 'B' at (20, 60) covers x 20 to 52
	// and y 36 to 68, whose corners the projection sends to (33.3, 60),
	// (68.4, 47.4), (68.4, 89.5) and (33.3, 113.3).
	dc.MultiplyProjectiveMatrix(2, 0, 0, 0, 2, 0, 0.01, 0, 1)
	dc.DrawText("B", font, 20, 60)
	if got, want := inkBounds(dc), image.Rect(33, 47, 68, 113); !rectsWithin(got, want, 1) {
		t.Errorf("ink %v, want within 1px of %v", got, want)
	}
	wantPixels(t, dc, map[image.Point]color.RGBA{
		{36, 62}: strikeRed, {66, 51}: strikeGreen, {66, 86}: strikeBlue, {36, 108}: halfBlack,
		{36, 54}: {}, {66, 45}: {},
	})
}

// whitePNG returns a white square as a PNG.
func whitePNG(t *testing.T, side int) []byte {
	t.Helper()
	var data bytes.Buffer
	if err := png.Encode(&data, whiteSquare(side)); err != nil {
		t.Fatal(err)
	}
	return data.Bytes()
}

// newOutlineStrikesContext returns a context with Ahem open at size, whose 'X'
// has its outline, a square em, and the given strikes. The text colour is
// black.
func newOutlineStrikesContext(t *testing.T, w, h int, size int32, strikes ...sbixStrike) (*DrawContextImpl, int32) {
	t.Helper()
	dc := newTextTestContext(t, w, h)
	gid := glyphX(t, dc, openTestFont(t, dc, testFontAhem, 10))
	if err := dc.RegisterBuffer("strikes", 0, addSbixStrikes(t, dc.tl, gid, strikes...)); err != nil {
		t.Fatal(err)
	}
	return dc, openTestFont(t, dc, "strikes", size)
}

// TestColorGlyphBeatsOutline: a glyph with both a colour bitmap and an outline
// is drawn from the bitmap.
func TestColorGlyphBeatsOutline(t *testing.T) {
	for _, scale := range []int{1, 2, 30} {
		dc, font := newOutlineStrikesContext(t, 100, 100, 10,
			sbixStrike{ppem: 10, graphicType: "png ", data: whitePNG(t, 10)})
		dc.Scale(float64(scale), float64(scale))
		dc.DrawText("X", font, 0, 9)
		wantPixels(t, dc, map[image.Point]color.RGBA{{3 * scale, 3 * scale}: {255, 255, 255, 255}})
	}
}

// TestColorGlyphStrikeOfLargeText: Skia asks for the outlines of text too
// large for masks, or in perspective, at 64 pixels per em, and so takes a glyph
// for a bitmap one by the strike for that size.
func TestColorGlyphStrikeOfLargeText(t *testing.T) {
	white, black := color.RGBA{255, 255, 255, 255}, color.RGBA{A: 255}
	with := func(ppem uint16) sbixStrike {
		return sbixStrike{ppem: ppem, graphicType: "png ", data: whitePNG(t, int(ppem))}
	}
	without := func(ppem uint16) sbixStrike { return sbixStrike{ppem: ppem} }
	perspective := func(dc *DrawContextImpl) { dc.MultiplyProjectiveMatrix(4, 0, 0, 0, 4, 0, 0.001, 0, 1) }
	scale := func(s float64) func(*DrawContextImpl) {
		return func(dc *DrawContextImpl) { dc.Scale(s, s) }
	}
	upright := func(dc *DrawContextImpl) { dc.Translate(0, 40) }
	for _, tc := range []struct {
		name      string
		size      int32
		strikes   []sbixStrike
		transform func(*DrawContextImpl)
		want      color.RGBA
	}{
		{"perspective, not in the strike for 64", 10, []sbixStrike{with(16), without(32)}, perspective, black},
		{"perspective, in the strikes for 64 and the size drawn", 10, []sbixStrike{with(32), with(16)}, perspective, white},
		{"scaled, not in the strike for 64", 10, []sbixStrike{with(16), without(32)}, scale(40), black},
		{"scaled, in the strike for 64 but not in that for the text's own size", 10,
			[]sbixStrike{with(32), without(16)}, scale(40), white},
		{"scaled, in the strike for 64 but not in that for the size on screen", 10,
			[]sbixStrike{with(64), without(128)}, scale(40), black},
		{"scaled past what a mask can be", 10, []sbixStrike{with(64), without(128)}, scale(1e7), black},
		{"large font, not in the strike for 64", 300, []sbixStrike{with(16), without(64), with(128)}, upright, black},
		{"large font, in the strikes for 64 and its size", 300, []sbixStrike{with(16), with(64), with(128)}, upright, white},
		{"largest font for masks, not in the strike for 64", 256, []sbixStrike{with(16), without(64), with(128)}, upright, white},
	} {
		for _, antiAlias := range []bool{true, false} {
			t.Run(fmt.Sprintf("%s, anti-aliased %t", tc.name, antiAlias), func(t *testing.T) {
				defer SetFontAntiAlias(antiAlias)()
				dc, font := newOutlineStrikesContext(t, 60, 60, tc.size, tc.strikes...)
				tc.transform(dc)
				dc.DrawText("X", font, -1, 7)
				wantPixels(t, dc, map[image.Point]color.RGBA{{10, 10}: tc.want})
			})
		}
	}
}

// TestColorGlyphHuge: scales at which the size of the glyph's box in bytes
// passes 64 bits, and at which its corners pass what a pixel may be at.
func TestColorGlyphHuge(t *testing.T) {
	for _, scale := range []float64{2e8, 2e9, 2e12} {
		for _, m := range []Matrix{{XX: scale, YY: scale}, {XX: scale, YX: scale, XY: -scale, YY: scale}} {
			t.Run(fmt.Sprint(m), func(t *testing.T) {
				dc, font := newOutlineStrikesContext(t, 20, 20, 10,
					sbixStrike{ppem: 10, origin: [2]int16{-5, -5}, graphicType: "png ", data: whitePNG(t, 10)})
				dc.MultiplyMatrix(m.XX, m.YX, m.XY, m.YY, 0, 0)
				dc.DrawText("X", font, 0, 0)
				wantPixels(t, dc, map[image.Point]color.RGBA{{10, 10}: {255, 255, 255, 255}})
			})
		}
	}
}

// TestColorGlyphStrikesOfOneSize: strikes that differ only in their smaller
// ppem. go-text answers from the first of them, whose size it must then be.
func TestColorGlyphStrikesOfOneSize(t *testing.T) {
	path := testdataFont(t, testFontStrikes)
	font := editTable(t, path, "CBLC", func(table []byte) []byte {
		const firstPpemX = 8 + 44 // after the header, in the first BitmapSize
		if table[firstPpemX] != 16 {
			t.Fatalf("the first strike has ppemX %d, want 16", table[firstPpemX])
		}
		table[firstPpemX] = 32 // 32×16 beside 32×32
		return table
	})
	dc := newTextTestContext(t, 60, 60)
	if err := dc.RegisterBuffer("strikes", 0, font); err != nil {
		t.Fatal(err)
	}
	dc.DrawText("A", openTestFont(t, dc, "strikes", 32), 10, 40)
	wantInk(t, dc, image.Rect(10, 16, 42, 48))
	wantPixels(t, dc, map[image.Point]color.RGBA{{40, 46}: strikeRed})
}

// TestGlyphBoundsOfColorGlyph: the bounds are the box of the bitmap as it is
// drawn, in whole pixels.
func TestGlyphBoundsOfColorGlyph(t *testing.T) {
	tl := NewTextLayout(fontDir(t))
	for _, tc := range []struct {
		font, text string
		size       int32
		want       RectF
	}{
		{testFontStrikes, "A", 16, RectF{X: 0, Y: -12, Width: 16, Height: 16}},
		{testFontStrikes, "A", 32, RectF{X: 0, Y: -24, Width: 32, Height: 32}},
		{testFontStrikes, "A", 10, RectF{X: 0, Y: -8, Width: 10, Height: 11}}, // -7.5 to 2.5
		{testFontStrikes, "C", 32, RectF{}},
		{testFontStrikes, " ", 16, RectF{}},
		// 136×128 with its top 101 above the baseline, at 40/109.
		{testFontEmoji, "😀", 40, RectF{X: 0, Y: -38, Width: 50, Height: 48}},
		{testFontEmoji, "😀", 256, RectF{X: 0, Y: -238, Width: 320, Height: 302}},
		// Text too large for masks is measured at 64 pixels: (0, -60) 80×76.
		{testFontEmoji, "😀", 320, RectF{X: 0, Y: -300, Width: 400, Height: 380}},
	} {
		id := openLayoutFont(t, tl, OpenFontRequest{Family: testdataFont(t, tc.font), Size: tc.size}).FontID
		gid := shapeText(t, tl, ShapingParams{Text: tc.text, FontID: id, Script: ScriptLatin})[0].GID
		if got := tl.GlyphBounds(id, gid); got != tc.want {
			t.Errorf("%s %q at %dpx: bounds %+v, want %+v", tc.font, tc.text, tc.size, got, tc.want)
		}
	}
}

// TestGlyphBoundsOfLargeText: the strike for 64 pixels also decides whether the
// bounds are those of the bitmap, which is on the baseline here, or of the
// outline, a fifth of an em below it.
func TestGlyphBoundsOfLargeText(t *testing.T) {
	with16 := sbixStrike{ppem: 16, graphicType: "png ", data: whitePNG(t, 16)}
	with128 := sbixStrike{ppem: 128, graphicType: "png ", data: whitePNG(t, 128)}
	dc, font := newOutlineStrikesContext(t, 1, 1, 320, with16, sbixStrike{ppem: 64}, with128)
	want := RectF{X: 0, Y: -256, Width: 320, Height: 320}
	if got := dc.tl.GlyphBounds(font, glyphX(t, dc, font)); got != want {
		t.Errorf("bounds %+v, want %+v", got, want)
	}
}

// TestLayoutTextLeavesOutBadBitmaps: a bitmap that does not decode is no ink,
// nor is one too large to keep.
func TestLayoutTextLeavesOutBadBitmaps(t *testing.T) {
	tl := NewTextLayout(fontDir(t))
	for _, size := range []int32{16, 2000} {
		id := openLayoutFont(t, tl, OpenFontRequest{Family: testdataFont(t, testFontStrikes), Size: size}).FontID
		run, err := tl.LayoutText(ShapingParams{Text: "EAE", FontID: id, Script: ScriptLatin})
		if err != nil {
			t.Fatal(err)
		}
		if len(run.Glyphs) != 1 || run.Glyphs[0].X != size {
			t.Errorf("%dpx: %d glyphs, want 'A' alone, at %d", size, len(run.Glyphs), size)
		}
	}
}
