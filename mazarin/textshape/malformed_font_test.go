package textshape

import (
	"bytes"
	"cmp"
	"encoding/binary"
	"image"
	"image/png"
	"os"
	"slices"
	"testing"

	goFont "github.com/go-text/typesetting/font"
	ot "github.com/go-text/typesetting/font/opentype"
	ottables "github.com/go-text/typesetting/font/opentype/tables"
	"github.com/go-text/typesetting/language"
)

// be is the fields in big-endian order, as sfnt tables have them.
func be(t *testing.T, fields ...any) []byte {
	t.Helper()
	var b bytes.Buffer
	for _, f := range fields {
		if err := binary.Write(&b, binary.BigEndian, f); err != nil {
			t.Fatal(err)
		}
	}
	return b.Bytes()
}

func loadFont(t *testing.T, path string) *ot.Loader {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	loader, err := ot.NewLoader(bytes.NewReader(data))
	if err != nil {
		t.Fatal(err)
	}
	return loader
}

// editTable is the font at path with one table replaced by edit's result.
// edit gets a copy of the old content, nil if the font lacks the table.
func editTable(t *testing.T, path, name string, edit func(old []byte) []byte) []byte {
	t.Helper()
	loader := loadFont(t, path)
	var tables []ot.Table
	var old []byte
	for _, tableTag := range loader.Tables() {
		content, err := loader.RawTable(tableTag)
		if err != nil {
			t.Fatal(err)
		}
		if tableTag == ot.MustNewTag(name) {
			old = content
			continue
		}
		tables = append(tables, ot.Table{Tag: tableTag, Content: content})
	}
	tables = append(tables, ot.Table{Tag: ot.MustNewTag(name), Content: edit(old)})
	slices.SortFunc(tables, func(a, b ot.Table) int { return cmp.Compare(a.Tag, b.Tag) })
	return ot.WriteTTF(tables)
}

// TestMalformedVariationsFailTheOpen: go-text indexes with what the font's
// tables say. A web font whose tables contradict each other fails its open,
// frees the slot and leaves the other fonts alone.
func TestMalformedVariationsFailTheOpen(t *testing.T) {
	base := testdataFont(t, testFontUnderline) // two axes
	moreMapsThanAxes := func([]byte) []byte {
		identity := []int16{-1 << 14, -1 << 14, 0, 0, 1 << 14, 1 << 14}
		return be(t, uint32(0x00010000), uint16(0), uint16(3),
			uint16(3), identity, uint16(3), identity, uint16(3), identity)
	}
	noSuchRegion := func(old []byte) []byte {
		table := bytes.Clone(old)
		store := table[binary.BigEndian.Uint16(table[10:]):]
		data := store[binary.BigEndian.Uint32(store[8:]):]
		binary.BigEndian.PutUint16(data[6:], 0x7FFF)
		return table
	}
	varied := []FontVariation{axis("UNDO", 1000)}

	for _, tc := range []struct {
		name, table string
		edit        func([]byte) []byte
		variations  []FontVariation
	}{
		{"avar has more maps than fvar axes", "avar", moreMapsThanAxes, varied},
		{"MVAR names a region it lacks", "MVAR", noSuchRegion, varied},
		{"MVAR names a region it lacks, plain open", "MVAR", noSuchRegion, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tl := NewTextLayout(fontDir(t))
			if err := tl.RegisterBuffer("bad", 0, editTable(t, base, tc.table, tc.edit)); err != nil {
				t.Fatal(err)
			}
			req := OpenFontRequest{Family: "bad", Size: 20, Variations: tc.variations}
			if m, err := tl.OpenFont(req); err == nil {
				t.Errorf("OpenFont: %+v, want an error", m)
			}
			if m, err := tl.OpenTemporaryFont(req); err == nil {
				t.Errorf("OpenTemporaryFont: %+v, want an error", m)
			}
			if m := openLayoutFont(t, tl, OpenFontRequest{Family: testFontAhem, Size: 20}); m.FontID != 0 {
				t.Errorf("the next font got slot %d, want 0: a failed open kept its slot", m.FontID)
			}
		})
	}
}

// TestHasFeatureIndexOutOfRange: a language system that lists a feature the
// table lacks still has the others.
func TestHasFeatureIndexOutOfRange(t *testing.T) {
	kern := ot.MustNewTag("kern")
	table := &goFont.Layout{
		Scripts: []goFont.Script{{Tag: latinScriptTag, Script: ottables.Script{
			DefaultLangSys: &ottables.LangSys{FeatureIndices: []uint16{7, 0}},
		}}},
		Features: []goFont.Feature{{Tag: kern}},
	}
	if !layoutHasFeature(table, kern, language.Script(ScriptLatin), [4]byte{}) {
		t.Error("kern: not found, want found")
	}
	if layoutHasFeature(table, ot.MustNewTag("liga"), language.Script(ScriptLatin), [4]byte{}) {
		t.Error("liga: found, want not found")
	}
}

// TestGlyphBoundsIgnoresBitmaps: text is drawn from outlines, so an embedded
// bitmap does not change a glyph's bounds.
func TestGlyphBoundsIgnoresBitmaps(t *testing.T) {
	tl := NewTextLayout(fontDir(t))
	ahem := tl.provider.(*DirectGlyphProvider).resolveFamily(testFontAhem, 0)
	plain := openLayoutFont(t, tl, OpenFontRequest{Family: testFontAhem, Size: 80}).FontID
	gid := shapeText(t, tl, ShapingParams{Text: "X", FontID: plain, Script: ScriptLatin})[0].GID
	rawMaxp, err := loadFont(t, ahem).RawTable(ot.MustNewTag("maxp"))
	if err != nil {
		t.Fatal(err)
	}
	maxp, _, err := ottables.ParseMaxp(rawMaxp)
	if err != nil {
		t.Fatal(err)
	}
	numGlyphs := int(maxp.NumGlyphs)

	var bitmap bytes.Buffer
	if err := png.Encode(&bitmap, image.NewGray(image.Rect(0, 0, 3, 5))); err != nil {
		t.Fatal(err)
	}
	withStrike := editTable(t, ahem, "sbix", func([]byte) []byte {
		glyph := be(t, int16(1), int16(1), []byte("png "), bitmap.Bytes())
		first := uint32(4 + 4*(numGlyphs+1)) // after ppem, ppi and the offsets
		offsets := make([]uint32, numGlyphs+1)
		for i := range offsets {
			offsets[i] = first
			if i > int(gid) {
				offsets[i] += uint32(len(glyph))
			}
		}
		const header = 12 // version, flags, strike count and one offset
		return be(t, uint16(1), uint16(1), uint32(1), uint32(header), uint16(10), uint16(72), offsets, glyph)
	})
	if err := tl.RegisterBuffer("strike", 0, withStrike); err != nil {
		t.Fatal(err)
	}
	id := openLayoutFont(t, tl, OpenFontRequest{Family: "strike", Size: 80}).FontID
	if got := tl.fonts[id].face.BitmapSizes(); len(got) != 1 {
		t.Fatalf("the test font has bitmap strikes %v, want one", got)
	}
	if got, want := tl.GlyphBounds(id, gid), tl.GlyphBounds(plain, gid); got != want {
		t.Errorf("bounds %+v, want the outline's %+v", got, want)
	}
}

// TestGlyphIDOutOfRange: a glyph ID past 16 bits is no glyph, not the one its
// low bits name. The scales take DrawGlyphs through its three routes.
func TestGlyphIDOutOfRange(t *testing.T) {
	for _, scale := range []float64{1, 2, 40} {
		dc := newTextTestContext(t, 100, 100)
		font := openTestFont(t, dc, testFontAhem, 10)
		dc.Scale(scale, scale)
		gid := glyphX(t, dc, font)
		at := []Point{{X: 1, Y: 2}}

		if got := dc.TextLayout().GlyphBounds(font, gid+1<<16); got != (RectF{}) {
			t.Errorf("bounds %+v, want none", got)
		}
		dc.DrawGlyphs(font, []uint32{gid + 1<<16}, at)
		if got := inkBounds(dc); !got.Empty() {
			t.Errorf("scale %g: ink %v, want none", scale, got)
		}
		dc.DrawGlyphs(font, []uint32{gid}, at)
		if inkBounds(dc).Empty() {
			t.Errorf("scale %g: the glyph itself has no ink", scale)
		}
	}
}
