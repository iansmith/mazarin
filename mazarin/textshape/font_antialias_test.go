package textshape

import (
	"bytes"
	"math"
	"slices"
	"strings"
	"testing"

	goFont "github.com/go-text/typesetting/font"
	ot "github.com/go-text/typesetting/font/opentype"
)

// drawnText returns the pixels of text drawn in a new context after transform.
func drawnText(t *testing.T, family string, size int32, transform func(*DrawContextImpl)) *DrawContextImpl {
	t.Helper()
	dc := newTextTestContext(t, 400, 400)
	fontID := openTestFont(t, dc, family, size)
	transform(dc)
	dc.DrawText("agO", fontID, 10, 30)
	return dc
}

// textRoutes are the ways a text comes to its pixels.
var textRoutes = []struct {
	name      string
	transform func(*DrawContextImpl)
}{
	{"provider's mask", func(*DrawContextImpl) {}},
	{"mask at another size", func(dc *DrawContextImpl) { dc.Scale(1.7, 1.7) }},
	{"mask under a rotation", func(dc *DrawContextImpl) { dc.Rotate(0.3) }},
	{"path", func(dc *DrawContextImpl) { dc.Scale(15.3, 15.3); dc.Translate(-5, -10) }},
}

// TestSetFontAntiAliasOffPaintsWholePixels: without font anti-aliasing every
// glyph pixel is painted or not, whichever way the text is drawn
// (SkFont::Edging::kAlias, which Blink's CreateSkFont sets,
// platform/fonts/font_platform_data.cc:275-278 @
// feb46ee808abee961e9321277b70b55697d3f8ad).
func TestSetFontAntiAliasOffPaintsWholePixels(t *testing.T) {
	for _, route := range textRoutes {
		t.Run(route.name, func(t *testing.T) {
			if n := countPartial(drawnText(t, testFontLatin, 18, route.transform)); n == 0 {
				t.Error("anti-aliased by default: no partly covered pixel")
			}
			defer SetFontAntiAlias(false)()
			dc := drawnText(t, testFontLatin, 18, route.transform)
			if n := countPartial(dc); n != 0 {
				t.Errorf("off: %d partly covered pixels, want none", n)
			}
			if inkBounds(dc).Empty() {
				t.Error("off: no ink")
			}
		})
	}
}

// TestSetFontAntiAliasSwitchesInOneLayout: glyphs already drawn by a layout do
// not keep the edges they had, and the shape's own anti-aliasing is not touched.
func TestSetFontAntiAliasSwitchesInOneLayout(t *testing.T) {
	for _, route := range textRoutes {
		t.Run(route.name, func(t *testing.T) {
			dc := newTextTestContext(t, 400, 400)
			fontID := openTestFont(t, dc, testFontLatin, 18)
			route.transform(dc)
			draw := func() []uint8 {
				clear(dc.im.Pix)
				dc.DrawText("agO", fontID, 10, 30)
				if !dc.IsAntiAlias() {
					t.Error("drawing text changed the context's own anti-aliasing")
				}
				return bytes.Clone(dc.im.Pix)
			}
			before := draw()
			restore := SetFontAntiAlias(false)
			defer restore()
			off := draw()
			if countPartial(dc) != 0 {
				t.Error("off: glyphs drawn before keep their smooth edges")
			}
			restoreOff := SetFontAntiAlias(true)
			if !bytes.Equal(draw(), before) {
				t.Error("on again: not the pixels of before")
			}
			restoreOff()
			if !bytes.Equal(draw(), off) {
				t.Error("restore did not bring back the setting off")
			}
			restore()
			if !bytes.Equal(draw(), before) {
				t.Error("restore did not bring back the setting on")
			}
		})
	}
}

// TestSetFontAntiAliasLeavesProviders: what hands out masks to others,
// RenderGlyph and a provider, is anti-aliased whatever the setting.
func TestSetFontAntiAliasLeavesProviders(t *testing.T) {
	masks := func() (out [][]byte) {
		p := loadTestFace(t, testFontLatin)
		df := p.fonts[0]
		for _, ch := range "agO" {
			gid, _ := df.face.NominalGlyph(ch)
			_, direct := RenderGlyph(df.face, gid, df.scale)
			_, provided, err := p.GlyphByGID(0, uint32(gid))
			if err != nil || len(direct) == 0 || len(provided) == 0 {
				t.Fatalf("%c: %d and %d bytes, %v", ch, len(direct), len(provided), err)
			}
			out = append(out, bytes.Clone(direct), bytes.Clone(provided))
		}
		return out
	}
	want := masks()
	defer SetFontAntiAlias(false)()
	for i, got := range masks() {
		if !bytes.Equal(got, want[i]) {
			t.Errorf("mask %d differs with the setting off", i)
		}
	}
}

// polygons returns an outline of contours, each a list of x, y pairs in pixels
// of the mask, y down.
func polygons(contours ...[]float32) goFont.GlyphOutline {
	var o goFont.GlyphOutline
	for _, c := range contours {
		for i := 0; i < len(c); i += 2 {
			op := ot.SegmentOpLineTo
			if i == 0 {
				op = ot.SegmentOpMoveTo
			}
			o.Segments = append(o.Segments, ot.Segment{Op: op, Args: [3]ot.SegmentPoint{{X: c[i], Y: c[i+1]}}})
		}
		o.Segments = append(o.Segments, ot.Segment{Op: ot.SegmentOpLineTo, Args: [3]ot.SegmentPoint{{X: c[0], Y: c[1]}}})
	}
	return o
}

// box is the contour of a rectangle.
func box(x0, y0, x1, y1 float32) []float32 { return []float32{x0, y0, x1, y0, x1, y1, x0, y1} }

// quad and cubic are the segments of curves, points as in polygons.
func quad(x1, y1, x2, y2 float32) ot.Segment {
	return ot.Segment{Op: ot.SegmentOpQuadTo, Args: [3]ot.SegmentPoint{{X: x1, Y: y1}, {X: x2, Y: y2}}}
}

func cubic(x1, y1, x2, y2, x3, y3 float32) ot.Segment {
	return ot.Segment{Op: ot.SegmentOpCubeTo, Args: [3]ot.SegmentPoint{{X: x1, Y: y1}, {X: x2, Y: y2}, {X: x3, Y: y3}}}
}

// under is the contour of what is under a curve from the left edge of a 4×4
// mask at height y to its right edge.
func under(y float32, curve ot.Segment) goFont.GlyphOutline {
	o := polygons([]float32{0, y, 4, 4, 0, 4})
	return goFont.GlyphOutline{Segments: append([]ot.Segment{o.Segments[0], curve}, o.Segments[1:]...)}
}

// aliasedMask returns the w×h mask without anti-aliasing of an outline whose
// points are in pixels of the mask.
func aliasedMask(o goFont.GlyphOutline, w, h int) []byte {
	r := newOutlineRasterizer(w, h, false)
	for _, seg := range o.Segments {
		a, b, c := seg.Args[0], seg.Args[1], seg.Args[2]
		switch seg.Op {
		case ot.SegmentOpMoveTo:
			r.MoveTo(a.X, a.Y)
		case ot.SegmentOpLineTo:
			r.LineTo(a.X, a.Y)
		case ot.SegmentOpQuadTo:
			r.QuadTo(a.X, a.Y, b.X, b.Y)
		case ot.SegmentOpCubeTo:
			r.CubeTo(a.X, a.Y, b.X, b.Y, c.X, c.Y)
		}
	}
	return r.draw(w, h)
}

// maskRows returns a mask without anti-aliasing, a row a string, '#' for a
// painted pixel.
func maskRows(mask []byte, w int) []string {
	var rows []string
	for ; len(mask) > 0; mask = mask[w:] {
		var b strings.Builder
		for _, v := range mask[:w] {
			switch v {
			case 0:
				b.WriteByte('.')
			case math.MaxUint8:
				b.WriteByte('#')
			default:
				b.WriteByte('?')
			}
		}
		rows = append(rows, b.String())
	}
	return rows
}

// TestAliasedMaskFollowsSkia: Skia paints a pixel whose centre is inside the
// outline, and has no drop-out control (walk_edges, src/core/SkScan_Path.cpp:115,
// with SkFDot6Round, src/core/SkFDot6.h:57, @ skia
// 0426edc17189413179d678b2cb18ba27d97a364b).
func TestAliasedMaskFollowsSkia(t *testing.T) {
	tests := []struct {
		name    string
		outline goFont.GlyphOutline
		want    string
	}{
		{"centres inside", polygons(box(0.6, 0.6, 2.6, 2.6)), ".... .##. .##. ...."},
		{"a centre on the edge is inside at the right and the bottom", polygons(box(0.5, 0.5, 2.5, 2.5)), ".... .##. .##. ...."},
		{"a stem between two centres", polygons(box(1.6, 0, 2.4, 4)), ".... .... .... ...."},
		{"a bar between two centres", polygons(box(0, 1.6, 4, 2.4)), ".... .... .... ...."},
		{"a thin stem on a centre", polygons(box(1.4, 0, 1.6, 4)), ".#.. .#.. .#.. .#.."},
		{"a gap between two centres", polygons(box(0, 0, 1.6, 4), box(2.4, 0, 4, 4)), "#### #### #### ####"},
		{"a counter", polygons(box(0, 0, 4, 4), []float32{1, 1, 1, 3, 3, 3, 3, 1}), "#### #..# #..# ####"},
		{"overlapping contours", polygons(box(0, 0, 3, 2), box(1, 1, 4, 4)), "###. #### .### .###"},
		{"the other direction", polygons([]float32{1, 1, 1, 3, 3, 3, 3, 1}), ".... .##. .##. ...."},
		{"a diagonal hairline", polygons([]float32{0, 0, 0.2, 0, 4, 3.8, 4, 4, 3.8, 4, 0, 0.2}), "#... .#.. ..#. ...#"},
		{"a quadratic curve that turns back", under(4, quad(2, -4, 4, 4)), ".##. .##. #### ####"},
		// Each side of the turn is two lines, which are up to 0.3 pixel off the curve.
		{"a cubic curve that turns back", under(4, cubic(0, -1, 4, -1, 4, 4)), ".... .##. #### ####"},
		{"a cubic curve that turns back twice", under(2, cubic(4./3, -4.5, 8./3, 8.5, 4, 2)), "#... ##.. ##.. ###."},
		// Both cuts are of the whole curve. A second one of what the first has left
		// also paints the second pixel of the third row.
		{"a cubic curve cut twice", under(3.5, cubic(2.4375, 1.625, -0.625, 3.5625, 4, 1.5625)), ".... .... ..## ####"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			mask := aliasedMask(tc.outline, 4, 4)
			if got, want := maskRows(mask, 4), strings.Fields(tc.want); !slices.Equal(got, want) {
				t.Errorf("got\n%s\nwant\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
			}
		})
	}
}

// glyphUnder returns the glyph for ch in a font of the given size, as text under
// m is drawn with.
func glyphUnder(face *goFont.Face, size int32, m Matrix, ch rune) *transformedGlyph {
	of := &openedFont{face: face, size: size}
	gid, _ := face.NominalGlyph(ch)
	pixelsPerEm, gm := of.glyphRaster(m)
	return new(HarfBuzzTextLayout).transformedGlyph(of, pixelsPerEm, uint32(gid), gm)
}

// TestAliasedMaskIsChromes: glyphs of 16px text under matrix(.96, .28, -.28, .96)
// as Chrome 159 (feb46ee808abee961e9321277b70b55697d3f8ad) paints them on Linux
// with --enable-blink-features=NoFontAntialiasing. It does not hint them, so
// they show the outline and the fill alone.
func TestAliasedMaskIsChromes(t *testing.T) {
	chrome := map[rune][]string{
		'c': {
			"...###.",
			"..#####",
			".##...##",
			".#.....",
			"##.....",
			"##.....",
			".#.....",
			"..#####",
			"....#..",
		},
		'g': {
			"...##...",
			"..##.##.",
			".##...##",
			".#.....#",
			".#....##",
			".#....##",
			".##...#.",
			"..###.#.",
			".....##.",
			"##...#..",
			".#####..",
		},
		')': {
			"....#.",
			"....#.",
			"....##",
			"....##",
			"....##",
			"....#.",
			"....#.",
			"....#.",
			"...#..",
			"...#..",
			"..#...",
			".#....",
			"#.....",
		},
		'C': {
			"...####....",
			"..##..###..",
			".##.....#..",
			"##......##.",
			"##.........",
			"##.........",
			"##.........",
			"##.........",
			".#.........",
			".###..##...",
			"...####....",
		},
	}
	defer SetFontAntiAlias(false)()
	face := loadTestFace(t, testFontLatin).fonts[0].face
	for ch, want := range chrome {
		g := glyphUnder(face, 16, Matrix{XX: 0.96, YX: 0.28, XY: -0.28, YY: 0.96}, ch)
		if got := trimmed(maskRows(g.alpha, int(g.info.Width))); !slices.Equal(got, trimmed(want)) {
			t.Errorf("%c: got\n%s\nwant\n%s", ch, strings.Join(got, "\n"), strings.Join(want, "\n"))
		}
	}
}

// trimmed returns the rows of a mask from the first to the last painted one,
// from the leftmost painted column on.
func trimmed(rows []string) []string {
	left := math.MaxInt
	var out []string
	for _, row := range rows {
		if row = strings.TrimRight(row, "."); row != "" {
			left = min(left, strings.IndexFunc(row, func(r rune) bool { return r != '.' }))
		}
		out = append(out, row)
	}
	for len(out) > 0 && out[0] == "" {
		out = out[1:]
	}
	for len(out) > 0 && out[len(out)-1] == "" {
		out = out[:len(out)-1]
	}
	for i, row := range out {
		out[i] = row[min(left, len(row)):]
	}
	return out
}

// TestAliasedMaskOfScaledText: Skia takes the scale into the size of the font
// before anything is rounded, for every matrix (computeMatrices with kVertical,
// src/core/SkScalerContext.cpp:1060-1065 @ skia
// 0426edc17189413179d678b2cb18ba27d97a364b). So text scaled up has the masks of a
// larger font.
func TestAliasedMaskOfScaledText(t *testing.T) {
	defer SetFontAntiAlias(false)()
	face := loadTestFace(t, testFontLatin).fonts[0].face
	for _, tc := range []struct {
		name string
		m    Matrix
	}{
		{"mirrored", Matrix{XX: -1, YY: 1}},
		{"a quarter turn", Matrix{YX: 1, XY: -1}},
		{"twice as wide", Matrix{XX: 2, YY: 1}},
		{"rotated", Matrix{XX: 0.75, YX: 0.5, XY: -0.5, YY: 0.75}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			scaled := Matrix{XX: 8 * tc.m.XX, YX: 8 * tc.m.YX, XY: 8 * tc.m.XY, YY: 8 * tc.m.YY}
			for _, ch := range "agO" {
				got, want := glyphUnder(face, 16, scaled, ch), glyphUnder(face, 128, tc.m, ch)
				if got.info != want.info || !bytes.Equal(got.alpha, want.alpha) {
					t.Errorf("%c: 16px scaled by 8 is not as 128px: %+v, want %+v", ch, got.info, want.info)
				}
			}
		})
	}
}

// TestAliasedTextUnderRelaxedMatrix: Skia keys and draws glyphs by the matrix in
// 1024ths (sk_relax, src/core/SkScalerContext.cpp:1167, 1227-1235 @ skia
// 0426edc17189413179d678b2cb18ba27d97a364b), for a plain scale too, so matrices
// that are the same in 1024ths draw the same pixels.
func TestAliasedTextUnderRelaxedMatrix(t *testing.T) {
	defer SetFontAntiAlias(false)()
	draw := func(m Matrix) []uint8 {
		dc := newTextTestContext(t, 700, 60)
		fontID := openTestFont(t, dc, testFontLatin, 18)
		dc.MultiplyMatrix(m.XX, m.YX, m.XY, m.YY, 0, 0)
		// Glyph by glyph at half pixels of the device, which the pen rounds.
		for i, ch := range "abcdefghkmnopqrsuvwxyzABCDEGOQRS" {
			dc.DrawText(string(ch), fontID, (float64(20*i)+10.5)/m.XX, 40/m.YY)
		}
		return bytes.Clone(dc.im.Pix)
	}
	for _, tc := range []struct {
		name string
		m    Matrix
	}{
		{"a scale between two 1024ths", Matrix{XX: 1.1, YY: 1.1}},
		{"a turn of less than half a 1024th", Matrix{XX: 1.5, YX: -0.0003, XY: 0.0003, YY: 1.5}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if !bytes.Equal(draw(tc.m), draw(tc.m.relaxed())) {
				t.Error("not the pixels of the matrix in 1024ths")
			}
		})
	}
}

// TestSnapOutline: points go to 1/64 pixel, and a point halfway between two
// control points goes halfway between the rounded ones, at the start of a
// contour too.
func TestSnapOutline(t *testing.T) {
	const scale = 0.3 / 64
	// The curves go through (2.5, -2.5), halfway between their control points,
	// and through (4.5, -1), which is not. A line and a contour without curves.
	from := goFont.GlyphOutline{Segments: append(polygons([]float32{2.5, -2.5}).Segments[:1:1],
		append([]ot.Segment{quad(4, -4, 4.5, -1), quad(1, -1, 2.5, -2.5)}, polygons([]float32{1, 2, 3, 4}).Segments...)...)}
	// 4 is 1.2 of 1/64 pixel, 1 is 0.3. Halfway is 0.75 in the font but 0 here.
	want := goFont.GlyphOutline{Segments: append(polygons([]float32{0, 0}).Segments[:1:1],
		append([]ot.Segment{quad(1, -1, 1, 0), quad(0, 0, 0, 0)}, polygons([]float32{0, 1, 1, 1}).Segments...)...)}
	before := slices.Clone(from.Segments)
	got, toPixels := snapOutline(from, scale)
	if toPixels != 1.0/64 || !slices.Equal(got.Segments, want.Segments) {
		t.Errorf("got %v at scale %v\nwant %v", got.Segments, toPixels, want.Segments)
	}
	if !slices.Equal(from.Segments, before) {
		t.Error("the font's outline changed")
	}
}

// TestSnapOutlineOfLonePoint: a contour of one control point, which go-text
// gives as a curve without a start, paints nothing and leaves the contour before
// it as it is.
func TestSnapOutlineOfLonePoint(t *testing.T) {
	const scale = 0.3 / 64
	// The contour of TestSnapOutline that starts halfway between control points.
	curves := append(polygons([]float32{2.5, -2.5}).Segments[:1:1], quad(4, -4, 4.5, -1), quad(1, -1, 2.5, -2.5))
	snapped, _ := snapOutline(goFont.GlyphOutline{Segments: curves}, scale)
	// moveTo starts a contour that has nothing else.
	moveTo := func(x, y float32) ot.Segment { return polygons([]float32{x, y}).Segments[0] }
	tests := []struct {
		name       string
		from, want []ot.Segment
	}{
		{"alone", []ot.Segment{quad(5, 5, 0, 0)}, []ot.Segment{moveTo(0, 0)}},
		{"first", append([]ot.Segment{quad(5, 5, 0, 0)}, curves...), append([]ot.Segment{moveTo(0, 0)}, snapped.Segments...)},
		{"last", append(slices.Clone(curves), quad(5, 5, 2.5, -2.5)), append(slices.Clone(snapped.Segments), moveTo(1, -1))},
		{"two", append(slices.Clone(curves), quad(5, 5, 2.5, -2.5), quad(6, 6, 2.5, -2.5)), append(slices.Clone(snapped.Segments), moveTo(1, -1), moveTo(1, -1))},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got, _ := snapOutline(goFont.GlyphOutline{Segments: tc.from}, scale)
			if !slices.Equal(got.Segments, tc.want) {
				t.Errorf("got %v\nwant %v", got.Segments, tc.want)
			}
		})
	}
}
