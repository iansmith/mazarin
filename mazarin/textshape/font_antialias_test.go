package textshape

import (
	"bytes"
	"math"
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

// aliasedRows is the w×h mask of an outline without anti-aliasing, a row a
// string, '#' for a painted pixel.
func aliasedRows(t *testing.T, o goFont.GlyphOutline, w, h int) []string {
	t.Helper()
	mask := rasterizeOutline(o, w, h, func(p ot.SegmentPoint) (float32, float32) { return p.X, p.Y }, false)
	rows := make([]string, h)
	for y := range rows {
		var b strings.Builder
		for _, v := range mask[y*w : (y+1)*w] {
			switch v {
			case 0:
				b.WriteByte('.')
			case math.MaxUint8:
				b.WriteByte('#')
			default:
				b.WriteByte('?')
			}
		}
		rows[y] = b.String()
	}
	return rows
}

// TestAliasedMaskFollowsFreeType: which pixels FreeType's monochrome rasterizer
// paints (src/raster/ftraster.c @ a5877f48fff8dd6cf8d53c505ce055499376aee2).
func TestAliasedMaskFollowsFreeType(t *testing.T) {
	tests := []struct {
		name    string
		outline goFont.GlyphOutline
		want    string
	}{
		{"centres inside", polygons(box(0.6, 0.6, 2.6, 2.6)), ".... .##. .##. ...."},
		{"a centre on the edge is inside, on every side", polygons(box(0.5, 0.5, 2.5, 2.5)), "###. ###. ###. ...."},
		{"a stem between two centres takes the left one", polygons(box(1.6, 0, 2.4, 4)), ".#.. .#.. .#.. .#.."},
		{"a bar between two centres takes the lower one", polygons(box(0, 1.6, 4, 2.4)), ".... .... #### ...."},
		{"a stem less than half a pixel wide loses its ends", polygons(box(1.7, 0, 2.1, 4)), ".... .#.. .#.. ...."},
		{"a stem at the edge of the outline's box stays in it", polygons(box(0, 0, 0.4, 4)), ".... #... #... ...."},
		{"a bar at the edge of the outline's box stays in it", polygons(box(0, 3.6, 4, 4)), ".... .... .... .##."},
		{"a gap between two centres is no stem", polygons(box(0, 0, 1.6, 4), box(2.4, 0, 4, 4)), "#### #### #### ####"},
		{"a counter", polygons(box(0, 0, 4, 4), []float32{1, 1, 1, 3, 3, 3, 3, 1}), "#### #..# #..# ####"},
		{"overlapping contours", polygons(box(0, 0, 3, 2), box(1, 1, 4, 4)), "###. #### .### .###"},
		{"the other direction", polygons([]float32{1, 1, 1, 3, 3, 3, 3, 1}), ".... .##. .##. ...."},
		{"a diagonal hairline has no holes", polygons([]float32{0, 0, 0.2, 0, 4, 3.8, 4, 4, 3.8, 4, 0, 0.2}), "#... .#.. ..#. ...#"},
		{"a stem next to a painted pixel adds none", polygons(box(1.6, 0, 2.4, 4), box(2.4, 0, 4, 4)), "..## ..## ..## ..##"},
		{"a dot that no centre is in", polygons(box(1.6, 1.6, 2.4, 2.4)), ".... .... .... ...."},
		{"a thin tip over a stem is a stub", polygons([]float32{1, 4, 1, 1, 1.8, 0.4, 2.2, 1, 2.2, 4}), ".... .#.. .#.. .#.."},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := strings.Join(aliasedRows(t, tc.outline, 5, 5), " "); got != padded(tc.want) {
				t.Errorf("got\n%s\nwant\n%s", strings.ReplaceAll(got, " ", "\n"), strings.ReplaceAll(padded(tc.want), " ", "\n"))
			}
		})
	}
}

// padded adds to a 4×4 mask the empty column and row that every glyph's mask
// has on its right and at its bottom.
func padded(rows string) string {
	return strings.ReplaceAll(rows, " ", ". ") + ". ....."
}
