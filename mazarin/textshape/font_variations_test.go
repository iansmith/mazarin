package textshape

import (
	"bytes"
	"os"
	"reflect"
	"testing"
)

const (
	testFontVariable  = "NotoSerif-VariableFont_wdth,wght.ttf" // filename as family
	testFontUnderline = "UnderlineTest-VF.ttf"
)

func axis(name string, value float32) FontVariation {
	return FontVariation{Tag: tag(name), Value: value}
}

func openVariable(t *testing.T, tl *HarfBuzzTextLayout, size int32, v ...FontVariation) int32 {
	t.Helper()
	return openLayoutFont(t, tl, OpenFontRequest{Family: testFontVariable, Size: size, Variations: v}).FontID
}

// TestVariationsAreFontsOfTheirOwn: two axis settings of one font share no
// slot, shaped run, glyph mask or bounds, and leave the plain font alone.
func TestVariationsAreFontsOfTheirOwn(t *testing.T) {
	const text = "Hamburg"
	tl := NewTextLayout(fontDir(t))
	type seen struct {
		advance int32
		mask    []byte
		bounds  RectF
		rotated []byte
	}
	look := func(id int32) seen {
		t.Helper()
		params := ShapingParams{Text: text, FontID: id, Script: ScriptLatin}
		advance := measureText(t, tl, params)
		gid := shapeText(t, tl, params)[0].GID
		_, mask, err := tl.provider.GlyphByGID(id, gid)
		if err != nil {
			t.Fatal(err)
		}
		of := tl.openedFont(id)
		rotated := tl.transformedGlyph(of.face, of.scale(), gid, glyphMatrix{xx: 0.8, yx: 0.6, xy: -0.6, yy: 0.8})
		return seen{advance, mask, tl.GlyphBounds(id, gid), rotated.alpha}
	}

	plain := openVariable(t, tl, 40)
	before := look(plain)
	thin, black := openVariable(t, tl, 40, axis("wght", 100)), openVariable(t, tl, 40, axis("wght", 900))
	if plain == thin || plain == black || thin == black {
		t.Fatalf("font IDs %d (plain), %d (wght 100), %d (wght 900), want three", plain, thin, black)
	}
	fonts := []struct {
		name string
		seen
	}{{"plain", before}, {"wght 100", look(thin)}, {"wght 900", look(black)}}
	for i, a := range fonts {
		for _, b := range fonts[i+1:] {
			if a.advance == b.advance {
				t.Errorf("%s and %s: the same advance %d", a.name, b.name, a.advance)
			}
			if bytes.Equal(a.mask, b.mask) {
				t.Errorf("%s and %s: the same glyph mask", a.name, b.name)
			}
			if a.bounds == b.bounds {
				t.Errorf("%s and %s: the same glyph bounds %+v", a.name, b.name, a.bounds)
			}
			if bytes.Equal(a.rotated, b.rotated) {
				t.Errorf("%s and %s: the same transformed glyph mask", a.name, b.name)
			}
		}
	}
	if after := look(plain); !reflect.DeepEqual(after, before) {
		t.Errorf("opening the variations changed the plain font: %+v, was %+v", after.bounds, before.bounds)
	}
}

// TestVariationsIdentity: requests for the same settings are the same font.
func TestVariationsIdentity(t *testing.T) {
	tl := NewTextLayout(fontDir(t))
	open := func(size int32, v ...FontVariation) int32 {
		t.Helper()
		return openVariable(t, tl, size, v...)
	}
	condensed := open(20, axis("wght", 700), axis("wdth", 75))
	if got := open(20, axis("wdth", 75), axis("wght", 700)); got != condensed {
		t.Errorf("the same axes in another order: font %d, want %d", got, condensed)
	}
	// The last setting of an axis wins, as in Skia.
	if got := open(20, axis("wght", 100), axis("wdth", 75), axis("wght", 700)); got != condensed {
		t.Errorf("wght set twice, last to 700: font %d, want %d", got, condensed)
	}
	if got := open(20, axis("wght", 700), axis("wdth", 75), axis("ZZZZ", 5)); got != condensed {
		t.Errorf("an axis the font lacks: font %d, want %d", got, condensed)
	}
	if black, over := open(20, axis("wght", 900)), open(20, axis("wght", 5000)); over != black {
		t.Errorf("wght past its maximum: font %d, want the maximum's %d", over, black)
	}
	if got := open(20, axis("wght", 700)); got == condensed {
		t.Errorf("one axis fewer: the same font %d", got)
	}
	plain := open(20)
	if got, want := open(20, []FontVariation{}...), plain; got != want {
		t.Errorf("empty settings: font %d, want the plain font %d", got, want)
	}

	// Another size of the same settings has the same design.
	big := open(40, axis("wdth", 75), axis("wght", 700))
	measure := func(id int32) int32 {
		return measureText(t, tl, ShapingParams{Text: "H", FontID: id, Script: ScriptLatin})
	}
	if d := measure(big) - 2*measure(condensed); d < -2 || d > 2 {
		t.Errorf("40px advance %d, want twice the 20px one %d", measure(big), measure(condensed))
	}
}

// TestVariationsLastSettingApplies: the axis value used is the last one, not
// only the slot's key.
func TestVariationsLastSettingApplies(t *testing.T) {
	advance := func(v ...FontVariation) int32 {
		tl := NewTextLayout(fontDir(t))
		id := openVariable(t, tl, 40, v...)
		return measureText(t, tl, ShapingParams{Text: "Hamburg", FontID: id, Script: ScriptLatin})
	}
	want := advance(axis("wght", 900))
	if got := advance(axis("wght", 100), axis("wght", 900)); got != want {
		t.Errorf("wght 100 then 900: advance %d, want %d", got, want)
	}
	if want == advance() {
		t.Error("wght 900 has the plain font's advance")
	}
}

// TestVariationsMetrics: MVAR moves the underline and the line metrics.
func TestVariationsMetrics(t *testing.T) {
	const size, upem = 2048, 2048 // one font unit is one pixel
	data, err := os.ReadFile(testdataFont(t, testFontUnderline))
	if err != nil {
		t.Fatal(err)
	}
	tl := NewTextLayout(fontDir(t))
	if err := tl.RegisterBuffer("Underline", 0, data); err != nil {
		t.Fatal(err)
	}
	// The same font whose MVAR moves the ascender and descender instead.
	line := bytes.Replace(bytes.Replace(data, []byte("undo"), []byte("hasc"), 1), []byte("unds"), []byte("hdsc"), 1)
	if err := tl.RegisterBuffer("Line", 0, line); err != nil {
		t.Fatal(err)
	}
	open := func(family string, v ...FontVariation) FontMetrics {
		return openLayoutFont(t, tl, OpenFontRequest{Family: family, Size: size, Variations: v})
	}

	// The post table has -150 and 100. A plain open of a variable font is no
	// base to compare with: go-text adds up a metric's MVAR deltas for it.
	base := open("Underline")
	low, thick := open("Underline", axis("UNDO", 1000)), open("Underline", axis("UNDS", 1000))
	if got, want := low.UnderlinePosition, int32((-150-150)*64); got != want {
		t.Errorf("UNDO 1000: underline position %d, want %d", got, want)
	}
	if got, want := thick.UnderlineThickness, int32((100+100)*64); got != want {
		t.Errorf("UNDS 1000: underline thickness %d, want %d", got, want)
	}
	wantLine(t, "UNDO 1000 on the underline", low, base.Ascent/64, base.Descent/64, base.Height/64)

	// hhea is 1900 / -500 / 0; UNDO 1000 is hasc -150, UNDO 0 is hasc +135
	// and UNDS 1000 is hdsc +100.
	wantLine(t, "default", open("Line"), 1900, 500, 2400)
	wantLine(t, "hasc -150", open("Line", axis("UNDO", 1000)), 1750, 500, 2250)
	wantLine(t, "hasc +135, hdsc +100", open("Line", axis("UNDO", 0), axis("UNDS", 1000)), 2035, 400, 2435)
}

// wantLine checks line metrics given in whole pixels.
func wantLine(t *testing.T, what string, m FontMetrics, ascent, descent, height int32) {
	t.Helper()
	if m.Ascent != ascent*64 || m.Descent != descent*64 || m.Height != height*64 {
		t.Errorf("%s: ascent %d descent %d height %d, want %d %d %d (26.6)", what,
			m.Ascent, m.Descent, m.Height, ascent*64, descent*64, height*64)
	}
}

// TestVariationsTemporaryFont: a temporary varied font shares the file of the
// plain one, and closing either leaves the other usable.
func TestVariationsTemporaryFont(t *testing.T) {
	tl := NewTextLayout(fontDir(t))
	open := func(v ...FontVariation) int32 {
		m, err := tl.OpenTemporaryFont(OpenFontRequest{Family: testFontVariable, Size: 30, Variations: v})
		if err != nil {
			t.Fatal(err)
		}
		return m.FontID
	}
	draw := func(id int32, text string) {
		t.Helper()
		run, err := tl.LayoutText(ShapingParams{Text: text, FontID: id, Script: ScriptLatin})
		if err != nil {
			t.Fatal(err)
		}
		if len(run.Glyphs) == 0 {
			t.Errorf("font %d draws nothing", id)
		}
	}
	plain, bold := open(), open(axis("wght", 900))
	if plain == bold {
		t.Fatalf("the varied font has the plain font's ID %d", plain)
	}
	tl.CloseTemporaryFont(plain)
	draw(bold, "\u03a9\u0416") // not in the tier-1 cache: read from the file
	light := open(axis("wght", 200))
	tl.CloseTemporaryFont(bold)
	draw(light, "\u03a9\u0416")
	tl.CloseTemporaryFont(light)
}

// TestVariationsOfAStaticFont: a font without axes ignores them, and stays
// the one font.
func TestVariationsOfAStaticFont(t *testing.T) {
	tl := NewTextLayout(fontDir(t))
	plain := openLayoutFont(t, tl, OpenFontRequest{Family: testFontAhem, Size: 20})
	varied := openLayoutFont(t, tl, OpenFontRequest{Family: testFontAhem, Size: 20, Variations: []FontVariation{axis("wght", 900)}})
	if varied != plain {
		t.Errorf("font %+v, want %+v", varied, plain)
	}
}

// plainProvider hides that the provider it wraps supports variations.
type plainProvider struct{ GlyphProvider }

// TestVariationsUnsupportedProvider: a provider that cannot vary a font would
// return the plain one, so the open fails instead.
func TestVariationsUnsupportedProvider(t *testing.T) {
	tl := NewTextLayoutWithProvider(plainProvider{NewDirectGlyphProvider(fontDir(t))})
	req := OpenFontRequest{Family: testFontVariable, Size: 20}
	if _, err := tl.OpenFont(req); err != nil {
		t.Fatalf("OpenFont without variations: %v", err)
	}
	req.Variations = []FontVariation{axis("wght", 900)}
	if _, err := tl.OpenFont(req); err == nil {
		t.Error("OpenFont with variations: no error")
	}
	if _, err := tl.OpenTemporaryFont(req); err == nil {
		t.Error("OpenTemporaryFont with variations: no error")
	}
}
