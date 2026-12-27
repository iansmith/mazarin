package textshape

import (
	"encoding/binary"
	"fmt"

	goFont "github.com/go-text/typesetting/font"
	"github.com/go-text/typesetting/language"
)

// TextLayout abstracts text shaping and layout. The default
// implementation is [HarfBuzzTextLayout], which combines HarfBuzz
// shaping with a [GlyphProvider] for glyph bitmap retrieval.
//
// Both mazarin (via [DrawContext]) and louis14 (directly) use this
// interface for text measurement and rendering.
type TextLayout interface {
	// OpenFont loads a font and registers it for shaping. Returns
	// font-level metrics including a FontID for subsequent calls.
	OpenFont(req OpenFontRequest) (FontMetrics, error)

	// OpenTemporaryFont opens a font for a single render scope.
	// Forwards to [GlyphProvider.OpenTemporaryFont]; callers must
	// pair with [CloseTemporaryFont] using the returned FontID.
	// CloseTemporaryFont is a no-op for permanent-range fontIDs (the
	// dedupe path inside the provider may return one), so a renderer
	// can defer-close every fontID it opens without inspection.
	OpenTemporaryFont(req OpenFontRequest) (FontMetrics, error)

	// CloseTemporaryFont releases a fontID returned by
	// OpenTemporaryFont. See [GlyphProvider.CloseTemporaryFont].
	CloseTemporaryFont(fontID int32) error

	// LayoutText shapes text and rasterizes each glyph, returning
	// positioned glyphs ready for compositing. Glyphs without ink are
	// left out.
	LayoutText(params ShapingParams) (*TextRun, error)

	// MeasureText shapes text and returns the total advance width
	// in fixed.Int26_6 units. No rasterization is performed.
	MeasureText(params ShapingParams) (int32, error)

	// ShapeText shapes text and returns per-glyph IDs and advances
	// without rasterization. Used by the paragraph layout adapter to
	// build boxesandglue node lists from shaped glyph data.
	ShapeText(params ShapingParams) (ShapedRun, error)

	// GlyphBounds returns the bounds of a shaped glyph in pixels, y down,
	// relative to its origin on the baseline: the box of the outline's
	// points, not rounded to pixels. It contains the ink, and is larger
	// where a curve's control point lies outside the curve.
	// Of a glyph drawn from a colour bitmap it is the whole pixels that
	// the scaled bitmap touches.
	// Empty for a glyph without ink or an unknown font.
	GlyphBounds(fontID int32, gid uint32) RectF

	// HasFeature reports whether the font's GSUB or GPOS table has the
	// feature for the script and the OpenType language system (e.g.
	// {'J','A','N',' '}; zero for the script's default one). A script or
	// language the table lacks falls back as it does when shaping. Script 0
	// asks about the whole table, whatever the script and language.
	// ScriptCommon is not guessed from a text as in shaping: pass the run's
	// own script. For 'vert', pass script 0: vertical shaping falls back to
	// any script's 'vert' when the run's own script has none.
	HasFeature(fontID int32, table LayoutTable, feature [4]byte, script Script, langSys [4]byte) bool

	// CachedFontMetrics returns the FontMetrics for a previously
	// opened font. Returns zero-value if fontID has not been opened.
	CachedFontMetrics(fontID int32) FontMetrics

	// RegisterBuffer registers a parsed font buffer with the underlying
	// [GlyphProvider] under (family, variant). Used for CSS @font-face
	// fonts, which are fetched/decompressed by the caller and shaped
	// in-process. See [GlyphProvider.RegisterBuffer] for details.
	RegisterBuffer(family string, variant int32, data []byte) error
}

// openedFont tracks a font that has been opened via HarfBuzzTextLayout.
type openedFont struct {
	fontID  int32
	metrics FontMetrics
	face    *goFont.Face
	size    int32
	strikes []goFont.BitmapSize // of the embedded bitmaps; most fonts have none
}

// HarfBuzzTextLayout implements [TextLayout] using HarfBuzz shaping
// via go-text/typesetting and a [GlyphProvider] for glyph bitmaps.
//
// It supports both in-process rasterization ([DirectGlyphProvider]
// for darwin) and fontsvc IPC (mazarin's FontClient).
type HarfBuzzTextLayout struct {
	shaper   *HarfBuzzShaper
	provider GlyphProvider
	fonts    [MaxFonts]*openedFont
	cache    *shapeCache
	// slotGeneration counts, per fontID, how often the provider has handed
	// the layout that ID for another font. It is part of the shape cache
	// key, so runs shaped with a slot's earlier font are never returned for
	// its current one.
	slotGeneration [MaxFonts]uint32
	// transformed holds glyph masks rasterized through a draw matrix, colour
	// glyphs, and all masks without anti-aliasing.
	transformed transformedGlyphCache
}

// NewTextLayout creates a [HarfBuzzTextLayout] that loads fonts from
// fontDir using a [DirectGlyphProvider] for in-process rasterization.
func NewTextLayout(fontDir string) *HarfBuzzTextLayout {
	return &HarfBuzzTextLayout{
		shaper:   NewHarfBuzzShaper(),
		provider: NewDirectGlyphProvider(fontDir),
		cache:    newShapeCache(ShapeCacheSize),
	}
}

// NewTextLayoutWithProvider creates a [HarfBuzzTextLayout] using the
// given [GlyphProvider]. Use this when you need a custom provider
// (e.g., mazarin's FontClient backed by fontsvc IPC).
func NewTextLayoutWithProvider(provider GlyphProvider) *HarfBuzzTextLayout {
	return &HarfBuzzTextLayout{
		shaper:   NewHarfBuzzShaper(),
		provider: provider,
		cache:    newShapeCache(ShapeCacheSize),
	}
}

// OpenFont opens a font and registers it with both the shaper and
// the glyph provider. Returns font-level metrics.
func (tl *HarfBuzzTextLayout) OpenFont(req OpenFontRequest) (FontMetrics, error) {
	if err := tl.checkVariations(req); err != nil {
		return FontMetrics{}, err
	}
	metrics, err := tl.provider.OpenFont(req)
	if err != nil {
		return FontMetrics{}, err
	}
	tl.registerOpenedFont(metrics, req.Size)
	return metrics, nil
}

// checkVariations fails for a request with variations when the provider
// would open the font without them.
func (tl *HarfBuzzTextLayout) checkVariations(req OpenFontRequest) error {
	if len(req.Variations) == 0 {
		return nil
	}
	if p, ok := tl.provider.(VariableGlyphProvider); ok && p.SupportsVariations() {
		return nil
	}
	return fmt.Errorf("open font %s: the glyph provider does not support variations", req.Family)
}

// OpenTemporaryFont forwards to the provider's temp-pool open. Fontsvc-side
// fontIDs returned through the temp pool may have wm.TempFontIDBase (0x1000)
// OR'd in; with the current FontSvcGlyphProvider fallback path that never
// happens (returns permanent-range fontIDs only). The shaper registration
// path here is conservative: it only registers in-range IDs, so when the
// real temp-pool IPC lands we'll either widen MaxFonts or move to a sparse
// map keyed by fontID. Both options preserve this method's semantics.
func (tl *HarfBuzzTextLayout) OpenTemporaryFont(req OpenFontRequest) (FontMetrics, error) {
	if err := tl.checkVariations(req); err != nil {
		return FontMetrics{}, err
	}
	metrics, err := tl.provider.OpenTemporaryFont(req, nil)
	if err != nil {
		return FontMetrics{}, err
	}
	tl.registerOpenedFont(metrics, req.Size)
	return metrics, nil
}

// CloseTemporaryFont forwards to the provider, which may release the slot
// and give its fontID to the next font opened (see registerOpenedFont).
// No-op for permanent fontIDs.
func (tl *HarfBuzzTextLayout) CloseTemporaryFont(fontID int32) error {
	return tl.provider.CloseTemporaryFont(fontID)
}

// registerOpenedFont stages a freshly-returned font with the HarfBuzz
// shaper unless the layout already holds that font at this fontID. Bounded
// by MaxFonts; out-of-range IDs (temp-pool with 0x1000 bit, once the real
// IPC lands) skip registration here and would route through whatever
// expanded scheme replaces the fixed-size tl.fonts table.
//
// A provider reuses the fontID of a closed temporary font for the next font
// it opens (DirectGlyphProvider.CloseTemporaryFont, allocFontID). So a
// fontID the layout knows can come back from an open for another face or
// size, whoever closed the old font: the layout then registers the new font
// in place of the old one. It learns this only from its own opens: a layout
// that keeps using a fontID another layout on the provider has closed and
// reused still shapes with the old font.
// The face is the font's identity here, so a temporary font that is closed
// and opened again is registered afresh when the provider parsed it again
// (no other slot kept its face), and its cached runs are shaped again.
func (tl *HarfBuzzTextLayout) registerOpenedFont(metrics FontMetrics, size int32) {
	if metrics.FontID < 0 || metrics.FontID >= MaxFonts {
		return
	}
	face := tl.provider.Face(metrics.FontID)
	of := tl.fonts[metrics.FontID]
	if of != nil && of.face == face && of.size == size {
		of.metrics = metrics
		return
	}
	tl.shaper.RegisterFont(metrics.FontID, face, size)
	tl.fonts[metrics.FontID] = &openedFont{
		fontID:  metrics.FontID,
		metrics: metrics,
		face:    face,
		size:    size,
		strikes: reachableStrikes(face.BitmapSizes()),
	}
	if of != nil {
		// After the new font is in place, so that a run shaped meanwhile
		// with the old one is cached under the old generation.
		tl.slotGeneration[metrics.FontID]++
		// Its keys hold faces, and this was the layout's last use of one.
		tl.transformed.reset()
	}
}

// serializeFeatures returns a stable string key for a FontFeature slice.
func serializeFeatures(features []FontFeature) string {
	if len(features) == 0 {
		return ""
	}
	var scratch [128]byte // 8 features without a heap allocation
	buf := scratch[:0]
	for _, f := range features {
		buf = append(buf, f.Tag[:]...)
		buf = binary.BigEndian.AppendUint32(buf, f.Value)
		buf = binary.BigEndian.AppendUint32(buf, f.Start)
		buf = binary.BigEndian.AppendUint32(buf, f.End)
	}
	return string(buf)
}

// shapeWithCache shapes params, using the LRU cache to avoid reshaping
// identical runs.
func (tl *HarfBuzzTextLayout) shapeWithCache(params ShapingParams) (ShapedRun, error) {
	key := shapeCacheKey{
		text:              params.Text,
		itemOffset:        params.ItemOffset,
		itemLength:        params.ItemLength,
		fontID:            params.FontID,
		slotGen:           tl.slotGenerationOf(params.FontID),
		direction:         params.Direction,
		explicitDirection: params.ExplicitDirection,
		script:            params.Script,
		language:          params.Language,
		features:          serializeFeatures(params.Features),
	}
	if run, ok := tl.cache.get(key); ok {
		return run, nil
	}
	run, err := tl.shaper.Shape(params)
	if err != nil {
		return ShapedRun{}, err
	}
	tl.cache.put(key, run)
	return run, nil
}

// slotGenerationOf is the generation of fontID's slot, 0 for an ID outside
// the table (which the shaper rejects).
func (tl *HarfBuzzTextLayout) slotGenerationOf(fontID int32) uint32 {
	if fontID < 0 || fontID >= MaxFonts {
		return 0
	}
	return tl.slotGeneration[fontID]
}

// LayoutText shapes the text and rasterizes each glyph, returning
// a TextRun with positioned glyphs ready for compositing.
func (tl *HarfBuzzTextLayout) LayoutText(params ShapingParams) (*TextRun, error) {
	run, err := tl.shapeWithCache(params)
	if err != nil {
		return nil, err
	}

	of := tl.openedFont(params.FontID)
	if of == nil {
		return nil, err
	}

	glyphs := make([]PositionedGlyph, 0, len(run.Glyphs))
	penX, penY := params.StartPenX, int32(0) // fixed.Int26_6 pen position

	for _, sg := range run.Glyphs {
		// Pixel position: pen plus shaping offset, both fixed.Int26_6.
		g, err := tl.placeGlyph(params.FontID, sg.GID, (penX+sg.XOffset)>>6, (penY+sg.YOffset)>>6)
		if err != nil {
			return nil, err
		}
		if g.Width > 0 || g.color != nil {
			g.Cluster = sg.Cluster
			glyphs = append(glyphs, g)
		}

		penX += sg.XAdvance
		penY += sg.YAdvance
	}

	return &TextRun{
		Glyphs:       glyphs,
		TotalAdvance: penX,
		Ascent:       of.metrics.Ascent,
		Descent:      of.metrics.Descent,
		LineHeight:   of.metrics.Height,
		Direction:    params.Direction,
	}, nil
}

// placeGlyph returns a glyph whose origin is at pixel (x, y): the font's colour
// bitmap or else the provider's mask, and the zero value for a glyph without
// ink. The mask is grid-fitted to whole pixels (RenderGlyph), so rounding the
// pen is the caller's part. A provider's mask is anti-aliased: without that
// ([SetFontAntiAlias]) the mask is the layout's own.
func (tl *HarfBuzzTextLayout) placeGlyph(fontID int32, gid uint32, x, y int32) (PositionedGlyph, error) {
	if of := tl.openedFont(fontID); of != nil && len(of.strikes) > 0 {
		size, hasBitmap := float32(of.size), of.hasBitmap
		if shouldDrawAsPath(of.size, IdentityMatrix()) {
			hasBitmap = of.hasBitmapAsPath
		}
		if hasBitmap(gid, size) {
			g := tl.transformedGlyph(of, size, gid, identityGlyphMatrix).color
			if g.bounds.Empty() {
				return PositionedGlyph{}, nil
			}
			return PositionedGlyph{X: x, Y: y, GID: gid, color: g}, nil
		}
	}
	gi, alpha, err := tl.glyphMask(fontID, gid)
	if err != nil || gi == nil || gi.Width == 0 || gi.Height == 0 {
		return PositionedGlyph{}, err
	}
	return PositionedGlyph{
		X:      x + int32(gi.DrMinX),
		Y:      y + int32(gi.DrMinY),
		Width:  gi.Width,
		Height: gi.Height,
		Alpha:  alpha,
		GID:    gid,
	}, nil
}

// glyphMask returns the mask of a glyph that placeGlyph draws from its outline.
func (tl *HarfBuzzTextLayout) glyphMask(fontID int32, gid uint32) (*GlyphInfo, []byte, error) {
	if of := tl.openedFont(fontID); of != nil && !fontAntiAlias() {
		size := float32(of.size)
		if of.hasBitmap(gid, size) { // which transformedGlyph would return
			info, alpha := renderGlyph(of.face, goFont.GID(gid), of.scale(), false)
			return info, alpha, nil
		}
		g := tl.transformedGlyph(of, size, gid, identityGlyphMatrix)
		return &g.info, g.alpha, nil
	}
	return tl.provider.GlyphByGID(fontID, gid)
}

// CachedFontMetrics returns the FontMetrics for a previously opened font.
// Returns zero-value FontMetrics if fontID has not been opened.
func (tl *HarfBuzzTextLayout) CachedFontMetrics(fontID int32) FontMetrics {
	of := tl.openedFont(fontID)
	if of == nil {
		return FontMetrics{}
	}
	return of.metrics
}

// openedFont returns the font the layout holds at fontID, nil if none.
func (tl *HarfBuzzTextLayout) openedFont(fontID int32) *openedFont {
	if fontID < 0 || fontID >= MaxFonts {
		return nil
	}
	return tl.fonts[fontID]
}

// scale is the font's pixels per font unit, as the providers compute it.
func (of *openedFont) scale() float32 {
	return float32(of.size) / float32(of.face.Upem())
}

// ShapeText shapes text and returns per-glyph IDs and advances without
// rasterization. This exposes the cached shaping results that MeasureText
// and LayoutText use internally.
func (tl *HarfBuzzTextLayout) ShapeText(params ShapingParams) (ShapedRun, error) {
	return tl.shapeWithCache(params)
}

// RegisterBuffer forwards a font buffer registration to the underlying
// GlyphProvider. After this call, OpenFont(family, variant, size) uses
// the registered buffer instead of resolving via filesystem or fontsvc IPC.
func (tl *HarfBuzzTextLayout) RegisterBuffer(family string, variant int32, data []byte) error {
	return tl.provider.RegisterBuffer(family, variant, data)
}

// MeasureText shapes the text and returns the total advance width
// in fixed.Int26_6 units. No rasterization is performed.
func (tl *HarfBuzzTextLayout) MeasureText(params ShapingParams) (int32, error) {
	run, err := tl.shapeWithCache(params)
	if err != nil {
		return 0, err
	}

	var total int32
	for _, sg := range run.Glyphs {
		total += sg.XAdvance
	}
	return total, nil
}

// GlyphBounds implements [TextLayout].
func (tl *HarfBuzzTextLayout) GlyphBounds(fontID int32, gid uint32) RectF {
	of := tl.openedFont(fontID)
	if of == nil {
		return RectF{}
	}
	// Text drawn as paths is measured so too (SkStrikeSpec::MakeCanonicalized,
	// src/core/SkStrikeSpec.cpp:69-89, for SkFont::getWidthsBounds,
	// src/core/SkFont.cpp:245 @ skia 0426edc17189413179d678b2cb18ba27d97a364b).
	if shouldDrawAsPath(of.size, IdentityMatrix()) {
		return of.glyphBounds(gid, outlineTextSize)
	}
	return of.glyphBounds(gid, float32(of.size))
}

// glyphBounds is the box of glyph gid at the font's size, y down, relative to
// its origin. That of a colour bitmap is in whole pixels at strikeSize pixels
// per em, scaled to the font's size.
func (of *openedFont) glyphBounds(gid uint32, strikeSize float32) RectF {
	if g := of.colorGlyph(gid, strikeSize, identityGlyphMatrix); g != nil {
		px := func(pixels int) float64 { return float64(pixels) * float64(of.size) / float64(strikeSize) }
		return RectF{X: px(g.bounds.Min.X), Y: px(g.bounds.Min.Y), Width: px(g.bounds.Dx()), Height: px(g.bounds.Dy())}
	}
	outline, ok := glyphOutline(of.face, goFont.GID(gid))
	if !ok {
		return RectF{}
	}
	box := outlineBox(outline)
	// In float64: openedFont.scale is already rounded to float32.
	px := func(units float32) float64 {
		return float64(units) * float64(of.size) / float64(of.face.Upem())
	}
	return RectF{X: px(box.minX), Y: -px(box.maxY), Width: px(box.maxX - box.minX), Height: px(box.maxY - box.minY)}
}

// HasFeature implements [TextLayout].
func (tl *HarfBuzzTextLayout) HasFeature(fontID int32, table LayoutTable, feature [4]byte, script Script, langSys [4]byte) bool {
	of := tl.openedFont(fontID)
	if of == nil {
		return false
	}
	layout := &of.face.GSUB.Layout
	if table == GPOS {
		layout = &of.face.GPOS.Layout
	}
	return layoutHasFeature(layout, otTag(feature), language.Script(script), langSys)
}
