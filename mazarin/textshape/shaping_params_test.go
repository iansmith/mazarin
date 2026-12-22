package textshape

import (
	"path/filepath"
	"slices"
	"testing"
)

// testdataFont is the family that opens a font file of testdata/ (see its
// README.md): the provider takes an absolute path as it is.
func testdataFont(t *testing.T, name string) string {
	t.Helper()
	path, err := filepath.Abs(filepath.Join("testdata", name))
	if err != nil {
		t.Fatal(err)
	}
	return path
}

const testFontArabic = "Amiri-Subset.ttf"

// openLayoutFont opens req and fails the test when that fails.
func openLayoutFont(t *testing.T, tl *HarfBuzzTextLayout, req OpenFontRequest) FontMetrics {
	t.Helper()
	m, err := tl.OpenFont(req)
	if err != nil {
		t.Fatalf("OpenFont %+v: %v", req, err)
	}
	return m
}

func shapeText(t *testing.T, tl TextLayout, params ShapingParams) []ShapedGlyph {
	t.Helper()
	run, err := tl.ShapeText(params)
	if err != nil {
		t.Fatalf("ShapeText %+v: %v", params, err)
	}
	return run.Glyphs
}

func measureText(t *testing.T, tl TextLayout, params ShapingParams) int32 {
	t.Helper()
	advance, err := tl.MeasureText(params)
	if err != nil {
		t.Fatalf("MeasureText %+v: %v", params, err)
	}
	return advance
}

func wantClusters(t *testing.T, what string, glyphs []ShapedGlyph, want ...uint32) {
	t.Helper()
	var got []uint32
	for _, g := range glyphs {
		got = append(got, g.Cluster)
	}
	if !slices.Equal(got, want) {
		t.Fatalf("%s: clusters %v, want %v", what, got, want)
	}
}

func tag(s string) [4]byte { return [4]byte([]byte(s)) }

func arabicParams(fontID int32, text string) ShapingParams {
	return ShapingParams{Text: text, FontID: fontID, Direction: RTL, Script: ScriptArabic}
}

// threeBehs joins on both sides of its middle letter.
const threeBehs = "\u0628\u0628\u0628"

// TestShapeItemJoinsAcrossContext: an item is shaped inside its text, as in
// HarfBuzzShaper's ShapeRange (Blink), so an Arabic letter at the item's edge
// joins with the letter outside it. Clusters are indices into the whole text.
func TestShapeItemJoinsAcrossContext(t *testing.T) {
	tl := NewTextLayout(fontDir(t))
	id := openLayoutFont(t, tl, OpenFontRequest{Family: testdataFont(t, testFontArabic), Size: 40}).FontID

	item := func(offset, length int) []ShapedGlyph {
		params := arabicParams(id, threeBehs)
		params.ItemOffset, params.ItemLength = offset, length
		return shapeText(t, tl, params)
	}
	whole := item(0, 0)
	wantClusters(t, "whole text", whole, 2, 1, 0)

	for i := 0; i < 3; i++ {
		letter := item(i, 1)
		wantClusters(t, "one-letter item", letter, uint32(i))
		if want := whole[2-i].GID; letter[0].GID != want {
			t.Errorf("letter %d shaped as an item: glyph %d, want %d as in the whole text", i, letter[0].GID, want)
		}
	}

	// ItemLength 0 is the rest of the text.
	wantClusters(t, "item to the end", item(1, 0), 2, 1)

	alone := shapeText(t, tl, arabicParams(id, "\u0628"))
	if alone[0].GID == whole[1].GID {
		t.Fatalf("the font gives an isolated and a medial beh the same glyph %d: the test shows nothing", alone[0].GID)
	}
}

func TestShapeItemOutOfRange(t *testing.T) {
	tl := NewTextLayout(fontDir(t))
	id := openLayoutFont(t, tl, OpenFontRequest{Family: testFontLatin, Size: 20}).FontID
	// Three runes, six bytes.
	for _, item := range [][2]int{{-1, 1}, {0, -1}, {4, 0}, {1, 3}, {0, 6}, {1, int(^uint(0) >> 1)}} {
		_, err := tl.ShapeText(ShapingParams{Text: "\u00e9\u00e9\u00e9", FontID: id,
			ItemOffset: item[0], ItemLength: item[1]})
		if err == nil {
			t.Errorf("item offset %d length %d of a 3-rune text: no error", item[0], item[1])
		}
	}
}

// TestShapeExplicitDirection: LTR is also the zero value, which guesses the
// direction from the script. An LTR override over Arabic needs to say so.
func TestShapeExplicitDirection(t *testing.T) {
	tl := NewTextLayout(fontDir(t))
	id := openLayoutFont(t, tl, OpenFontRequest{Family: testdataFont(t, testFontArabic), Size: 40}).FontID

	params := arabicParams(id, threeBehs)
	params.Direction = LTR
	wantClusters(t, "guessed direction", shapeText(t, tl, params), 2, 1, 0)

	params.ExplicitDirection = true
	wantClusters(t, "explicit LTR", shapeText(t, tl, params), 0, 1, 2)

	params.Direction = RTL
	wantClusters(t, "explicit RTL", shapeText(t, tl, params), 2, 1, 0)

	latin := ShapingParams{Text: "abc", FontID: id, Direction: RTL, Script: ScriptLatin}
	wantClusters(t, "RTL over Latin", shapeText(t, tl, latin), 2, 1, 0)
}

// TestShapeVerticalItem: vertical directions advance along y (HarfBuzz's y
// points up) and take items like horizontal ones.
func TestShapeVerticalItem(t *testing.T) {
	tl := NewTextLayout(fontDir(t))
	id := openLayoutFont(t, tl, OpenFontRequest{Family: testFontCJK, Size: 20}).FontID
	glyphs := shapeText(t, tl, ShapingParams{Text: "\u6c38\u6c38\u6c38", FontID: id, Direction: TTB,
		ExplicitDirection: true, Script: ScriptHan, ItemOffset: 1, ItemLength: 2})
	wantClusters(t, "vertical item", glyphs, 1, 2)
	for _, g := range glyphs {
		if g.XAdvance != 0 || g.YAdvance != -20*64 {
			t.Errorf("vertical advance (%d, %d), want (0, %d)", g.XAdvance, g.YAdvance, -20*64)
		}
	}
}

// TestShapeRangedFeature: han_kerning.cc halves single brackets with 'halt'
// on one character.
func TestShapeRangedFeature(t *testing.T) {
	const full, half = 40 * 64, 20 * 64
	tl := NewTextLayout(fontDir(t))
	id := openLayoutFont(t, tl, OpenFontRequest{Family: testFontCJK, Size: 40}).FontID

	halt := func(start, end uint32) []FontFeature {
		return []FontFeature{{Tag: tag("halt"), Value: 1, Start: start, End: end}}
	}
	for _, tc := range []struct {
		name           string
		offset, length int
		features       []FontFeature
		want           []int32
	}{
		{"none", 0, 0, nil, []int32{full, full, full, full}},
		{"zero range is everywhere", 0, 0, halt(0, 0), []int32{half, half, half, half}},
		{"one character", 0, 0, halt(1, 2), []int32{full, half, full, full}},
		{"another character", 0, 0, halt(2, 3), []int32{full, full, half, full}},
		{"open end", 0, 0, halt(2, 0), []int32{full, full, half, half}},
		{"two ranges", 0, 0, append(halt(0, 1), halt(3, 4)...), []int32{half, full, full, half}},
		// The range counts from the start of the text, not of the item.
		{"in an item", 1, 2, halt(2, 3), []int32{full, half}},
		{"outside the item", 1, 2, halt(0, 1), []int32{full, full}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			glyphs := shapeText(t, tl, ShapingParams{Text: "\u300c\u300c\u300c\u300c", FontID: id,
				Script: ScriptHan, ItemOffset: tc.offset, ItemLength: tc.length, Features: tc.features})
			if len(glyphs) != len(tc.want) {
				t.Fatalf("%d glyphs, want %d", len(glyphs), len(tc.want))
			}
			for i, g := range glyphs {
				if g.XAdvance != tc.want[i] {
					t.Errorf("glyph %d: advance %d, want %d", i, g.XAdvance, tc.want[i])
				}
			}
		})
	}
}

// TestShapeUnsafeToBreak: the flag marks the clusters a line cannot be broken
// before without reshaping.
func TestShapeUnsafeToBreak(t *testing.T) {
	tl := NewTextLayout(fontDir(t))
	arabic := openLayoutFont(t, tl, OpenFontRequest{Family: testdataFont(t, testFontArabic), Size: 40}).FontID

	check := func(name, text string, want map[uint32]bool) {
		t.Helper()
		glyphs := shapeText(t, tl, arabicParams(arabic, text))
		if len(glyphs) != len(want) {
			t.Fatalf("%s: %d glyphs, want %d", name, len(glyphs), len(want))
		}
		for _, g := range glyphs {
			if g.UnsafeToBreak != want[g.Cluster] {
				t.Errorf("%s: cluster %d unsafe to break %v, want %v", name, g.Cluster, g.UnsafeToBreak, want[g.Cluster])
			}
		}
	}
	// beh joins with the beh before it; alef does not join with what follows.
	check("joined letters", "\u0628\u0628",
		map[uint32]bool{0: false, 1: true})
	check("letters that do not join", "\u0627\u0628",
		map[uint32]bool{0: false, 1: false})
}

func TestGlyphBounds(t *testing.T) {
	tl := NewTextLayout(fontDir(t))
	id := openLayoutFont(t, tl, OpenFontRequest{Family: testFontAhem, Size: 80}).FontID
	glyphs := shapeText(t, tl, ShapingParams{Text: "X ", FontID: id, Script: ScriptLatin})

	if got, want := tl.GlyphBounds(id, glyphs[0].GID), (RectF{X: 0, Y: -64, Width: 80, Height: 80}); got != want {
		t.Errorf("Ahem 'X' at 80px: bounds %+v, want %+v", got, want)
	}
	if got := tl.GlyphBounds(id, glyphs[1].GID); got != (RectF{}) {
		t.Errorf("space: bounds %+v, want none", got)
	}
	for _, unknown := range []int32{-1, id + 1, MaxFonts} {
		if got := tl.GlyphBounds(unknown, glyphs[0].GID); got != (RectF{}) {
			t.Errorf("font %d is not open: bounds %+v, want none", unknown, got)
		}
	}
}

func TestHasFeature(t *testing.T) {
	const (
		scriptHebrew = Script(0x48656272) // Hebr, in neither font
		wholeTable   = Script(0)
	)
	var defaultLang [4]byte
	japanese := tag("JAN ")

	tl := NewTextLayout(fontDir(t))
	amiri := openLayoutFont(t, tl, OpenFontRequest{Family: testdataFont(t, testFontArabic), Size: 20}).FontID
	cjk := openLayoutFont(t, tl, OpenFontRequest{Family: testFontCJK, Size: 20}).FontID

	for _, tc := range []struct {
		name    string
		font    int32
		table   LayoutTable
		feature string
		script  Script
		lang    [4]byte
		want    bool
	}{
		{"kern under latn", amiri, GPOS, "kern", ScriptLatin, defaultLang, true},
		{"kern is not under arab", amiri, GPOS, "kern", ScriptArabic, defaultLang, false},
		{"mark under arab", amiri, GPOS, "mark", ScriptArabic, defaultLang, true},
		{"mark is not under latn", amiri, GPOS, "mark", ScriptLatin, defaultLang, false},
		{"mark is not in GSUB", amiri, GSUB, "mark", ScriptArabic, defaultLang, false},
		{"unknown script falls back to DFLT", amiri, GPOS, "mark", scriptHebrew, defaultLang, true},
		{"locl is not in hani's default language", cjk, GSUB, "locl", ScriptHan, defaultLang, false},
		{"locl under hani JAN", cjk, GSUB, "locl", ScriptHan, japanese, true},
		{"unknown language falls back to the default", cjk, GSUB, "locl", ScriptHan, tag("ARA "), false},
		{"whole table", cjk, GSUB, "locl", wholeTable, defaultLang, true},
		{"halt", cjk, GPOS, "halt", ScriptHan, defaultLang, true},
		{"halt is not in GSUB", cjk, GSUB, "halt", wholeTable, defaultLang, false},
		{"no such feature", cjk, GPOS, "zzzz", wholeTable, defaultLang, false},
		{"unknown font", -1, GPOS, "halt", wholeTable, defaultLang, false},
	} {
		if got := tl.HasFeature(tc.font, tc.table, tag(tc.feature), tc.script, tc.lang); got != tc.want {
			t.Errorf("%s: %v, want %v", tc.name, got, tc.want)
		}
	}
}
