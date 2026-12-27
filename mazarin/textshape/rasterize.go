package textshape

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"image"
	"math"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"syscall"

	goFont "github.com/go-text/typesetting/font"
	ot "github.com/go-text/typesetting/font/opentype"
	ottables "github.com/go-text/typesetting/font/opentype/tables"
	"golang.org/x/image/vector"
)

// glyphOutline returns the outline every route draws, in font units, y up.
// false for a glyph without one and for an ID past sfnt's 16 bits.
func glyphOutline(face *goFont.Face, gid goFont.GID) (goFont.GlyphOutline, bool) {
	if gid > math.MaxUint16 {
		return goFont.GlyphOutline{}, false
	}
	outline, ok := face.GlyphDataOutline(uint16(gid))
	return outline, ok && len(outline.Segments) > 0
}

// controlBox is the box around an outline's points, control points included,
// in font units, y up.
type controlBox struct {
	minX, minY, maxX, maxY float32
}

// outlineBox returns the control box of an outline that has segments.
func outlineBox(outline goFont.GlyphOutline) controlBox {
	first := outline.Segments[0].Args[0]
	box := controlBox{first.X, first.Y, first.X, first.Y}
	for i := range outline.Segments {
		for _, pt := range outline.Segments[i].ArgsSlice() {
			box.minX, box.maxX = min(box.minX, pt.X), max(box.maxX, pt.X)
			box.minY, box.maxY = min(box.minY, pt.Y), max(box.maxY, pt.Y)
		}
	}
	return box
}

// RenderGlyph rasterizes a glyph by GID using outline segments from the
// go-text Face, producing an alpha bitmap. scale is pointSize / upem.
// Returns nil info if the glyph has no renderable outline.
func RenderGlyph(face *goFont.Face, gid goFont.GID, scale float32) (*GlyphInfo, []byte) {
	return renderGlyph(face, gid, scale, true)
}

// renderGlyph is [RenderGlyph], with a mask whose edges are anti-aliased or not.
func renderGlyph(face *goFont.Face, gid goFont.GID, scale float32, antiAlias bool) (*GlyphInfo, []byte) {
	// Get advance width.
	advFontUnits := face.HorizontalAdvance(gid)
	advFixed := int32(advFontUnits * scale * 64) // fixed.Int26_6

	outline, ok := glyphOutline(face, gid)
	if !ok {
		// Space or glyph with no outline -- return info with zero dimensions.
		return &GlyphInfo{Advance: advFixed}, nil
	}
	if !antiAlias {
		outline, scale = snapOutline(outline, scale)
	}

	// Scale segments from font units to pixels and find bounding box.
	// Font coords: Y up. Screen coords: Y down. Flip Y.
	box := outlineBox(outline)
	minX, maxX := box.minX*scale, box.maxX*scale
	minY, maxY := -box.maxY*scale, -box.minY*scale

	// Grid-fit the vertical extent so the glyph's device-pixel rows are not
	// split by a fractional top edge. FreeType (and Skia's glyph pipeline
	// built on it) hint/grid-fit the outline before rasterizing so that a
	// glyph whose design height is an integral number of pixels — e.g. the
	// Ahem test font, whose em box is exactly font-size px tall — lands on
	// whole bitmap rows with fully-opaque interior. Without grid-fitting, a
	// fractional minY (Ahem ascent at 16px is 12.797px, so minY = -12.797)
	// would place the outline's top edge partway down mask row 0, spreading
	// the em box across an extra antialiased row (top ~0.8 coverage, bottom
	// ~0.2) — a visible seam once the mask composites onto the page. See
	// LOU-367. No Blink analog at the layout level: this is rasterizer-stage
	// grid-fitting, the louis14 equivalent of Skia's Freetype hinting.
	//
	// The snap: rasterize with the y origin at the EXACT fractional top edge
	// (offY = minY), mapping that edge to mask row 0.0, and hand the compositor
	// a ROUNDED placement offset (DrMinY = round(minY)). The fractional part is
	// thereby absorbed into the mask rather than leaking into per-row coverage.
	// This holds only because the compositor adds DrMinY to an already-INTEGER
	// pen: placeGlyph takes whole pixels, and fontcache/face.go floors via
	// `dot.Y.Floor()`. Integer pen + integer DrMinY means mask row 0 always
	// lands on a whole device row. Rounding minY rather than flooring it only
	// picks the nearer of the two integer placements, bounding the placement
	// error at 0.5px instead of 1px.
	//
	// Pixel bounds, with 1px of trailing padding for anti-aliasing.
	pixMinX := int(math.Floor(float64(minX)))
	pixMaxX := int(math.Ceil(float64(maxX))) + 1
	pixMinY := int(math.Round(float64(minY)))

	w := pixMaxX - pixMinX
	// Mask height spans from the exact top edge (row 0) down to the outline's
	// bottom, plus 1px AA padding — measured from minY, not the rounded
	// pixMinY, so the mask fully contains the grid-fitted outline regardless of
	// the rounding direction. No top padding is needed: the outline cannot
	// cross row 0, since minY bounds the control points and a Bezier is
	// contained in their convex hull.
	h := int(math.Ceil(float64(maxY-minY))) + 1
	if w <= 0 || h <= 0 {
		return &GlyphInfo{Advance: advFixed}, nil
	}

	// Rasterize outline to alpha bitmap. X keeps the existing floor-based
	// origin, and is deliberately NOT grid-fitted — not because it is immune:
	// offX = floor(minX) leaves the left edge at minX-floor(minX) in [0,1), the
	// same fractional split the Y path had before this change. It just doesn't
	// bite for the case here, where the horizontal origin is already integral
	// while minY is fractional (minY derives from the font-wide ascent).
	// Snapping X too would distort glyph shape and inter-glyph spacing on real
	// fonts, so leave it — revisit only with a case that shows an actual
	// vertical seam.
	r := newOutlineRasterizer(w, h, antiAlias)
	offX := float32(pixMinX)
	offY := minY
	for _, seg := range outline.Segments {
		switch seg.Op {
		case ot.SegmentOpMoveTo:
			r.MoveTo(seg.Args[0].X*scale-offX, -seg.Args[0].Y*scale-offY)
		case ot.SegmentOpLineTo:
			r.LineTo(seg.Args[0].X*scale-offX, -seg.Args[0].Y*scale-offY)
		case ot.SegmentOpQuadTo:
			r.QuadTo(
				seg.Args[0].X*scale-offX, -seg.Args[0].Y*scale-offY,
				seg.Args[1].X*scale-offX, -seg.Args[1].Y*scale-offY,
			)
		case ot.SegmentOpCubeTo:
			r.CubeTo(
				seg.Args[0].X*scale-offX, -seg.Args[0].Y*scale-offY,
				seg.Args[1].X*scale-offX, -seg.Args[1].Y*scale-offY,
				seg.Args[2].X*scale-offX, -seg.Args[2].Y*scale-offY,
			)
		}
	}

	alpha := r.draw(w, h)

	// DrMinY is the integer (rounded) top edge used by the compositor to
	// place the grid-fitted mask; DrMaxY stays consistent as DrMinY + Height.
	return &GlyphInfo{
		Advance: advFixed,
		DrMinX:  int16(pixMinX),
		DrMinY:  int16(pixMinY),
		DrMaxX:  int16(pixMinX + w),
		DrMaxY:  int16(pixMinY + h),
		Width:   uint16(w),
		Height:  uint16(h),
	}, alpha
}

// outlineRasterizer paints the mask of an outline from its segments, which are in
// pixels of the mask, y down. Its two callers each work the points out in the call
// itself: through a shared function arm64 rounds them differently, which changes
// anti-aliased masks by up to 5 of 255.
type outlineRasterizer interface {
	MoveTo(ax, ay float32)
	LineTo(bx, by float32)
	QuadTo(bx, by, cx, cy float32)
	CubeTo(bx, by, cx, cy, dx, dy float32)
	draw(w, h int) []byte
}

// newOutlineRasterizer returns the rasterizer of a w×h mask.
func newOutlineRasterizer(w, h int, antiAlias bool) outlineRasterizer {
	if !antiAlias {
		return &scanRasterizer{}
	}
	return coverageRasterizer{vector.NewRasterizer(w, h)}
}

// coverageRasterizer gives each pixel the part of it that the outline covers.
type coverageRasterizer struct{ *vector.Rasterizer }

func (r coverageRasterizer) draw(w, h int) []byte {
	alpha := image.NewAlpha(image.Rect(0, 0, w, h))
	r.Draw(alpha, alpha.Bounds(), image.Opaque, image.Point{})
	return alpha.Pix
}

// tier2Glyph holds a glyph rendered on-demand that didn't fit in
// the tier-1 cache (overflow or ligature GID).
type tier2Glyph struct {
	info  GlyphInfo
	alpha []byte
}

// directFont tracks a font loaded by DirectGlyphProvider.
type directFont struct {
	face     *goFont.Face
	scale    float32
	family   string
	variant  int32
	size     int32
	fontData []byte                 // mmap'd font file (backing face)
	cache    []byte                 // tier-1 glyph cache (V2 format)
	tier2    map[uint32]*tier2Glyph // overflow/ligature glyphs
	// isTemporary is set when this slot was allocated by OpenTemporaryFont
	// (and not subsequently upgraded by an OpenFont caller). Only temporary
	// slots are released by CloseTemporaryFont — permanent slots survive
	// across temporary-close passes so that long-lived callers of OpenFont
	// (e.g. louis14's pkg/text.fontIDCache) don't end up holding fontIDs
	// to nilled slots after a render scope closes.
	isTemporary bool
}

// registeredFace holds a font face that was registered by buffer
// (e.g. CSS @font-face) rather than resolved via filesystem.
type registeredFace struct {
	face     *goFont.Face
	fontData []byte // caller-owned buffer; provider holds reference
}

// regKey identifies a registered face by family + variant.
type regKey struct {
	family  string
	variant int32
}

// DirectGlyphProvider implements [GlyphProvider] using in-process
// rasterization via [RenderGlyph]. This is the provider used on darwin
// where fonts are loaded and rasterized directly, without fontsvc IPC.
type DirectGlyphProvider struct {
	fontDir    string
	fontIndex  *FontIndex
	fonts      [MaxFonts]*directFont
	regMu      sync.Mutex
	registered map[regKey]*registeredFace
}

// NewDirectGlyphProvider creates a DirectGlyphProvider that loads font
// files from fontDir. If fontDir contains a fonts.csv file, it is parsed
// to resolve (family, variant) pairs to filenames. Without fonts.csv,
// Family values that look like filenames are used directly.
func NewDirectGlyphProvider(fontDir string) *DirectGlyphProvider {
	p := &DirectGlyphProvider{fontDir: fontDir}
	if data, err := os.ReadFile(filepath.Join(fontDir, "fonts.csv")); err == nil {
		p.fontIndex = ParseFontIndex(data)
	}
	return p
}

// SupportsVariations implements [VariableGlyphProvider].
func (p *DirectGlyphProvider) SupportsVariations() bool { return true }

// variationCoords returns the normalized axis coordinates of font at the given
// settings, of several for one axis the last, as Skia has it. They are nil
// without settings and for a font that has no axes.
func variationCoords(font *goFont.Font, settings []FontVariation) []ottables.Coord {
	if len(settings) == 0 {
		return nil
	}
	variations := make([]goFont.Variation, len(settings))
	for i, v := range settings {
		variations[i] = goFont.Variation{Tag: otTag(v.Tag), Value: v.Value}
	}
	face := goFont.Face{Font: font} // without the caches NewFace allocates
	face.SetVariations(variations)
	return face.Coords()
}

// isInstance reports whether df is its font at the given settings.
func (df *directFont) isInstance(settings []FontVariation) bool {
	return slices.Equal(df.face.Coords(), variationCoords(df.face.Font, settings))
}

// recoverMalformedFont, deferred where a font is parsed or opened, makes an
// error of a panic. go-text checks a font's tables one by one, not against
// each other: avar with more maps than fvar has axes, or a delta set for a
// region the store lacks, is an index out of range. Shaping, and a glyph
// rasterized later, can still panic. Blink keeps such a font, and leaves
// broken variation and layout tables to HarfBuzz
// (BlinkOTSContext::GetTableAction,
// platform/fonts/web_font_decoder.cc:163-176 @
// a9f50e522efa9005e6ec765a9a785c74f5c2c86b).
func recoverMalformedFont(family string, err *error) {
	if r := recover(); r != nil {
		*err = fmt.Errorf("malformed font %s: %v", family, r)
	}
}

// OpenFont loads a font at the requested size and returns font-level
// metrics. If the same font/variant/size was already opened with the same
// variations, the cached result is returned. A cache hit also UPGRADES any temporary slot to
// permanent — OpenFont semantically promises a stable fontID, so a slot
// that the caller has reached via OpenFont must outlive any subsequent
// CloseTemporaryFont pass that would otherwise nil it.
func (p *DirectGlyphProvider) OpenFont(req OpenFontRequest) (m FontMetrics, err error) {
	defer recoverMalformedFont(req.Family, &err)

	// Check cache hit.
	if id := p.findCachedFont(req); id >= 0 {
		p.fonts[id].isTemporary = false
		return p.metricsFor(id), nil
	}

	// Allocate a slot.
	fontID := p.allocFontID()
	if fontID < 0 {
		return FontMetrics{}, fmt.Errorf("no free font slots (max %d)", MaxFonts)
	}

	// Reuse an already-parsed face if same family was loaded at different
	// size or variations.
	existing := p.findExistingFont(req)
	var face *goFont.Face
	var fontData []byte
	switch {
	case existing != nil:
		face = existing.face
		fontData = existing.fontData
	case p.findRegistered(req.Family, req.Variant) != nil:
		// Buffer registered via RegisterBuffer (e.g. CSS @font-face).
		// Skip filesystem entirely.
		reg := p.findRegistered(req.Family, req.Variant)
		face = reg.face
		fontData = reg.fontData
	default:
		// Resolve family+variant to a filesystem path and mmap.
		resolved := p.resolveFamily(req.Family, req.Variant)
		f, err := os.Open(resolved)
		if err != nil {
			return FontMetrics{}, fmt.Errorf("open font file %s: %w", resolved, err)
		}
		fi, err := f.Stat()
		if err != nil {
			f.Close()
			return FontMetrics{}, fmt.Errorf("stat font file: %w", err)
		}
		fontData, err = syscall.Mmap(int(f.Fd()), 0, int(fi.Size()),
			syscall.PROT_READ, syscall.MAP_PRIVATE)
		f.Close()
		if err != nil {
			return FontMetrics{}, fmt.Errorf("mmap font file: %w", err)
		}
		defer func() {
			if p.fonts[fontID] == nil { // the open failed
				syscall.Munmap(fontData)
			}
		}()
		face, err = goFont.ParseTTF(bytes.NewReader(fontData))
		if err != nil {
			return FontMetrics{}, fmt.Errorf("parse font: %w", err)
		}
	}

	if coords := variationCoords(face.Font, req.Variations); !slices.Equal(coords, face.Coords()) {
		// The glyph and extents caches of a face hold for one instance.
		face = goFont.NewFace(face.Font)
		face.SetCoords(coords)
	}

	upem := float32(face.Upem())
	scale := float32(req.Size) / upem

	m = computeFontMetricsWithData(face, scale, fontID, fontData)
	p.fonts[fontID] = &directFont{
		face:     face,
		scale:    scale,
		family:   req.Family,
		variant:  req.Variant,
		size:     req.Size,
		fontData: fontData,
		tier2:    make(map[uint32]*tier2Glyph),
		cache:    buildGlyphCache(face, scale, uint32(fontID), req.Size, m),
	}
	return m, nil
}

// RegisterBuffer registers a parsed font buffer under (family, variant).
// Subsequent OpenFont calls for that key reuse the parsed face instead of
// touching the filesystem. Used by CSS @font-face: caller fetches/decompresses
// the font, then hands the buffer here. data is retained by reference.
func (p *DirectGlyphProvider) RegisterBuffer(family string, variant int32, data []byte) (err error) {
	defer recoverMalformedFont(family, &err)

	if family == "" {
		return errors.New("RegisterBuffer: empty family")
	}
	if len(data) == 0 {
		return errors.New("RegisterBuffer: empty data")
	}
	face, err := goFont.ParseTTF(bytes.NewReader(data))
	if err != nil {
		return fmt.Errorf("RegisterBuffer: parse font: %w", err)
	}
	p.regMu.Lock()
	defer p.regMu.Unlock()
	if p.registered == nil {
		p.registered = make(map[regKey]*registeredFace)
	}
	p.registered[regKey{family, variant}] = &registeredFace{face: face, fontData: data}
	return nil
}

// findRegistered returns the registered face for (family, variant), or nil.
func (p *DirectGlyphProvider) findRegistered(family string, variant int32) *registeredFace {
	p.regMu.Lock()
	defer p.regMu.Unlock()
	if p.registered == nil {
		return nil
	}
	return p.registered[regKey{family, variant}]
}

// unregister drops the buffer registered for (family, variant).
func (p *DirectGlyphProvider) unregister(family string, variant int32) {
	p.regMu.Lock()
	defer p.regMu.Unlock()
	delete(p.registered, regKey{family, variant})
}

// resolveFamily converts a logical family name + variant to a filesystem path.
// Uses the font index if available. Falls back to treating the family as a
// filename or path (for web fonts and backward compatibility).
func (p *DirectGlyphProvider) resolveFamily(family string, variant int32) string {
	// Try font index first.
	if p.fontIndex != nil {
		if filename := p.fontIndex.ResolveVariant(family, variant); filename != "" {
			return filepath.Join(p.fontDir, filename)
		}
	}
	// Fallback: if it looks like a path or filename, use directly.
	if strings.Contains(family, "/") || strings.Contains(family, ".ttf") ||
		strings.Contains(family, ".otf") {
		if filepath.IsAbs(family) {
			return family
		}
		return filepath.Join(p.fontDir, family)
	}
	// Last resort: try family as-is relative to fontDir.
	return filepath.Join(p.fontDir, family)
}

// Face returns the go-text Face for the given fontID.
func (p *DirectGlyphProvider) Face(fontID int32) *goFont.Face {
	if fontID < 0 || fontID >= MaxFonts || p.fonts[fontID] == nil {
		return nil
	}
	return p.fonts[fontID].face
}

// GlyphByGID looks up a glyph by GID using a tiered strategy:
// tier-1 (binary search in pre-rendered cache), tier-2 (overflow map),
// then on-demand rasterization for cache misses.
func (p *DirectGlyphProvider) GlyphByGID(fontID int32, gid uint32) (*GlyphInfo, []byte, error) {
	if fontID < 0 || fontID >= MaxFonts || p.fonts[fontID] == nil {
		return nil, nil, fmt.Errorf("invalid fontID %d", fontID)
	}

	df := p.fonts[fontID]

	// Tier 1: binary search in pre-rendered cache.
	if df.cache != nil {
		info, alpha := LookupByGID(df.cache, gid)
		if info != nil {
			return info, alpha, nil
		}
	}

	// Tier 2: check overflow map (previously rendered on-demand).
	if t2, ok := df.tier2[gid]; ok {
		return &t2.info, t2.alpha, nil
	}

	// Tier 2 miss: render on-demand + cache in overflow map.
	info, alpha := RenderGlyph(df.face, goFont.GID(gid), df.scale)
	if info == nil {
		return nil, nil, nil
	}
	df.tier2[gid] = &tier2Glyph{info: *info, alpha: alpha}
	return info, alpha, nil
}

// --- internal helpers ---

func (p *DirectGlyphProvider) findCachedFont(req OpenFontRequest) int32 {
	for i := int32(0); i < MaxFonts; i++ {
		if p.fonts[i] != nil && p.fonts[i].family == req.Family &&
			p.fonts[i].variant == req.Variant && p.fonts[i].size == req.Size &&
			p.fonts[i].isInstance(req.Variations) {
			return i
		}
	}
	return -1
}

// findExistingFont returns an open font of req's family and variant in any
// size, one with req's variations if there is one, nil if none is open.
func (p *DirectGlyphProvider) findExistingFont(req OpenFontRequest) *directFont {
	var found *directFont
	for _, df := range p.fonts {
		if df == nil || df.family != req.Family || df.variant != req.Variant {
			continue
		}
		if df.isInstance(req.Variations) {
			return df
		}
		if found == nil {
			found = df
		}
	}
	return found
}

func (p *DirectGlyphProvider) allocFontID() int32 {
	for i := int32(0); i < MaxFonts; i++ {
		if p.fonts[i] == nil {
			return i
		}
	}
	return -1
}

// OpenTemporaryFont opens a font for a single render scope. Caller must
// pair this with CloseTemporaryFont. In DirectGlyphProvider there's no
// IPC and no separate temp pool — the slot table is shared with OpenFont.
// CloseTemporaryFont actually releases the slot, giving callers per-font
// close semantics that the visualtest harness can use in place of
// session-wide ResetOpenedFonts.
//
// If the requested font is already cached at its size and variations (permanent-
// first), returns the existing fontID — close on that fontID is a no-op
// against an already-released slot, which we tolerate via the unknown-
// fontID guard.
//
// If data is non-nil and the (family, variant) isn't already registered
// via RegisterBuffer, the data is registered as a transient buffer for
// the duration of the open, and dropped again if the open fails. The
// buffer is NOT removed from the registered map by CloseTemporaryFont —
// callers that want full cleanup of @font-face buffers need explicit
// unregister support (TODO if a real louis14 standalone use case demands
// it).
func (p *DirectGlyphProvider) OpenTemporaryFont(req OpenFontRequest, data []byte) (m FontMetrics, err error) {
	defer recoverMalformedFont(req.Family, &err)

	// Permanent-first: reuse existing slot if the same key is loaded.
	// The slot's permanent/temporary status is preserved — if it was
	// already permanent, it stays permanent; if it was temporary, it
	// stays temporary (this OpenTemporaryFont caller doesn't change
	// that since they don't promise a long-lived fontID).
	if id := p.findCachedFont(req); id >= 0 {
		return p.metricsFor(id), nil
	}
	// If caller passed bytes for a not-yet-registered family/variant,
	// register them so OpenFont's existing path can find them.
	registered := false
	if len(data) > 0 && p.findRegistered(req.Family, req.Variant) == nil {
		if err := p.RegisterBuffer(req.Family, req.Variant, data); err != nil {
			return FontMetrics{}, err
		}
		registered = true
	}
	m, err = p.OpenFont(req)
	if err != nil {
		if registered { // a later open may bring better data
			p.unregister(req.Family, req.Variant)
		}
		return m, err
	}
	// Mark the slot OpenFont just allocated as temporary, so the eventual
	// CloseTemporaryFont(m.FontID) actually releases it. (OpenFont's cache
	// hit branch upgrades to permanent; that branch isn't reached here
	// because we already checked findCachedFont above.)
	if m.FontID >= 0 && m.FontID < MaxFonts && p.fonts[m.FontID] != nil {
		p.fonts[m.FontID].isTemporary = true
	}
	return m, nil
}

// CloseTemporaryFont releases the slot allocated for a temporary font.
// Tolerates double-close, unknown fontIDs, and out-of-range fontIDs by
// returning nil — renderers may track fontIDs across multiple call
// sites and a single close pass is the simplest discipline.
//
// In DirectGlyphProvider all fontIDs share the same slot table, so any
// valid in-range fontID releases its slot. The IPC providers
// (FontSvcGlyphProvider, InternalGlyphProvider) layer additional
// permanent/temp distinction on top via a 0x1000 base bit, but that's
// invisible at this layer.
//
// Munmap is conditional on this slot being the LAST reference to its
// mmap'd region. OpenFont's findExistingFont path shares fontData by
// slice reference between slots opened for the same (family, variant)
// at different sizes or variations — Munmap'ing here unconditionally would dangle
// any sibling slot that still points into the same region. Compared
// by base-address (&slice[0]) which is stable for slice copies of the
// same underlying mmap.
func (p *DirectGlyphProvider) CloseTemporaryFont(fontID int32) error {
	if fontID < 0 || fontID >= MaxFonts {
		return nil
	}
	df := p.fonts[fontID]
	if df == nil {
		return nil
	}
	// Permanent slots survive CloseTemporaryFont — long-lived callers
	// (e.g. louis14's pkg/text.fontIDCache) hold fontIDs to them and a
	// nil-out here would cause silent shaping failures on the next use.
	// Slots reach permanent state by being allocated via OpenFont, or by
	// being upgraded from temporary when OpenFont's cache-hit branch
	// matches them.
	if !df.isTemporary {
		return nil
	}
	// Unmap only if (a) we mmap'd it ourselves (registered buffers are
	// caller-owned) and (b) no other slot still references the same
	// mmap region. The latter check covers the cross-size sharing path
	// in OpenFont's findExistingFont branch.
	if df.fontData != nil && p.findRegistered(df.family, df.variant) == nil {
		shared := false
		base := &df.fontData[0]
		for i := int32(0); i < MaxFonts; i++ {
			if i == fontID {
				continue
			}
			other := p.fonts[i]
			if other != nil && len(other.fontData) > 0 && &other.fontData[0] == base {
				shared = true
				break
			}
		}
		if !shared {
			_ = syscall.Munmap(df.fontData)
		}
	}
	p.fonts[fontID] = nil
	return nil
}

func (p *DirectGlyphProvider) metricsFor(fontID int32) FontMetrics {
	df := p.fonts[fontID]
	return computeFontMetricsWithData(df.face, df.scale, fontID, df.fontData)
}

// ComputeFontMetrics extracts font-level metrics from a go-text Face.
// All values are in fixed.Int26_6 format (multiply by 64).
//
// This entry point uses only the go-text Face (no raw font data), so it
// reports whatever Ascender/Descender/LineGap the Face exposes — which is
// hhea metrics unless the font's OS/2 USE_TYPO_METRICS bit is set. Prefer
// computeFontMetricsWithData when raw font bytes are available: it makes
// the same choice exactly as Skia does (sfntVerticalMetrics) and clamps a
// negative line gap.
func ComputeFontMetrics(face *goFont.Face, scale float32, fontID int32) FontMetrics {
	return computeFontMetricsWithData(face, scale, fontID, nil)
}

// ComputeFontMetricsWithData builds FontMetrics from fontData's vertical
// metrics: OS/2 sTypo when USE_TYPO_METRICS is set, else hhea
// (sfntVerticalMetrics). Falls back to the Face's FontHExtents.
//
// Exported so providers that load fonts outside the DirectGlyphProvider
// path (e.g. FontSvcGlyphProvider's @font-face buffer registration) can
// produce metrics consistent with the rest of the engine.
func ComputeFontMetricsWithData(face *goFont.Face, scale float32, fontID int32, fontData []byte) FontMetrics {
	return computeFontMetricsWithData(face, scale, fontID, fontData)
}

// computeFontMetricsWithData builds FontMetrics from the font's vertical
// metrics parsed from fontData (sfntVerticalMetrics). Falls back to the
// Face's FontHExtents when fontData has no hhea table to parse. The face's
// variations apply through MVAR to all of them.
func computeFontMetricsWithData(face *goFont.Face, scale float32, fontID int32, fontData []byte) FontMetrics {
	var asc, desc, gap float32
	if m, ok := parseSFNTVerticalMetrics(fontData, face.Coords()); ok {
		asc, desc, gap = m.ascenderDescenderLeading()
	} else {
		ext, _ := face.FontHExtents()
		asc, desc, gap = ext.Ascender, ext.Descender, ext.LineGap
	}
	return FontMetrics{
		FontID:  fontID,
		Height:  int32((asc - desc + gap) * scale * 64),
		Ascent:  int32(asc * scale * 64),
		Descent: int32(-desc * scale * 64),
		// Of a variable font opened without variations the values from here on
		// are off by the sum of the metric's MVAR deltas: go-text's LineMetric
		// takes a face with no coordinates to be in every region.
		XHeight:            int32(face.LineMetric(goFont.XHeight) * scale * 64),
		CapHeight:          int32(face.LineMetric(goFont.CapHeight) * scale * 64),
		UnderlinePosition:  int32(face.LineMetric(goFont.UnderlinePosition) * scale * 64),
		UnderlineThickness: int32(face.LineMetric(goFont.UnderlineThickness) * scale * 64),
	}
}

// sfntVerticalMetrics holds the font-unit fields from which a font's
// ascent, descent and leading are chosen: the hhea table's and, when the
// font has one, the OS/2 table's.
type sfntVerticalMetrics struct {
	hasOS2                                   bool
	os2Version, fsSelection                  uint16
	typoAscender, typoDescender, typoLineGap int16
	winAscent, winDescent                    uint16
	hheaAscender, hheaDescender, hheaLineGap int16
	// MVAR's hasc, hdsc and hlgp deltas at the face's variations.
	ascenderDelta, descenderDelta, lineGapDelta float32
}

// kUseTypoMetricsMask is fsSelection bit 7, USE_TYPO_METRICS.
const kUseTypoMetricsMask = 1 << 7

// OS/2 table byte offsets of usWinAscent and usWinDescent (OpenType spec).
const (
	os2UsWinAscentOffset  = 74
	os2UsWinDescentOffset = 76
)

// ascenderDescenderLeading returns the ascender, descender (negative, the
// FontHExtents convention) and leading in font units, chosen as Chrome on
// Linux chooses them for a scalable font: the OS/2 sTypo metrics when the
// OS/2 table's version is not 0xFFFF and USE_TYPO_METRICS is set, else the
// hhea metrics, whose leading (FreeType's height + descender - ascender) is
// the hhea line gap; a negative leading is 0. When hhea's ascender and
// descender are both 0, FreeType takes them from OS/2: sTypo with its line
// gap if either is non-zero, else usWinAscent and -usWinDescent with none.
// Mirrors SkScalerContext_FreeType::generateFontMetrics
// (src/ports/SkFontHost_FreeType.cpp:1597-1611, :1678-1681 @ skia
// d19e557ac3175dc4f9e52d86dd1476c4dfe06a3e) over FreeType's sfnt_load_face
// (src/sfnt/sfobjs.c:1489-1522 @ FreeType
// a5877f48fff8dd6cf8d53c505ce055499376aee2, Chromium's DEPS pin). The
// variation deltas are added to whichever metrics were chosen
// (tt_apply_mvar, src/truetype/ttgxvar.c:1794-1828 @ the same commit). Not
// ported: the bitmap-strike branch.
func (m sfntVerticalMetrics) ascenderDescenderLeading() (ascender, descender, leading float32) {
	validOS2 := m.hasOS2 && m.os2Version != 0xFFFF
	typo := func() (float32, float32, float32) {
		return float32(m.typoAscender), float32(m.typoDescender), float32(m.typoLineGap)
	}
	switch {
	case validOS2 && m.fsSelection&kUseTypoMetricsMask != 0:
		ascender, descender, leading = typo()
	case m.hheaAscender != 0 || m.hheaDescender != 0 || !validOS2:
		ascender, descender, leading = float32(m.hheaAscender), float32(m.hheaDescender), float32(m.hheaLineGap)
	case m.typoAscender != 0 || m.typoDescender != 0:
		ascender, descender, leading = typo()
	default:
		ascender, descender = float32(m.winAscent), -float32(m.winDescent)
	}
	return ascender + m.ascenderDelta, descender + m.descenderDelta, max(leading+m.lineGapDelta, 0)
}

// parseSFNTVerticalMetrics reads the hhea and OS/2 tables from fontData.
// ok is false when fontData is empty or has no parsable hhea table; an
// absent or unparsable OS/2 table leaves hasOS2 false. coords are the face's
// variations, for the MVAR deltas; nil has none.
func parseSFNTVerticalMetrics(fontData []byte, coords []ottables.Coord) (m sfntVerticalMetrics, ok bool) {
	if len(fontData) == 0 {
		return m, false
	}
	loader, err := ot.NewLoader(bytes.NewReader(fontData))
	if err != nil {
		return m, false
	}
	rawHhea, err := loader.RawTable(ot.MustNewTag("hhea"))
	if err != nil || len(rawHhea) == 0 {
		return m, false
	}
	hhea, _, err := ottables.ParseHhea(rawHhea)
	if err != nil {
		return m, false
	}
	m.hheaAscender, m.hheaDescender, m.hheaLineGap = hhea.Ascender, hhea.Descender, hhea.LineGap
	if rawOS2, err := loader.RawTable(ot.MustNewTag("OS/2")); err == nil && len(rawOS2) > 0 {
		if os2, _, err := ottables.ParseOs2(rawOS2); err == nil {
			m.hasOS2 = true
			m.os2Version, m.fsSelection = os2.Version, os2.FsSelection
			m.typoAscender, m.typoDescender, m.typoLineGap = os2.STypoAscender, os2.STypoDescender, os2.STypoLineGap
			// The parsed table does not export usWinAscent / usWinDescent.
			if len(rawOS2) >= os2UsWinDescentOffset+2 {
				m.winAscent = binary.BigEndian.Uint16(rawOS2[os2UsWinAscentOffset:])
				m.winDescent = binary.BigEndian.Uint16(rawOS2[os2UsWinDescentOffset:])
			}
		}
	}
	if len(coords) > 0 {
		m.applyMVAR(loader, coords)
	}
	return m, true
}

// applyMVAR sets the deltas from the font's MVAR table, if it has a valid
// one, rounded to font units as FreeType rounds them.
func (m *sfntVerticalMetrics) applyMVAR(loader *ot.Loader, coords []ottables.Coord) {
	raw, err := loader.RawTable(ot.MustNewTag("MVAR"))
	if err != nil {
		return
	}
	mvar, _, err := ottables.ParseMVAR(raw)
	if err != nil || mvar.ItemVariationStore.AxisCount() != len(coords) {
		return
	}
	for _, r := range mvar.ValueRecords {
		var delta *float32
		switch r.ValueTag {
		case ot.MustNewTag("hasc"):
			delta = &m.ascenderDelta
		case ot.MustNewTag("hdsc"):
			delta = &m.descenderDelta
		case ot.MustNewTag("hlgp"):
			delta = &m.lineGapDelta
		default:
			continue
		}
		*delta = float32(math.Round(float64(mvar.ItemVariationStore.GetDelta(r.Index, coords))))
	}
}
