package textshape

import (
	"math"
	"sync"

	goFont "github.com/go-text/typesetting/font"
	ot "github.com/go-text/typesetting/font/opentype"
)

// Text under a draw matrix that is more than a translation (LOU-1169).
//
// Skia builds the glyph strike from the whole position matrix
// (GlyphRunListPainter::drawForBitmapDevice, src/core/SkGlyphRunPainter.cpp:324-335
// @ skia d19e557ac3175dc4f9e52d86dd1476c4dfe06a3e): the matrix's 2×2 goes
// into the scaler context, so outlines are rasterized already transformed
// (SkScalerContext::MakeRecAndEffects, src/core/SkScalerContext.cpp:1100-1120
// @ the same commit), and each mask is placed at its glyph's mapped position.
// Under perspective, or above a device size of 256, it fills the outlines as
// paths instead (SkStrikeSpec::ShouldDrawAsPath, src/core/SkStrikeSpec.cpp:101-127,
// used at SkGlyphRunPainter.cpp:250-252).
//
// The outlines come from the face the layout shapes with, so this needs
// nothing from the [GlyphProvider] beyond Face, whichever provider it is.
// So do the colour bitmaps a font may have in place of outlines
// (color_glyphs.go).

// glyphMatrix is the 2×2 of a draw matrix, Skia's SkScalerContextRec::fPost2x2:
// an outline point (x, y) in pixels, y down, maps to (xx·x + xy·y, yx·x + yy·y).
type glyphMatrix struct {
	xx, yx, xy, yy float32
}

// glyphMatrixOf returns the 2×2 of m as it is.
func glyphMatrixOf(m Matrix) glyphMatrix {
	return glyphMatrix{xx: float32(m.XX), yx: float32(m.YX), xy: float32(m.XY), yy: float32(m.YY)}
}

// newGlyphMatrix returns the 2×2 of m without the rounding noise of a
// composed matrix (matrixEpsilon): scale(s) rotate(360deg) is the glyph
// matrix of scale(s), and takes the same route to the same pixels. A turn is a
// quarter turn when its 2×2 is one in 1024ths, as Skia rounds it (relaxed).
func newGlyphMatrix(m Matrix) glyphMatrix {
	gm := glyphMatrixOf(m)
	if m.isAxisAligned() {
		gm.xy, gm.yx = 0, 0
		if math.Abs(m.XX-m.YY) < matrixEpsilon {
			gm.yy = gm.xx
		}
	} else if glyphMatrixOf(m.relaxed()).isQuarterTurn() {
		gm.xx, gm.yy = 0, 0
	}
	return gm
}

// relaxed returns m with its 2×2 in 1024ths (sk_relax and
// SkScalerContext::MakeRecAndEffects, src/core/SkScalerContext.cpp:1167-1239
// @ skia 0426edc17189413179d678b2cb18ba27d97a364b).
func (m Matrix) relaxed() Matrix {
	relax := func(v float64) float64 { return math.Floor(v*1024+0.5) / 1024 }
	m.XX, m.XY, m.YX, m.YY = relax(m.XX), relax(m.XY), relax(m.YX), relax(m.YY)
	return m
}

// identityGlyphMatrix leaves the outline as rasterized.
var identityGlyphMatrix = glyphMatrix{xx: 1, yy: 1}

// isAxisAligned reports whether m only scales (or mirrors) along the axes.
func (m glyphMatrix) isAxisAligned() bool { return m.xy == 0 && m.yx == 0 }

// isQuarterTurn reports whether m turns the glyph a quarter turn, whatever its
// scale along each axis and mirrored or not. Skia hints such a glyph as it
// does an upright one (isAxisAligned, src/ports/SkTypeface_fontations.cpp:113-116,
// 327-331 @ skia 0426edc17189413179d678b2cb18ba27d97a364b).
func (m glyphMatrix) isQuarterTurn() bool {
	return m.xx == 0 && m.yy == 0 && m.xy != 0 && m.yx != 0
}

// glyphRaster splits the 2×2 of m, for glyphs of the font of, into the
// pixels per em to rasterize at and the matrix left to apply to the
// outline. A uniform scale is all font size, with the identity left over:
// the glyphs are then rasterized by [RenderGlyph] exactly as a provider
// rasterizes them for a font opened at the scaled size. For a font with
// embedded bitmaps, and without anti-aliasing, the 2×2 is rounded as Skia rounds
// it for all text.
func (of *openedFont) glyphRaster(m Matrix) (size float32, gm glyphMatrix) {
	if len(of.strikes) > 0 || !fontAntiAlias() {
		m = m.relaxed()
	}
	gm = newGlyphMatrix(m)
	if gm.isAxisAligned() && gm.xx == gm.yy && gm.xx > 0 {
		return float32(float64(of.size) * m.XX), identityGlyphMatrix
	}
	return float32(of.size), gm
}

// splitScale splits text of the given size under m as Skia does: the size the
// outline is scaled to and rounded at, and the matrix left to apply. The size is
// that along the text's y axis (strikeSize), which the font scaler then truncates
// to 1/64 pixel (Scale26Dot6::new, skrifa 0.49.0, src/outline/glyf/mod.rs:433-441
// @ 47a301615fd95acf0da9fb7dbcd0ea7c7df36943). Anti-aliased masks are not rounded
// and do without.
func (m glyphMatrix) splitScale(size float32) (float32, glyphMatrix) {
	s := m.strikeSize(1)
	if s == 0 {
		return 0, identityGlyphMatrix
	}
	return float32(math.Trunc(float64(size*s)*64) / 64), glyphMatrix{xx: m.xx / s, yx: m.yx / s, xy: m.xy / s, yy: m.yy / s}
}

// maxGlyphMaskSize is the device text size above which glyphs are filled as
// paths, ShouldDrawAsPath's memoryLimit.
const maxGlyphMaskSize = 256

// outlineTextSize is the size at which Skia asks for a glyph's path, whatever
// the text's, SkFontPriv::kCanonicalTextSizeForPaths (SkFont::setupForAsPaths,
// src/core/SkFont.cpp:148-166 @ skia 0426edc17189413179d678b2cb18ba27d97a364b).
// A glyph with a bitmap in the strike for that size has no path.
const outlineTextSize = 64

// maxGlyphWidth is the width in pixels from which a glyph is not drawn as a
// mask, SkGlyph::kMaxGlyphWidth (src/core/SkGlyph.h:573 @ skia
// 0426edc17189413179d678b2cb18ba27d97a364b).
const maxGlyphWidth = 1 << 13

// shouldDrawAsPath mirrors the size test of SkStrikeSpec::ShouldDrawAsPath:
// the text matrix (the font size times m) may not stretch either axis past
// maxGlyphMaskSize. The caller handles perspective.
func shouldDrawAsPath(size int32, m Matrix) bool {
	limit := float64(maxGlyphMaskSize) / float64(size)
	return math.Hypot(m.XX, m.YX) > limit || math.Hypot(m.XY, m.YY) > limit
}

// textMatrix returns the affine draw matrix, or false when the transform has
// a perspective part and no affine matrix describes it. A perspective row
// within matrixEpsilon of (0, 0, w) is the residue of a composition, not
// perspective.
func (dc *DrawContextImpl) textMatrix() (Matrix, bool) {
	if !dc.gs.hasProj {
		return dc.gs.matrix, true
	}
	p := dc.gs.proj
	w := p[8]
	if w <= projNearEpsilon || math.Abs(p[6]) >= matrixEpsilon*w || math.Abs(p[7]) >= matrixEpsilon*w {
		return Matrix{}, false
	}
	return Matrix{XX: p[0] / w, XY: p[1] / w, X0: p[2] / w, YX: p[3] / w, YY: p[4] / w, Y0: p[5] / w}, true
}

// drawTextTransformed draws text whose draw matrix transforms the glyphs
// themselves, and reports whether it did. Under the identity or a pure
// translation it draws nothing and returns false: DrawText and
// DrawTextWithFeatures then take their untransformed route, whose grid-fitted
// provider masks and sub-pixel pen carry must not change.
func (dc *DrawContextImpl) drawTextTransformed(text string, fontID int32, x, y float64, features []FontFeature, blend glyphBlend) bool {
	m, affine := dc.textMatrix()
	if affine && m.isTranslation() {
		return false
	}
	of := dc.tl.openedFont(fontID)
	if of == nil {
		return true
	}
	run, err := dc.tl.ShapeText(ShapingParams{
		Text:      text,
		FontID:    fontID,
		Direction: LTR,
		Script:    ScriptLatin,
		Features:  features,
	})
	if err != nil {
		return true
	}

	// The pen runs in the text's own space, in fixed.Int26_6 as in
	// HarfBuzzTextLayout.LayoutText, and each glyph's origin is mapped
	// through the matrix: advances scale and turn with the glyphs.
	glyphs := make([]uint32, len(run.Glyphs))
	positions := make([]Point, len(run.Glyphs))
	var penX, penY int32
	for i, sg := range run.Glyphs {
		glyphs[i] = sg.GID
		positions[i] = Point{X: x + float64(penX+sg.XOffset)/64, Y: y + float64(penY+sg.YOffset)/64}
		penX += sg.XAdvance
		penY += sg.YAdvance
	}
	dc.drawGlyphsTransformed(of, m, affine, placedGlyphs{glyphs, positions}, blend)
	return true
}

// placedGlyphs is a run of one font's glyphs and their origins in user space.
type placedGlyphs struct {
	glyphs    []uint32
	positions []Point // as long as glyphs
}

// add appends glyph i of from.
func (r *placedGlyphs) add(from placedGlyphs, i int) {
	r.glyphs = append(r.glyphs, from.glyphs[i])
	r.positions = append(r.positions, from.positions[i])
}

// drawGlyphsTransformed draws glyphs of the font of through the draw matrix
// textMatrix returned. Each way to draw them leaves the glyphs it cannot draw
// to the next, as in Skia's drawForBitmapDevice.
func (dc *DrawContextImpl) drawGlyphsTransformed(of *openedFont, m Matrix, affine bool, run placedGlyphs, blend glyphBlend) {
	if !affine || shouldDrawAsPath(of.size, m) {
		deviceSize := float32(outlineTextSize) // under a perspective there is no one size
		if affine {
			size, gm := of.glyphRaster(m)
			deviceSize = gm.strikeSize(size)
		}
		run = dc.fillGlyphOutlines(of, run, deviceSize)
	}
	if affine {
		run = dc.drawGlyphMasks(of, m, run, blend)
	}
	dc.drawColorGlyphImages(of, run)
}

// fillGlyphOutlines fills the outlines of a run as paths, and returns the
// glyphs that are drawn from a colour bitmap instead. Where the strike for
// deviceSize lacks the bitmap, Skia goes on to mask the outline, which looks the
// same but here has no size limit. The paths are anti-aliased if the masks are
// (src/core/SkGlyphRunPainter.cpp:264-266 @ skia
// 0426edc17189413179d678b2cb18ba27d97a364b); without, Fill paints the pixels with
// their centre inside, but does not round the edges as scanRasterizer does.
func (dc *DrawContextImpl) fillGlyphOutlines(of *openedFont, run placedGlyphs, deviceSize float32) (rest placedGlyphs) {
	dc.withScratchPath(func() {
		saved := dc.gs
		dc.gs.fillPattern = NewSolidPattern(dc.gs.color)
		dc.gs.fillRule = FillRuleWinding
		dc.gs.antiAlias = fontAntiAlias()
		for i, gid := range run.glyphs {
			if of.hasBitmapAsPath(gid, deviceSize) {
				rest.add(run, i)
				continue
			}
			dc.fillGlyphOutline(of, gid, run.positions[i].X, run.positions[i].Y)
		}
		dc.gs = saved
	})
	return rest
}

// drawGlyphMasks draws a run with masks rasterized under the affine m, and
// returns the glyphs too wide for one.
func (dc *DrawContextImpl) drawGlyphMasks(of *openedFont, m Matrix, run placedGlyphs, blend glyphBlend) (rest placedGlyphs) {
	size, gm := of.glyphRaster(m)
	for i, gid := range run.glyphs {
		// Masks are rasterized for a pen on the pixel grid. Along the axes
		// the pen snaps as on the untransformed route (x floored, y
		// rounded), so text under a scale has the pixels of the same text
		// in a font of the scaled size; otherwise both round to the nearest
		// pixel, which keeps the edges fitAcrossLine fits on whole pixels:
		// Skia's rounding for glyphs without sub-pixel positioning
		// (SkGlyphPositionRoundingSpec::HalfAxisSampleFreq,
		// src/core/SkGlyph.cpp:697-700 @ skia
		// d19e557ac3175dc4f9e52d86dd1476c4dfe06a3e).
		dx, dy := m.TransformPoint(run.positions[i].X, run.positions[i].Y)
		if !isPixelCoord(dx) || !isPixelCoord(dy) {
			continue
		}
		originX, originY := math.Floor(dx), math.Round(dy)
		if !gm.isAxisAligned() {
			originX = math.Round(dx)
		}
		g := dc.tl.transformedGlyph(of, size, gid, gm)
		switch {
		case g.color != nil && g.color.bounds.Dx() >= maxGlyphWidth:
			rest.add(run, i)
		case g.color != nil:
			dc.compositeColorGlyph(g.color, int(originX), int(originY))
		case len(g.alpha) != 0:
			dc.compositeGlyphMask(g.alpha, int(g.info.Width), int(g.info.Height),
				int(originX)+int(g.info.DrMinX), int(originY)+int(g.info.DrMinY), blend)
		}
	}
	return rest
}

// fillGlyphOutline fills one glyph's outline, its origin at (x, y) in the
// text's space, through the current transform, with the current fill state. An
// origin that does not map to finite numbers draws nothing.
func (dc *DrawContextImpl) fillGlyphOutline(of *openedFont, gid uint32, x, y float64) {
	if dx, dy := dc.transformPoint(x, y); math.IsNaN(dx+dy) || math.IsInf(dx+dy, 0) {
		return
	}
	outline, ok := glyphOutline(of.face, goFont.GID(gid))
	if !ok {
		return
	}
	// Font units, y up, to the text's space, y down.
	scale := float64(of.scale())
	px := func(p ot.SegmentPoint) float64 { return x + float64(p.X)*scale }
	py := func(p ot.SegmentPoint) float64 { return y - float64(p.Y)*scale }
	for _, seg := range outline.Segments {
		a := seg.Args
		switch seg.Op {
		case ot.SegmentOpMoveTo:
			dc.ClosePath()
			dc.MoveTo(px(a[0]), py(a[0]))
		case ot.SegmentOpLineTo:
			dc.LineTo(px(a[0]), py(a[0]))
		case ot.SegmentOpQuadTo:
			dc.QuadraticTo(px(a[0]), py(a[0]), px(a[1]), py(a[1]))
		case ot.SegmentOpCubeTo:
			dc.CubicTo(px(a[0]), py(a[0]), px(a[1]), py(a[1]), px(a[2]), py(a[2]))
		}
	}
	dc.ClosePath()
	dc.Fill()
}

// fitAcrossLine returns the grid-fitting of an outline from lo to hi across its
// line, in pixels from the baseline: a stretch that puts both edges on whole
// pixels, at least one apart. It stands for the hinting of the font. The
// baseline stays, so the glyphs of a line keep a common one: the outline is
// stretched on each side of it by itself. One wholly on one side, as an equals
// sign, is stretched from its edge nearest to the baseline.
//
// Each glyph is fitted by itself, so the overshoot of a round letter can round
// to a pixel more than the flat edge of its neighbour does.
func fitAcrossLine(lo, hi float32) func(float32) float32 {
	fitLo, fitHi := float32(math.Round(float64(lo))), float32(math.Round(float64(hi)))
	if fitLo == fitHi {
		// The pixel is on the side with more of the outline.
		if -lo > hi {
			fitLo--
		} else {
			fitHi++
		}
	}
	// The point the outline is stretched from, and its place.
	fixed, fitFixed := min(max(lo, 0), hi), min(max(fitLo, 0), fitHi)
	// Dividing first keeps the edges exactly on their pixels.
	return func(v float32) float32 {
		switch {
		case v < fixed:
			return fitFixed - (fixed-v)/(fixed-lo)*(fitFixed-fitLo)
		case v > fixed:
			return fitFixed + (v-fixed)/(hi-fixed)*(fitHi-fitFixed)
		}
		return fitFixed
	}
}

// isBar reports whether an outline is one horizontal bar: a single contour,
// wider than tall, with no point between its top and its bottom edge.
func isBar(outline goFont.GlyphOutline) bool {
	box := outlineBox(outline)
	contours := 0
	for _, seg := range outline.Segments {
		if seg.Op == ot.SegmentOpMoveTo {
			contours++
		}
		for _, p := range seg.ArgsSlice() {
			if p.Y != box.minY && p.Y != box.maxY {
				return false
			}
		}
	}
	return contours == 1 && box.maxX-box.minX > box.maxY-box.minY
}

// fitBarAcrossLine returns the grid-fitting of a bar off the baseline, as a
// hyphen: a shift that puts its top edge on a whole pixel. Hinting aligns a
// single stem and keeps its thickness, which so grows evenly with the font
// size.
func fitBarAcrossLine(top float32) func(float32) float32 {
	fitTop := float32(math.Round(float64(top)))
	return func(v float32) float32 { return fitTop + (v - top) }
}

// renderGlyphTransformed is [RenderGlyph] for an outline mapped through m.
// The returned info carries the mask's size and its place relative to the
// pen (DrMin*, DrMax*, Width, Height); Advance is not set.
//
// Under an axis-aligned m the vertical extent is grid-fitted as in
// RenderGlyph (the exact top edge on mask row 0, a rounded DrMinY). Under a
// quarter turn the horizontal one is, by fitAcrossLine, or by fitBarAcrossLine
// for a bar off the baseline. With a different scale along each axis that is at
// the size the glyph has across its line on the device, and the scale along the
// line only stretches it: Skia hints at that size
// (SkScalerContextRec::computeMatrices with PreMatrixScale::kVertical,
// src/core/SkScalerContext.cpp:1060-1065, 1092-1093 @ skia
// 0426edc17189413179d678b2cb18ba27d97a364b). Any other m gets no
// grid-fitting, as Skia does not hint a rotated or skewed outline: both mask
// origins are floored.
func renderGlyphTransformed(face *goFont.Face, gid goFont.GID, scale float32, m glyphMatrix, antiAlias bool) (*GlyphInfo, []byte) {
	outline, ok := glyphOutline(face, gid)
	if !ok {
		return &GlyphInfo{}, nil
	}
	if !antiAlias {
		outline, scale = snapOutline(outline, scale)
	}
	// Font units, y up, to device pixels, y down, relative to the pen.
	pt := func(p ot.SegmentPoint) (float32, float32) {
		x, y := p.X*scale, -p.Y*scale
		return m.xx*x + m.xy*y, m.yx*x + m.yy*y
	}

	minX, minY := float32(math.Inf(1)), float32(math.Inf(1))
	maxX, maxY := float32(math.Inf(-1)), float32(math.Inf(-1))
	for _, seg := range outline.Segments {
		for _, p := range seg.ArgsSlice() {
			x, y := pt(p)
			minX, maxX = min(minX, x), max(maxX, x)
			minY, maxY = min(minY, y), max(maxY, y)
		}
	}

	fitX := func(x float32) float32 { return x }
	if m.isQuarterTurn() {
		if (minX > 0 || maxX < 0) && isBar(outline) {
			top, _ := pt(ot.SegmentPoint{Y: outlineBox(outline).maxY})
			fitX = fitBarAcrossLine(top)
		} else {
			fitX = fitAcrossLine(minX, maxX)
		}
		minX, maxX = fitX(minX), fitX(maxX)
	}

	// Pixel bounds, with 1px of trailing padding for anti-aliasing.
	pixMinX := int(math.Floor(float64(minX)))
	offX := float32(pixMinX)
	w := int(math.Ceil(float64(maxX))) + 1 - pixMinX
	pixMinY := int(math.Floor(float64(minY)))
	offY := float32(pixMinY)
	h := int(math.Ceil(float64(maxY))) + 1 - pixMinY
	if m.isAxisAligned() {
		pixMinY = int(math.Round(float64(minY)))
		offY = minY
		h = int(math.Ceil(float64(maxY-minY))) + 1
	}
	if w <= 0 || h <= 0 {
		return &GlyphInfo{}, nil
	}

	r := newOutlineRasterizer(w, h, antiAlias)
	at := func(p ot.SegmentPoint) (float32, float32) {
		x, y := pt(p)
		return fitX(x) - offX, y - offY
	}
	for _, seg := range outline.Segments {
		ax, ay := at(seg.Args[0])
		switch seg.Op {
		case ot.SegmentOpMoveTo:
			r.MoveTo(ax, ay)
		case ot.SegmentOpLineTo:
			r.LineTo(ax, ay)
		case ot.SegmentOpQuadTo:
			bx, by := at(seg.Args[1])
			r.QuadTo(ax, ay, bx, by)
		case ot.SegmentOpCubeTo:
			bx, by := at(seg.Args[1])
			cx, cy := at(seg.Args[2])
			r.CubeTo(ax, ay, bx, by, cx, cy)
		}
	}
	alpha := r.draw(w, h)

	return &GlyphInfo{
		DrMinX: int16(pixMinX),
		DrMinY: int16(pixMinY),
		DrMaxX: int16(pixMinX + w),
		DrMaxY: int16(pixMinY + h),
		Width:  uint16(w),
		Height: uint16(h),
	}, alpha
}

// transformedGlyphKey identifies a transformed glyph mask by what it was
// rasterized from (openedFont.glyphRaster). The face stands for the font,
// not its fontID, which a provider reuses.
type transformedGlyphKey struct {
	face *goFont.Face
	size float32
	gid  uint32
	m    glyphMatrix
	// antiAlias is what [SetFontAntiAlias] set.
	antiAlias bool
}

// transformedGlyph is a glyph as transformedGlyphCache keeps it: a mask, or a
// bitmap in colour, and then no mask.
type transformedGlyph struct {
	tier2Glyph
	color *colorGlyph
}

// transformedGlyphCacheBytes bounds the pixel bytes transformedGlyphCache
// keeps. An animated rotation asks for a new set of masks every frame, so
// the cache is emptied when full rather than left to grow.
const transformedGlyphCacheBytes = 8 << 20

// transformedGlyphEntryBytes is what a cached glyph counts for besides its
// pixels: the key, the entry and its share of the map.
const transformedGlyphEntryBytes = 128

// transformedGlyphCache holds the glyph masks rasterized through a matrix,
// the counterpart of Skia's strike keyed on fPost2x2, all colour glyphs, and the
// masks of all text without anti-aliasing ([SetFontAntiAlias]).
type transformedGlyphCache struct {
	mu     sync.Mutex
	glyphs map[transformedGlyphKey]*transformedGlyph
	bytes  int
}

// transformedGlyph returns glyph gid of the font of at size pixels per em
// under m, rasterizing it on first use. A glyph with neither a colour bitmap
// nor an outline has an empty mask.
func (tl *HarfBuzzTextLayout) transformedGlyph(of *openedFont, size float32, gid uint32, m glyphMatrix) *transformedGlyph {
	c := &tl.transformed
	key := transformedGlyphKey{face: of.face, size: size, gid: gid, m: m, antiAlias: fontAntiAlias()}
	c.mu.Lock()
	defer c.mu.Unlock()
	if g, ok := c.glyphs[key]; ok {
		return g
	}

	g := &transformedGlyph{color: of.colorGlyph(gid, size, m)}
	cost := transformedGlyphEntryBytes
	if g.color != nil {
		cost += g.color.rasterize(transformedGlyphCacheBytes - cost)
	} else {
		var info *GlyphInfo
		if !key.antiAlias {
			size, m = m.splitScale(size)
		}
		scale := size / float32(of.face.Upem())
		if m == identityGlyphMatrix {
			info, g.alpha = renderGlyph(of.face, goFont.GID(gid), scale, key.antiAlias)
		} else {
			info, g.alpha = renderGlyphTransformed(of.face, goFont.GID(gid), scale, m, key.antiAlias)
		}
		g.info = *info
		cost += len(g.alpha)
	}
	if c.bytes+cost > transformedGlyphCacheBytes {
		c.clear()
	}
	if c.glyphs == nil {
		c.glyphs = make(map[transformedGlyphKey]*transformedGlyph)
	}
	c.glyphs[key] = g
	c.bytes += cost
	return g
}

// reset empties the cache, for the layout to call when it lets go of a
// font: the keys hold font faces.
func (c *transformedGlyphCache) reset() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.clear()
}

// clear empties the cache; the caller holds mu.
func (c *transformedGlyphCache) clear() {
	c.glyphs = nil
	c.bytes = 0
}
