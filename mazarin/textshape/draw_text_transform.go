package textshape

import (
	"image"
	"math"
	"sync"

	goFont "github.com/go-text/typesetting/font"
	ot "github.com/go-text/typesetting/font/opentype"
	"golang.org/x/image/vector"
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

// glyphMatrix is the 2×2 of a draw matrix, Skia's SkScalerContextRec::fPost2x2:
// an outline point (x, y) in pixels, y down, maps to (xx·x + xy·y, yx·x + yy·y).
type glyphMatrix struct {
	xx, yx, xy, yy float32
}

// newGlyphMatrix returns the 2×2 of m without the rounding noise of a
// composed matrix (matrixEpsilon): scale(s) rotate(360deg) is the glyph
// matrix of scale(s), and takes the same route to the same pixels.
func newGlyphMatrix(m Matrix) glyphMatrix {
	gm := glyphMatrix{xx: float32(m.XX), yx: float32(m.YX), xy: float32(m.XY), yy: float32(m.YY)}
	if m.isAxisAligned() {
		gm.xy, gm.yx = 0, 0
		if math.Abs(m.XX-m.YY) < matrixEpsilon {
			gm.yy = gm.xx
		}
	}
	return gm
}

// identityGlyphMatrix leaves the outline as rasterized.
var identityGlyphMatrix = glyphMatrix{xx: 1, yy: 1}

// isAxisAligned reports whether m only scales (or mirrors) along the axes.
func (m glyphMatrix) isAxisAligned() bool { return m.xy == 0 && m.yx == 0 }

// glyphRaster splits the 2×2 of m, for glyphs of the font of, into the
// pixels per font unit to rasterize at and the matrix left to apply to the
// outline. A uniform scale is all font size, with the identity left over:
// the glyphs are then rasterized by [RenderGlyph] exactly as a provider
// rasterizes them for a font opened at the scaled size.
func (of *openedFont) glyphRaster(m Matrix) (scale float32, gm glyphMatrix) {
	gm = newGlyphMatrix(m)
	if gm.isAxisAligned() && gm.xx == gm.yy && gm.xx > 0 {
		return float32(float64(of.size)*m.XX) / float32(of.face.Upem()), identityGlyphMatrix
	}
	return of.scale(), gm
}

// maxGlyphMaskSize is the device text size above which glyphs are filled as
// paths, ShouldDrawAsPath's memoryLimit.
const maxGlyphMaskSize = 256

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
	dc.drawGlyphsTransformed(of, m, affine, glyphs, positions, blend)
	return true
}

// drawGlyphsTransformed draws glyphs of the font of, their origins at
// positions in user space, through the draw matrix textMatrix returned.
func (dc *DrawContextImpl) drawGlyphsTransformed(of *openedFont, m Matrix, affine bool, glyphs []uint32, positions []Point, blend glyphBlend) {
	if !affine || shouldDrawAsPath(of.size, m) {
		dc.withScratchPath(func() {
			saved := dc.gs
			dc.gs.fillPattern = NewSolidPattern(dc.gs.color)
			dc.gs.fillRule = FillRuleWinding
			dc.gs.antiAlias = true
			for i, gid := range glyphs {
				dc.fillGlyphOutline(of, gid, positions[i].X, positions[i].Y)
			}
			dc.gs = saved
		})
		return
	}

	scale, gm := of.glyphRaster(m)
	for i, gid := range glyphs {
		// Masks are rasterized for a pen on the pixel grid. Along the axes
		// the pen snaps as on the untransformed route (x floored, y
		// rounded), so text under a scale has the pixels of the same text
		// in a font of the scaled size; otherwise no axis is the line's,
		// and both round to the nearest pixel, Skia's rounding for glyphs
		// without sub-pixel positioning
		// (SkGlyphPositionRoundingSpec::HalfAxisSampleFreq,
		// src/core/SkGlyph.cpp:697-700 @ skia
		// d19e557ac3175dc4f9e52d86dd1476c4dfe06a3e).
		dx, dy := m.TransformPoint(positions[i].X, positions[i].Y)
		if !isPixelCoord(dx) || !isPixelCoord(dy) {
			continue
		}
		g := dc.tl.transformedGlyph(of.face, scale, gid, gm)
		if len(g.alpha) == 0 {
			continue
		}
		originX := math.Floor(dx)
		if !gm.isAxisAligned() {
			originX = math.Round(dx)
		}
		dc.compositeGlyphMask(g.alpha, int(g.info.Width), int(g.info.Height),
			int(originX)+int(g.info.DrMinX), int(math.Round(dy))+int(g.info.DrMinY), blend)
	}
}

// fillGlyphOutline fills one glyph's outline, its origin at (x, y) in the
// text's space, through the current transform, with the current fill state. An
// origin that does not map to finite numbers draws nothing.
func (dc *DrawContextImpl) fillGlyphOutline(of *openedFont, gid uint32, x, y float64) {
	if dx, dy := dc.transformPoint(x, y); math.IsNaN(dx+dy) || math.IsInf(dx+dy, 0) {
		return
	}
	outline, ok := of.face.GlyphDataOutline(uint16(gid))
	if !ok || len(outline.Segments) == 0 {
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

// renderGlyphTransformed is [RenderGlyph] for an outline mapped through m.
// The returned info carries the mask's size and its place relative to the
// pen (DrMin*, DrMax*, Width, Height); Advance is not set.
//
// Under an axis-aligned m the vertical extent is grid-fitted as in
// RenderGlyph (the exact top edge on mask row 0, a rounded DrMinY). Any
// other m gets no grid-fitting, as FreeType does not hint a rotated or
// skewed outline: both mask origins are floored.
func renderGlyphTransformed(face *goFont.Face, gid goFont.GID, scale float32, m glyphMatrix) (*GlyphInfo, []byte) {
	outline, ok := face.GlyphDataOutline(uint16(gid))
	if !ok || len(outline.Segments) == 0 {
		return &GlyphInfo{}, nil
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

	// Pixel bounds, with 1px of trailing padding for anti-aliasing.
	pixMinX := int(math.Floor(float64(minX)))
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

	r := vector.NewRasterizer(w, h)
	offX := float32(pixMinX)
	at := func(p ot.SegmentPoint) (float32, float32) {
		x, y := pt(p)
		return x - offX, y - offY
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
	alpha := image.NewAlpha(image.Rect(0, 0, w, h))
	r.Draw(alpha, alpha.Bounds(), image.Opaque, image.Point{})

	return &GlyphInfo{
		DrMinX: int16(pixMinX),
		DrMinY: int16(pixMinY),
		DrMaxX: int16(pixMinX + w),
		DrMaxY: int16(pixMinY + h),
		Width:  uint16(w),
		Height: uint16(h),
	}, alpha.Pix
}

// transformedGlyphKey identifies a transformed glyph mask by what it was
// rasterized from (openedFont.glyphRaster). The face stands for the font,
// not its fontID, which a provider reuses.
type transformedGlyphKey struct {
	face  *goFont.Face
	scale float32
	gid   uint32
	m     glyphMatrix
}

// transformedGlyphCacheBytes bounds the mask bytes transformedGlyphCache
// keeps. An animated rotation asks for a new set of masks every frame, so
// the cache is emptied when full rather than left to grow.
const transformedGlyphCacheBytes = 8 << 20

// transformedGlyphEntryBytes is what a cached glyph counts for besides its
// mask: the key, the entry and its share of the map.
const transformedGlyphEntryBytes = 128

// transformedGlyphCache holds the glyph masks rasterized through a matrix,
// the counterpart of Skia's strike keyed on fPost2x2.
type transformedGlyphCache struct {
	mu     sync.Mutex
	glyphs map[transformedGlyphKey]*tier2Glyph
	bytes  int
}

// transformedGlyph returns the mask of face's glyph gid at scale pixels per
// font unit under m, rasterizing it on first use. A glyph with no outline has
// an empty mask.
func (tl *HarfBuzzTextLayout) transformedGlyph(face *goFont.Face, scale float32, gid uint32, m glyphMatrix) *tier2Glyph {
	c := &tl.transformed
	key := transformedGlyphKey{face: face, scale: scale, gid: gid, m: m}
	c.mu.Lock()
	defer c.mu.Unlock()
	if g, ok := c.glyphs[key]; ok {
		return g
	}

	var info *GlyphInfo
	var alpha []byte
	if m == identityGlyphMatrix {
		info, alpha = RenderGlyph(face, goFont.GID(gid), scale)
	} else {
		info, alpha = renderGlyphTransformed(face, goFont.GID(gid), scale, m)
	}
	g := &tier2Glyph{info: *info, alpha: alpha}

	cost := transformedGlyphEntryBytes + len(alpha)
	if c.bytes+cost > transformedGlyphCacheBytes {
		c.clear()
	}
	if c.glyphs == nil {
		c.glyphs = make(map[transformedGlyphKey]*tier2Glyph)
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
