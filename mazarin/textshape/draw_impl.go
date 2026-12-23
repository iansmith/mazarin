package textshape

import (
	"image"
	"image/color"
	"math"

	xdraw "golang.org/x/image/draw"
	"golang.org/x/image/math/f64"
)

// pathOp identifies a stored path command.
type pathOp int

const (
	pathMoveTo    pathOp = iota
	pathLineTo
	pathQuadTo
	pathCubicTo
	pathClose
)

// pathSeg is a single stored path command with up to 3 (x,y) pairs.
type pathSeg struct {
	op   pathOp
	args [6]float64 // x1,y1, x2,y2, x3,y3
	// hom is a MoveTo/LineTo end point before the perspective divide
	// (W = 1 in affine mode); nearPlaneClipPath clips it against the
	// camera near-plane.
	hom homogeneousPoint
}

// graphicsState holds all saveable/restorable drawing state (no image buffer).
type graphicsState struct {
	matrix Matrix
	// proj holds an optional 3×3 projective (homography) transform in
	// row-major order. When hasProj is true, point transforms use proj
	// (with a perspective divide) instead of the affine `matrix`. This
	// supports CSS 3D transforms with a perspective component, where a
	// z=0 element plane projects to screen via a 2D homography rather
	// than a 2D affine map. graphicsState is copied by value on
	// Save/Restore, so these fields snapshot/restore automatically.
	proj    [9]float64
	hasProj bool

	color color.Color
	fillPattern   Pattern
	strokePattern Pattern
	lineWidth     float64
	lineCap       LineCap
	lineJoin      LineJoin
	miterLimit    float64 // SVG/CSS stroke-miterlimit; ratio cap for LineJoinMiter. Default 4.
	fillRule      FillRule
	dashes        []float64
	dashPhase     float64 // SetDashPhase
	clipMask      *image.Alpha    // canvas-sized 0..255 coverage mask for clips that are not a whole-pixel rect; nil when the clip is rect-only
	clipRect      image.Rectangle // axis-aligned clip rectangle (also the bounding box of clipMask when one is set)
	hasClipRect   bool
	// antiAlias is SkPaint's anti-alias flag (SetAntiAlias): it selects
	// analytic edge coverage or Skia's non-AA centre sampling for Fill,
	// Stroke, FillRectangle and DrawImage*.
	antiAlias bool
}

// groupEntry holds the image buffer saved by PushGroup.
type groupEntry struct {
	im *image.RGBA
}

// DrawContextImpl is the concrete implementation of [DrawContext].
type DrawContextImpl struct {
	width  int
	height int
	im     *image.RGBA

	// path state
	path       []pathSeg
	hasCurrent bool
	// projBehindCamera is set while building a path under a projective
	// (perspective) transform if any vertex falls on or behind the camera
	// near-plane (homogeneous W ≤ projNearEpsilon). Such a vertex cannot be
	// projected — W ≤ 0 mirrors geometry to the front and W ≈ 0 explodes to
	// unbounded screen coordinates — so Fill and Clip first clip the path
	// against the near-plane (nearPlaneClipPath); a stroke, or a path with
	// curve segments, is dropped whole. Reset by ClearPath.
	projBehindCamera bool
	startX     float64
	startY     float64
	currentX   float64
	currentY   float64

	// graphics state
	gs graphicsState

	// stacks
	gsStack    []graphicsState
	groupStack []groupEntry

	// text
	tl *HarfBuzzTextLayout
}

// NewDrawContext creates a DrawContextImpl rendering onto a new width×height
// RGBA image, using provider for glyph bitmaps.
func NewDrawContext(width, height int, provider GlyphProvider) *DrawContextImpl {
	dc := &DrawContextImpl{
		width:  width,
		height: height,
		im:     image.NewRGBA(image.Rect(0, 0, width, height)),
		tl:     NewTextLayoutWithProvider(provider),
	}
	dc.gs = graphicsState{
		matrix:        IdentityMatrix(),
		color:         color.Transparent,
		fillPattern:   NewSolidPattern(color.White),
		strokePattern: NewSolidPattern(color.Black),
		lineWidth:     1,
		miterLimit:    4,
		fillRule:      FillRuleWinding,
		antiAlias:     true,
	}
	return dc
}

// NewDrawContextForImage creates a DrawContextImpl that renders onto an
// existing RGBA image, using provider for glyph bitmaps.
func NewDrawContextForImage(target *image.RGBA, provider GlyphProvider) *DrawContextImpl {
	b := target.Bounds()
	dc := &DrawContextImpl{
		width:  b.Dx(),
		height: b.Dy(),
		im:     target,
		tl:     NewTextLayoutWithProvider(provider),
	}
	dc.gs = graphicsState{
		matrix:        IdentityMatrix(),
		color:         color.Transparent,
		fillPattern:   NewSolidPattern(color.White),
		strokePattern: NewSolidPattern(color.Black),
		lineWidth:     1,
		miterLimit:    4,
		fillRule:      FillRuleWinding,
		antiAlias:     true,
	}
	return dc
}

// Clear fills the entire canvas with the current color (set via SetColor).
func (dc *DrawContextImpl) Clear() {
	xdraw.Draw(dc.im, dc.im.Bounds(), image.NewUniform(dc.gs.color), image.Point{}, xdraw.Src)
}

// --- Canvas ---

func (dc *DrawContextImpl) Image() image.Image { return dc.im }
func (dc *DrawContextImpl) Width() int          { return dc.width }
func (dc *DrawContextImpl) Height() int         { return dc.height }

// NewChildContext creates an off-screen DrawContext rendering onto the
// given target image, sharing the same text layout engine (and thus the
// same GlyphProvider and open fonts).
func (dc *DrawContextImpl) NewChildContext(target *image.RGBA) DrawContext {
	b := target.Bounds()
	child := &DrawContextImpl{
		width:  b.Dx(),
		height: b.Dy(),
		im:     target,
		tl:     dc.tl,
	}
	child.gs = graphicsState{
		matrix:        IdentityMatrix(),
		color:         color.Transparent,
		fillPattern:   NewSolidPattern(color.White),
		strokePattern: NewSolidPattern(color.Black),
		lineWidth:     1,
		miterLimit:    4,
		fillRule:      FillRuleWinding,
		antiAlias:     dc.gs.antiAlias,
	}
	return child
}

// --- Graphics state ---

func (dc *DrawContextImpl) SetColor(c color.Color) {
	dc.gs.color = c
	dc.gs.fillPattern = NewSolidPattern(c)
	dc.gs.strokePattern = NewSolidPattern(c)
}

func (dc *DrawContextImpl) SetFillStyle(p Pattern) {
	if sp, ok := p.(*solidPattern); ok {
		dc.gs.color = sp.c
	}
	dc.gs.fillPattern = p
}

func (dc *DrawContextImpl) SetStrokeStyle(p Pattern) {
	dc.gs.strokePattern = p
}

func (dc *DrawContextImpl) SetLineWidth(w float64)       { dc.gs.lineWidth = w }
func (dc *DrawContextImpl) SetLineCap(lc LineCap)        { dc.gs.lineCap = lc }
func (dc *DrawContextImpl) SetLineJoin(lj LineJoin)      { dc.gs.lineJoin = lj }
func (dc *DrawContextImpl) SetMiterLimit(limit float64)  { dc.gs.miterLimit = limit }
func (dc *DrawContextImpl) SetFillRule(fr FillRule)      { dc.gs.fillRule = fr }
func (dc *DrawContextImpl) SetDash(dashes ...float64)    { dc.gs.dashes = append([]float64(nil), dashes...) }
func (dc *DrawContextImpl) SetDashPhase(phase float64)   { dc.gs.dashPhase = phase }

// SetAntiAlias mirrors SkPaint::setAntiAlias (see [DrawContext]).
func (dc *DrawContextImpl) SetAntiAlias(antiAlias bool) { dc.gs.antiAlias = antiAlias }

// IsAntiAlias mirrors SkPaint::isAntiAlias.
func (dc *DrawContextImpl) IsAntiAlias() bool { return dc.gs.antiAlias }

// --- Transform stack ---

func (dc *DrawContextImpl) Push() {
	saved := dc.gs
	saved.dashes = append([]float64(nil), dc.gs.dashes...)
	dc.gsStack = append(dc.gsStack, saved)
}

func (dc *DrawContextImpl) Pop() {
	n := len(dc.gsStack)
	if n == 0 {
		return
	}
	dc.gs = dc.gsStack[n-1]
	dc.gsStack = dc.gsStack[:n-1]
}

// Clip intersects the clip with the current path without anti-aliasing:
// ClipPath(ClipOpIntersect, false).
func (dc *DrawContextImpl) Clip() { dc.ClipPath(ClipOpIntersect, false) }

// ClipPath combines the current path with the clip by op, mirroring
// SkCanvas::clipPath(path, op, doAntiAlias) — the call Blink's
// GraphicsContext::ClipPath / ClipRect / ClipRRect make
// (platform/graphics/graphics_context.cc:935-954 @
// a9f50e522efa9005e6ec765a9a785c74f5c2c86b). An intersecting rectangle
// that covers whole pixels — any axis-aligned rectangle without
// anti-aliasing, whose edges round half up as SkRect::round, or an
// anti-aliased one already on the pixel grid — is kept as the fast
// clipRect. Any other path is rasterized into a canvas-sized coverage mask
// (analytic coverage with doAntiAlias, Skia's centre sampling without),
// complemented for ClipOpDifference, and multiplied into the active clip.
func (dc *DrawContextImpl) ClipPath(op ClipOp, doAntiAlias bool) {
	// Clear the path on every exit path — including panics or early returns —
	// so a malformed clip request from one caller (e.g. a renderer panicking
	// mid-Clip on a rounded path) doesn't leave residual segments that would
	// then poison the next caller's DrawRectangle+Clip pair.
	defer dc.ClearPath()

	if len(dc.path) == 0 {
		return
	}
	if dc.projBehindCamera {
		// Clip to the part of the path in front of the camera near-plane.
		// Nothing in front (or an unclippable curved path) clips out all
		// (intersect) or nothing (difference).
		clipped := dc.nearPlaneClipPath()
		if len(clipped) == 0 {
			if op == ClipOpIntersect {
				dc.gs.clipMask = nil
				dc.gs.clipRect = image.Rectangle{}
				dc.gs.hasClipRect = true
			}
			return
		}
		dc.path = clipped
	}
	if rect, ok := dc.pathIsAxisAlignedRect(); ok && op == ClipOpIntersect {
		if r, ok := pixelClipRect(rect, doAntiAlias); ok {
			dc.intersectClipRect(r)
			return
		}
	}

	mask := dc.rasterizeClipMask(doAntiAlias)
	if mask == nil {
		return
	}
	bbox := dc.pathBoundingBox()
	if op == ClipOpDifference {
		for i, c := range mask.Pix {
			mask.Pix[i] = 255 - c
		}
		bbox = dc.im.Bounds()
	}
	// Intersect with any existing clip. `mask` is freshly allocated, so
	// mutating it in place is safe even if the parent's mask is shared.
	if dc.gs.clipMask != nil {
		multiplyMasks(mask, dc.gs.clipMask)
	}
	if dc.gs.hasClipRect {
		mask = intersectMaskWithRect(mask, dc.gs.clipRect)
		bbox = bbox.Intersect(dc.gs.clipRect)
	}
	// Maintain clipRect as the mask's bounding box so the existing
	// rasterizer-size clamps in fillWithPattern / FillRectangle stay tight.
	dc.gs.clipMask = mask
	dc.gs.clipRect = bbox
	dc.gs.hasClipRect = true
}

// pixelClipRect returns the whole-pixel device rectangle an axis-aligned
// rect clip covers, and whether the clip is exactly that rectangle: always
// without anti-aliasing (edges round half up, SkRect::round), and with it
// only when the edges already lie on the pixel grid.
func pixelClipRect(rect [4]float64, doAntiAlias bool) (image.Rectangle, bool) {
	if doAntiAlias {
		for _, v := range rect {
			if !onPixelGrid(v) {
				return image.Rectangle{}, false
			}
		}
	}
	return image.Rect(skRoundToInt(rect[0]), skRoundToInt(rect[1]),
		skRoundToInt(rect[2]), skRoundToInt(rect[3])), true
}

// intersectClipRect intersects the clip with the whole-pixel rectangle r.
func (dc *DrawContextImpl) intersectClipRect(r image.Rectangle) {
	if dc.gs.clipMask != nil {
		// rect ∩ mask: zero the mask outside the rect, keep it a mask.
		// Clone first — the existing mask may be shared with a graphics
		// state still on the Push/Pop stack.
		dc.gs.clipMask = intersectMaskWithRect(cloneAlpha(dc.gs.clipMask), r)
	}
	if dc.gs.hasClipRect {
		r = r.Intersect(dc.gs.clipRect)
	}
	dc.gs.clipRect = r
	dc.gs.hasClipRect = true
}

// rasterizeClipMask rasterizes the current path's coverage into a
// canvas-sized image.Alpha. It shares pathCoverage(pathBounds()) with
// fillWithPattern, so a clip and a fill of the same path cover the same
// pixels identically.
func (dc *DrawContextImpl) rasterizeClipMask(doAntiAlias bool) *image.Alpha {
	cb := dc.im.Bounds()
	if cb.Dx() <= 0 || cb.Dy() <= 0 {
		return nil
	}
	mask := image.NewAlpha(image.Rect(0, 0, cb.Dx(), cb.Dy()))
	bbox := dc.pathBounds()
	xdraw.Draw(mask, bbox, dc.pathCoverage(bbox, doAntiAlias), image.Point{}, xdraw.Src)
	return mask
}

// cloneAlpha returns a deep copy of an image.Alpha.
func cloneAlpha(src *image.Alpha) *image.Alpha {
	dst := image.NewAlpha(src.Rect)
	copy(dst.Pix, src.Pix)
	return dst
}

// multiplyMasks multiplies dst by src in place — the intersection of two
// coverage masks (an anti-aliased clip's edge coverage scales whatever the
// enclosing clip lets through). Both must be the same canvas-sized bounds.
func multiplyMasks(dst, src *image.Alpha) {
	n := min(len(dst.Pix), len(src.Pix))
	for i := 0; i < n; i++ {
		dst.Pix[i] = mulCoverage(dst.Pix[i], src.Pix[i])
	}
}

// intersectMaskWithRect zeroes a canvas-sized coverage mask outside the
// given rectangle, returning the same mask.
func intersectMaskWithRect(mask *image.Alpha, r image.Rectangle) *image.Alpha {
	b := mask.Bounds()
	for y := b.Min.Y; y < b.Max.Y; y++ {
		for x := b.Min.X; x < b.Max.X; x++ {
			if x < r.Min.X || x >= r.Max.X || y < r.Min.Y || y >= r.Max.Y {
				mask.Pix[y*mask.Stride+x] = 0
			}
		}
	}
	return mask
}

// clipCoverageAt returns the clip's coverage (0..255) of canvas pixel
// (x, y): 0 outside the clip rect, the mask value inside a mask clip, and
// 255 when no clip is active.
func (dc *DrawContextImpl) clipCoverageAt(x, y int) uint8 {
	if dc.gs.hasClipRect && !(image.Point{x, y}).In(dc.gs.clipRect) {
		return 0
	}
	if dc.gs.clipMask == nil {
		return 255
	}
	return dc.gs.clipMask.AlphaAt(x, y).A
}

// pathBoundingBox returns the integer-pixel bounding rectangle of every point
// in the current path. Used as a fallback for Clip() when the path isn't a
// simple axis-aligned rectangle.
func (dc *DrawContextImpl) pathBoundingBox() image.Rectangle {
	if len(dc.path) == 0 {
		return image.Rectangle{}
	}
	minX, minY := math.Inf(1), math.Inf(1)
	maxX, maxY := math.Inf(-1), math.Inf(-1)
	for _, seg := range dc.path {
		// Each pathSeg holds up to 3 (x,y) pairs in args[0..5]; only the
		// pairs actually written by the op contribute. To keep this simple
		// and correct we walk all 6 floats but treat unset pairs (both 0)
		// as a no-op. That matches MoveTo/LineTo/Quadratic/Cubic which
		// always overwrite the relevant slots before appending.
		pairs := []struct{ x, y float64 }{
			{seg.args[0], seg.args[1]},
			{seg.args[2], seg.args[3]},
			{seg.args[4], seg.args[5]},
		}
		for _, p := range pairs {
			if p.x == 0 && p.y == 0 {
				continue
			}
			if p.x < minX {
				minX = p.x
			}
			if p.x > maxX {
				maxX = p.x
			}
			if p.y < minY {
				minY = p.y
			}
			if p.y > maxY {
				maxY = p.y
			}
		}
	}
	if math.IsInf(minX, 1) {
		return image.Rectangle{}
	}
	return image.Rect(int(math.Floor(minX)), int(math.Floor(minY)),
		int(math.Ceil(maxX)), int(math.Ceil(maxY)))
}

// pathIsAxisAlignedRect returns the bounding rectangle if the current
// path is a simple axis-aligned rectangle (MoveTo + 3 LineTo + Close),
// as produced by DrawRectangle. The returned array is [minX, minY, maxX, maxY].
func (dc *DrawContextImpl) pathIsAxisAlignedRect() ([4]float64, bool) {
	n := len(dc.path)
	// DrawRectangle produces: MoveTo, LineTo, LineTo, LineTo, Close = 5 segments.
	if n != 5 {
		return [4]float64{}, false
	}
	if dc.path[0].op != pathMoveTo ||
		dc.path[1].op != pathLineTo ||
		dc.path[2].op != pathLineTo ||
		dc.path[3].op != pathLineTo ||
		dc.path[4].op != pathClose {
		return [4]float64{}, false
	}

	// Extract the 4 corners.
	x0, y0 := dc.path[0].args[0], dc.path[0].args[1]
	x1, y1 := dc.path[1].args[0], dc.path[1].args[1]
	x2, y2 := dc.path[2].args[0], dc.path[2].args[1]
	x3, y3 := dc.path[3].args[0], dc.path[3].args[1]

	// Check axis-aligned: edges must be horizontal or vertical.
	// DrawRectangle produces: (x,y)→(x+w,y)→(x+w,y+h)→(x,y+h)→close
	// So: edge 0→1 horizontal, 1→2 vertical, 2→3 horizontal, 3→0 vertical.
	if y0 != y1 || x1 != x2 || y2 != y3 || x3 != x0 {
		return [4]float64{}, false
	}

	minX := math.Min(x0, x1)
	maxX := math.Max(x0, x1)
	minY := math.Min(y0, y2)
	maxY := math.Max(y0, y2)
	return [4]float64{minX, minY, maxX, maxY}, true
}

// ResetClip removes the active clip mask.
func (dc *DrawContextImpl) ResetClip() {
	dc.gs.clipMask = nil
	dc.gs.hasClipRect = false
}

func (dc *DrawContextImpl) ClipBounds() image.Rectangle {
	if dc.gs.hasClipRect {
		return dc.gs.clipRect
	}
	return dc.im.Bounds()
}

func (dc *DrawContextImpl) Translate(x, y float64) {
	if dc.gs.hasProj {
		dc.gs.proj = mul3(dc.gs.proj, [9]float64{1, 0, x, 0, 1, y, 0, 0, 1})
		return
	}
	dc.gs.matrix = dc.gs.matrix.Translate(x, y)
}

func (dc *DrawContextImpl) Scale(x, y float64) {
	if dc.gs.hasProj {
		dc.gs.proj = mul3(dc.gs.proj, [9]float64{x, 0, 0, 0, y, 0, 0, 0, 1})
		return
	}
	dc.gs.matrix = dc.gs.matrix.Scale(x, y)
}

func (dc *DrawContextImpl) Rotate(angle float64) {
	if dc.gs.hasProj {
		c, s := math.Cos(angle), math.Sin(angle)
		dc.gs.proj = mul3(dc.gs.proj, [9]float64{c, -s, 0, s, c, 0, 0, 0, 1})
		return
	}
	dc.gs.matrix = dc.gs.matrix.Rotate(angle)
}

func (dc *DrawContextImpl) RotateAbout(angle, x, y float64) {
	dc.Translate(x, y)
	dc.Rotate(angle)
	dc.Translate(-x, -y)
}

func (dc *DrawContextImpl) MultiplyMatrix(xx, yx, xy, yy, x0, y0 float64) {
	m := Matrix{XX: xx, YX: yx, XY: xy, YY: yy, X0: x0, Y0: y0}
	if dc.gs.hasProj {
		// Already projective: fold the affine multiply into the
		// homography so composition order matches the affine path
		// (new transform applied to local coordinates first).
		dc.gs.proj = mul3(dc.gs.proj, affineTo3(m))
		return
	}
	dc.gs.matrix = m.Multiply(dc.gs.matrix)
}

// MultiplyProjectiveMatrix composes a 3×3 projective (homography) transform,
// in row-major order, onto the current transform. After this call the
// graphics state is in projective mode: point transforms apply the
// homography with a perspective divide. Mirrors the role of MultiplyMatrix
// for the affine case. Used to render CSS 3D transforms whose composed
// projection of the z=0 element plane carries a perspective component.
func (dc *DrawContextImpl) MultiplyProjectiveMatrix(m00, m01, m02, m10, m11, m12, m20, m21, m22 float64) {
	m := [9]float64{m00, m01, m02, m10, m11, m12, m20, m21, m22}
	if !dc.gs.hasProj {
		// Promote the current affine matrix to a 3×3 base, then compose.
		dc.gs.proj = affineTo3(dc.gs.matrix)
		dc.gs.hasProj = true
	}
	// Apply m to the local point first (innermost), with the existing
	// transform wrapping outside — matching MultiplyMatrix's composition
	// order (verified: m.Multiply(g) applies m before g).
	dc.gs.proj = mul3(dc.gs.proj, m)
}

// transformPoint applies the current matrix to a point.
func (dc *DrawContextImpl) transformPoint(x, y float64) (float64, float64) {
	if dc.gs.hasProj {
		return dc.projectHomogeneous(x, y).device()
	}
	return dc.gs.matrix.TransformPoint(x, y)
}

// projectHomogeneous returns (x,y) under the current transform before the
// perspective divide (W = 1 in affine mode).
func (dc *DrawContextImpl) projectHomogeneous(x, y float64) homogeneousPoint {
	if !dc.gs.hasProj {
		tx, ty := dc.gs.matrix.TransformPoint(x, y)
		return homogeneousPoint{tx, ty, 1}
	}
	p := dc.gs.proj
	return homogeneousPoint{p[0]*x + p[1]*y + p[2], p[3]*x + p[4]*y + p[5], p[6]*x + p[7]*y + p[8]}
}

// device applies the perspective divide. On or behind the camera near-plane
// (W ≤ ε, incl. W ≤ 0) the divide is invalid — W < 0 mirrors geometry to the
// front, W ≈ 0 explodes to unbounded coordinates — so it returns the finite
// homogeneous numerators (never Inf/NaN). Any path containing such a vertex
// is flagged via projBehindCamera and near-plane-clipped or dropped before
// raster, so these values are not drawn directly.
func (h homogeneousPoint) device() (float64, float64) {
	if h.w > projNearEpsilon {
		return h.x / h.w, h.y / h.w
	}
	return h.x, h.y
}

// projNearEpsilon is the camera near-plane threshold in homogeneous W. A
// point with W ≤ projNearEpsilon is on/behind the near-plane (see
// projBehindCamera, nearPlaneClipPath, drawImageHomography). The value is
// Skia's SkPathPriv::kW0PlaneDistance (src/core/SkPathPriv.h:75 @
// 0b0ab56b7a4026174c53049b8e67ddf84d960bc4), the W plane its
// PerspectiveClip clips paths against; it also bounds the projected
// coordinates of near-plane cut points to 16384× their homogeneous
// numerators.
const projNearEpsilon = 1.0 / (1 << 14)

// notePathPoint flags the in-progress path if the projected point h lies on
// or behind the camera near-plane. Never fires in affine mode (W = 1).
func (dc *DrawContextImpl) notePathPoint(h homogeneousPoint) {
	if h.w <= projNearEpsilon {
		dc.projBehindCamera = true
	}
}

// TransformPoint applies the current matrix to a point (exported, satisfies DrawContext interface).
func (dc *DrawContextImpl) TransformPoint(x, y float64) (float64, float64) {
	return dc.transformPoint(x, y)
}

// affineTo3 expands a 2D affine Matrix into a row-major 3×3 homography.
// Matrix maps (x,y) → (XX*x+XY*y+X0, YX*x+YY*y+Y0); the homogeneous row is
// [0 0 1].
func affineTo3(m Matrix) [9]float64 {
	return [9]float64{
		m.XX, m.XY, m.X0,
		m.YX, m.YY, m.Y0,
		0, 0, 1,
	}
}

// mul3 returns a*b for two row-major 3×3 matrices.
func mul3(a, b [9]float64) [9]float64 {
	return [9]float64{
		a[0]*b[0] + a[1]*b[3] + a[2]*b[6], a[0]*b[1] + a[1]*b[4] + a[2]*b[7], a[0]*b[2] + a[1]*b[5] + a[2]*b[8],
		a[3]*b[0] + a[4]*b[3] + a[5]*b[6], a[3]*b[1] + a[4]*b[4] + a[5]*b[7], a[3]*b[2] + a[4]*b[5] + a[5]*b[8],
		a[6]*b[0] + a[7]*b[3] + a[8]*b[6], a[6]*b[1] + a[7]*b[4] + a[8]*b[7], a[6]*b[2] + a[7]*b[5] + a[8]*b[8],
	}
}

// invert3 returns the inverse of a row-major 3×3 matrix, or false when it
// is singular.
func invert3(m [9]float64) ([9]float64, bool) {
	c00 := m[4]*m[8] - m[5]*m[7]
	c01 := m[5]*m[6] - m[3]*m[8]
	c02 := m[3]*m[7] - m[4]*m[6]
	det := m[0]*c00 + m[1]*c01 + m[2]*c02
	if det == 0 || math.IsNaN(det) || math.IsInf(det, 0) {
		return [9]float64{}, false
	}
	d := 1 / det
	return [9]float64{
		c00 * d, (m[2]*m[7] - m[1]*m[8]) * d, (m[1]*m[5] - m[2]*m[4]) * d,
		c01 * d, (m[0]*m[8] - m[2]*m[6]) * d, (m[2]*m[3] - m[0]*m[5]) * d,
		c02 * d, (m[1]*m[6] - m[0]*m[7]) * d, (m[0]*m[4] - m[1]*m[3]) * d,
	}, true
}

// --- Path building ---

func (dc *DrawContextImpl) MoveTo(x, y float64) {
	h := dc.projectHomogeneous(x, y)
	dc.notePathPoint(h)
	tx, ty := h.device()
	dc.path = append(dc.path, pathSeg{op: pathMoveTo, args: [6]float64{tx, ty}, hom: h})
	dc.startX, dc.startY = tx, ty
	dc.currentX, dc.currentY = tx, ty
	dc.hasCurrent = true
}

func (dc *DrawContextImpl) LineTo(x, y float64) {
	if !dc.hasCurrent {
		dc.MoveTo(x, y)
		return
	}
	h := dc.projectHomogeneous(x, y)
	dc.notePathPoint(h)
	tx, ty := h.device()
	dc.path = append(dc.path, pathSeg{op: pathLineTo, args: [6]float64{tx, ty}, hom: h})
	dc.currentX, dc.currentY = tx, ty
}

func (dc *DrawContextImpl) QuadraticTo(x1, y1, x2, y2 float64) {
	if !dc.hasCurrent {
		dc.MoveTo(x1, y1)
	}
	h1, h2 := dc.projectHomogeneous(x1, y1), dc.projectHomogeneous(x2, y2)
	dc.notePathPoint(h1)
	dc.notePathPoint(h2)
	tx1, ty1 := h1.device()
	tx2, ty2 := h2.device()
	dc.path = append(dc.path, pathSeg{op: pathQuadTo, args: [6]float64{tx1, ty1, tx2, ty2}})
	dc.currentX, dc.currentY = tx2, ty2
}

func (dc *DrawContextImpl) CubicTo(x1, y1, x2, y2, x3, y3 float64) {
	if !dc.hasCurrent {
		dc.MoveTo(x1, y1)
	}
	h1, h2, h3 := dc.projectHomogeneous(x1, y1), dc.projectHomogeneous(x2, y2), dc.projectHomogeneous(x3, y3)
	dc.notePathPoint(h1)
	dc.notePathPoint(h2)
	dc.notePathPoint(h3)
	tx1, ty1 := h1.device()
	tx2, ty2 := h2.device()
	tx3, ty3 := h3.device()
	dc.path = append(dc.path, pathSeg{op: pathCubicTo, args: [6]float64{tx1, ty1, tx2, ty2, tx3, ty3}})
	dc.currentX, dc.currentY = tx3, ty3
}

func (dc *DrawContextImpl) ClosePath() {
	if dc.hasCurrent {
		dc.path = append(dc.path, pathSeg{op: pathClose})
		dc.currentX, dc.currentY = dc.startX, dc.startY
	}
}

func (dc *DrawContextImpl) ClearPath() {
	dc.path = dc.path[:0]
	dc.hasCurrent = false
	dc.projBehindCamera = false
}

// nearPlaneClipPath returns the current path clipped, in homogeneous space,
// against the camera near-plane W = projNearEpsilon, then projected — the
// part of each closed subpath that is in front of the camera. A straight
// edge stays straight under a homography, so clipping the homogeneous
// polygon (Sutherland–Hodgman) is exact. Mirrors Skia's
// SkPathPriv::PerspectiveClip (src/core/SkPath.cpp:909 @
// 0b0ab56b7a4026174c53049b8e67ddf84d960bc4), which clips the source path
// against the W plane before a perspective transform.
//
// Points cut at the near-plane project up to 1/projNearEpsilon times
// further out than their numerators, so the projected polygon is then also
// clipped to a guard band around the canvas: the fill inside the canvas is
// unchanged, and the rasterizer is not fed edges spanning millions of rows.
//
// An empty result means the primitive must be dropped: it has curve
// segments (not clipped here) or nothing remains in front of the camera.
func (dc *DrawContextImpl) nearPlaneClipPath() (clipped []pathSeg) {
	guard := dc.im.Bounds().Inset(-2)
	gx0, gy0 := float64(guard.Min.X), float64(guard.Min.Y)
	gx1, gy1 := float64(guard.Max.X), float64(guard.Max.Y)
	var poly []homogeneousPoint
	var start homogeneousPoint
	flush := func() {
		res := clipPolygonHalfPlane(poly, func(p homogeneousPoint) float64 { return p.w - projNearEpsilon })
		poly = poly[:0]
		for i := range res {
			res[i] = homogeneousPoint{res[i].x / res[i].w, res[i].y / res[i].w, 1}
		}
		res = clipPolygonHalfPlane(res, func(p homogeneousPoint) float64 { return p.x - gx0 })
		res = clipPolygonHalfPlane(res, func(p homogeneousPoint) float64 { return gx1 - p.x })
		res = clipPolygonHalfPlane(res, func(p homogeneousPoint) float64 { return p.y - gy0 })
		res = clipPolygonHalfPlane(res, func(p homogeneousPoint) float64 { return gy1 - p.y })
		if len(res) < 3 {
			return
		}
		for i, v := range res {
			op := pathLineTo
			if i == 0 {
				op = pathMoveTo
			}
			clipped = append(clipped, pathSeg{op: op, args: [6]float64{v.x, v.y}, hom: v})
		}
		clipped = append(clipped, pathSeg{op: pathClose})
	}
	for _, seg := range dc.path {
		switch seg.op {
		case pathMoveTo, pathLineTo:
			v := seg.hom
			if seg.op == pathMoveTo {
				flush()
				start = v
			}
			poly = append(poly, v)
		case pathClose:
			flush()
			// A segment after ClosePath continues from the subpath start.
			poly = append(poly, start)
		default:
			return nil
		}
	}
	flush()
	return clipped
}

// homogeneousPoint is a 2D point in homogeneous coordinates (x, y, w).
type homogeneousPoint struct{ x, y, w float64 }

// clipPolygonHalfPlane clips the closed polygon poly to the half-plane
// dist(p) ≥ 0 (one Sutherland–Hodgman stage). dist must be affine in the
// point's coordinates, so cut points interpolate linearly along each edge.
func clipPolygonHalfPlane(poly []homogeneousPoint, dist func(homogeneousPoint) float64) []homogeneousPoint {
	res := make([]homogeneousPoint, 0, len(poly)+2)
	for i, p := range poly {
		q := poly[(i+1)%len(poly)]
		dp, dq := dist(p), dist(q)
		if dp >= 0 {
			res = append(res, p)
		}
		if (dp >= 0) != (dq >= 0) {
			t := dp / (dp - dq)
			res = append(res, homogeneousPoint{p.x + t*(q.x-p.x), p.y + t*(q.y-p.y), p.w + t*(q.w-p.w)})
		}
	}
	return res
}

// --- Shape primitives ---

func (dc *DrawContextImpl) DrawRectangle(x, y, w, h float64) {
	dc.MoveTo(x, y)
	dc.LineTo(x+w, y)
	dc.LineTo(x+w, y+h)
	dc.LineTo(x, y+h)
	dc.ClosePath()
}

func (dc *DrawContextImpl) DrawRoundedRectangle(x, y, w, h, r float64) {
	dc.MoveTo(x+r, y)
	dc.LineTo(x+w-r, y)
	dc.drawArc(x+w-r, y+r, r, -math.Pi/2, 0, false)
	dc.LineTo(x+w, y+h-r)
	dc.drawArc(x+w-r, y+h-r, r, 0, math.Pi/2, false)
	dc.LineTo(x+r, y+h)
	dc.drawArc(x+r, y+h-r, r, math.Pi/2, math.Pi, false)
	dc.LineTo(x, y+r)
	dc.drawArc(x+r, y+r, r, math.Pi, 3*math.Pi/2, false)
	dc.ClosePath()
}

// drawArc appends the arc from angle a1 to a2. Its first point starts a
// new subpath when newSubpath (or when there is no current point), and
// otherwise joins the current point with a line.
func (dc *DrawContextImpl) drawArc(cx, cy, r, a1, a2 float64, newSubpath bool) {
	const n = 16
	for i := 0; i < n; i++ {
		t1 := float64(i) / float64(n)
		t2 := float64(i+1) / float64(n)
		aa1 := a1 + (a2-a1)*t1
		aa2 := a1 + (a2-a1)*t2
		x0 := cx + r*math.Cos(aa1)
		y0 := cy + r*math.Sin(aa1)
		xMid := cx + r*math.Cos((aa1+aa2)/2)
		yMid := cy + r*math.Sin((aa1+aa2)/2)
		x2 := cx + r*math.Cos(aa2)
		y2 := cy + r*math.Sin(aa2)
		qcx := 2*xMid - x0/2 - x2/2
		qcy := 2*yMid - y0/2 - y2/2
		if i == 0 {
			if dc.hasCurrent && !newSubpath {
				dc.LineTo(x0, y0)
			} else {
				dc.MoveTo(x0, y0)
			}
		}
		dc.QuadraticTo(qcx, qcy, x2, y2)
	}
}

// DrawCircle adds a circle as its own subpath, as SkPath::addCircle starts
// a new contour (skia d19e557a): it does not join the current point.
func (dc *DrawContextImpl) DrawCircle(x, y, r float64) {
	dc.drawArc(x, y, r, 0, 2*math.Pi, true)
	dc.ClosePath()
}

func (dc *DrawContextImpl) DrawLine(x1, y1, x2, y2 float64) {
	dc.MoveTo(x1, y1)
	dc.LineTo(x2, y2)
}

// --- Path rendering ---

// pathBounds computes the axis-aligned bounding box of the current path,
// clamped to the canvas. Returns the integer pixel rect with 1px padding.
func (dc *DrawContextImpl) pathBounds() image.Rectangle {
	minX, minY := math.MaxFloat64, math.MaxFloat64
	maxX, maxY := -math.MaxFloat64, -math.MaxFloat64
	expand := func(x, y float64) {
		if x < minX {
			minX = x
		}
		if x > maxX {
			maxX = x
		}
		if y < minY {
			minY = y
		}
		if y > maxY {
			maxY = y
		}
	}
	for _, seg := range dc.path {
		switch seg.op {
		case pathMoveTo, pathLineTo:
			expand(seg.args[0], seg.args[1])
		case pathQuadTo:
			expand(seg.args[0], seg.args[1])
			expand(seg.args[2], seg.args[3])
		case pathCubicTo:
			expand(seg.args[0], seg.args[1])
			expand(seg.args[2], seg.args[3])
			expand(seg.args[4], seg.args[5])
		}
	}
	// 1px padding for anti-aliasing, clamped to canvas.
	x0 := int(math.Floor(minX)) - 1
	y0 := int(math.Floor(minY)) - 1
	x1 := int(math.Ceil(maxX)) + 1
	y1 := int(math.Ceil(maxY)) + 1
	cb := dc.im.Bounds()
	if x0 < cb.Min.X {
		x0 = cb.Min.X
	}
	if y0 < cb.Min.Y {
		y0 = cb.Min.Y
	}
	if x1 > cb.Max.X {
		x1 = cb.Max.X
	}
	if y1 > cb.Max.Y {
		y1 = cb.Max.Y
	}
	return image.Rect(x0, y0, x1, y1)
}

// fillWithPattern rasterizes the current path as a fill onto dc.im using the given pattern.
func (dc *DrawContextImpl) fillWithPattern(pat Pattern) {
	if len(dc.path) == 0 {
		return
	}
	if dc.projBehindCamera {
		// A vertex of this path is on/behind the camera near-plane: fill
		// only the part in front of it. The caller's path (FillPreserve)
		// is restored afterwards.
		clipped := dc.nearPlaneClipPath()
		if len(clipped) == 0 {
			return
		}
		saved := dc.path
		dc.path = clipped
		defer func() { dc.path = saved }()
	}

	// Compute path bounding box so we only rasterize/composite the affected region.
	bbox := dc.pathBounds()
	bw, bh := bbox.Dx(), bbox.Dy()
	if bw <= 0 || bh <= 0 {
		return
	}
	// Clamp rasterizer size to the effective drawing area — the
	// intersection of the canvas bounds with the active clip rect.
	// This prevents huge rasterizer allocations when a clip restricts
	// the visible area to a small portion of the canvas.
	cb := dc.im.Bounds()
	if dc.gs.hasClipRect {
		cb = cb.Intersect(dc.gs.clipRect)
	}
	// Further intersect with the path bounding box itself.
	bbox = bbox.Intersect(cb)
	bw = bbox.Dx()
	bh = bbox.Dy()
	if bw <= 0 || bh <= 0 {
		return
	}
	alpha := dc.pathCoverage(bbox, dc.gs.antiAlias)

	// Composite only within the bounding box.
	for py := 0; py < bh; py++ {
		for px := 0; px < bw; px++ {
			coverage := alpha.Pix[py*alpha.Stride+px]
			canvasX, canvasY := px+bbox.Min.X, py+bbox.Min.Y
			if coverage != 0 {
				coverage = mulCoverage(coverage, dc.clipCoverageAt(canvasX, canvasY))
			}
			if coverage == 0 {
				continue
			}
			sr, sg, sb, sa := pat.ColorAt(canvasX, canvasY).RGBA()
			dc.blendOver(canvasX, canvasY, sr, sg, sb, sa, coverage)
		}
	}
}

func (dc *DrawContextImpl) Fill() {
	dc.fillWithPattern(dc.gs.fillPattern)
	dc.ClearPath()
}

func (dc *DrawContextImpl) FillPreserve() {
	dc.fillWithPattern(dc.gs.fillPattern)
}

// --- Stroke ---

// strokeExpand expands the stored path into a filled polygon representing the stroke.
// It discretizes curves to line segments, then expands each segment into a rectangle.
func (dc *DrawContextImpl) strokeExpand() []pathSeg {
	// Flatten path to line segments and build nextLine in one pass.
	// nextLine[i] is the index of the line that follows line i within the
	// same subpath, or -1 if line i is the last in an open subpath. For a
	// closed subpath, the last line wraps to the subpath's first line —
	// this is the wraparound join.
	var lines [][2][2]float64 // each: [start, end]
	var nextLine []int        // parallel to lines

	var curX, curY float64
	var subStartX, subStartY float64
	subStartLine := 0
	subAlreadyClosed := false // prevents double-finalization at end-of-loop
	hasPos := false

	appendLine := func(ax, ay, bx, by float64) {
		lines = append(lines, [2][2]float64{{ax, ay}, {bx, by}})
		nextLine = append(nextLine, len(lines)) // tentative: i+1; fixed up at subpath end
	}

	finalizeSubpath := func(closed bool) {
		if subAlreadyClosed || len(lines) == subStartLine {
			return
		}
		if closed {
			nextLine[len(lines)-1] = subStartLine
		} else {
			nextLine[len(lines)-1] = -1
		}
		subAlreadyClosed = true
	}

	flattenCubic := func(x0, y0, x1, y1, x2, y2, x3, y3 float64) {
		const steps = 32
		px, py := x0, y0
		for i := 1; i <= steps; i++ {
			t := float64(i) / float64(steps)
			mt := 1 - t
			nx := mt*mt*mt*x0 + 3*mt*mt*t*x1 + 3*mt*t*t*x2 + t*t*t*x3
			ny := mt*mt*mt*y0 + 3*mt*mt*t*y1 + 3*mt*t*t*y2 + t*t*t*y3
			appendLine(px, py, nx, ny)
			px, py = nx, ny
		}
	}

	flattenQuad := func(x0, y0, x1, y1, x2, y2 float64) {
		const steps = 16
		px, py := x0, y0
		for i := 1; i <= steps; i++ {
			t := float64(i) / float64(steps)
			mt := 1 - t
			nx := mt*mt*x0 + 2*mt*t*x1 + t*t*x2
			ny := mt*mt*y0 + 2*mt*t*y1 + t*t*y2
			appendLine(px, py, nx, ny)
			px, py = nx, ny
		}
	}

	for _, seg := range dc.path {
		switch seg.op {
		case pathMoveTo:
			finalizeSubpath(false) // finalize previous subpath as open
			curX, curY = seg.args[0], seg.args[1]
			subStartX, subStartY = curX, curY
			subStartLine = len(lines)
			subAlreadyClosed = false
			hasPos = true
		case pathLineTo:
			if hasPos {
				appendLine(curX, curY, seg.args[0], seg.args[1])
			}
			curX, curY = seg.args[0], seg.args[1]
		case pathQuadTo:
			if hasPos {
				flattenQuad(curX, curY, seg.args[0], seg.args[1], seg.args[2], seg.args[3])
			}
			curX, curY = seg.args[2], seg.args[3]
		case pathCubicTo:
			if hasPos {
				flattenCubic(curX, curY,
					seg.args[0], seg.args[1],
					seg.args[2], seg.args[3],
					seg.args[4], seg.args[5])
			}
			curX, curY = seg.args[4], seg.args[5]
		case pathClose:
			if hasPos {
				appendLine(curX, curY, subStartX, subStartY)
				finalizeSubpath(true)
			}
			curX, curY = subStartX, subStartY
			// Any line-producing op after Close (no intervening MoveTo)
			// starts an implicit subpath at the close point. Without
			// this reset, subAlreadyClosed=true would leave the new
			// subpath's nextLine entry at its tentative value (= len(lines)),
			// which then OOBs when emitJoin dereferences it.
			subStartX, subStartY = curX, curY
			subStartLine = len(lines)
			subAlreadyClosed = false
		}
	}
	finalizeSubpath(false) // finalize trailing subpath if it didn't end with Close

	if validDashIntervals(dc.gs.dashes, dc.gs.dashPhase) {
		lines, nextLine = dashLines(lines, nextLine, dc.gs.dashes, dc.gs.dashPhase)
	}
	if len(lines) == 0 {
		return nil
	}

	// prevLine[i] is the index of the line that precedes line i within
	// the same subpath, or -1 if line i is the first in a subpath. Used
	// (along with nextLine) to detect subpath endpoints for cap emission:
	// open-subpath endpoints get caps; closed-subpath lines never do
	// (their nextLine/prevLine always reference another line via wrap).
	prevLine := make([]int, len(lines))
	for i := range prevLine {
		prevLine[i] = -1
	}
	for i, n := range nextLine {
		if n >= 0 && n < len(lines) {
			prevLine[n] = i
		}
	}

	hw := dc.gs.lineWidth / 2
	var out []pathSeg

	// Every piece of the outline winds the same way as the segment quads
	// (positive signed area in image coordinates), so the non-zero fill
	// unions them; a piece wound the other way would cancel the quads it
	// overlaps. Skia strokes into one outer and one inner contour
	// (SkPathStroker, src/core/SkStroke.cpp @ skia
	// d19e557ac3175dc4f9e52d86dd1476c4dfe06a3e), which has no such overlaps.
	addTri := func(a, b, c [2]float64) {
		if (b[0]-a[0])*(c[1]-a[1])-(b[1]-a[1])*(c[0]-a[0]) < 0 {
			b, c = c, b
		}
		out = append(out,
			pathSeg{op: pathMoveTo, args: [6]float64{a[0], a[1]}},
			pathSeg{op: pathLineTo, args: [6]float64{b[0], b[1]}},
			pathSeg{op: pathLineTo, args: [6]float64{c[0], c[1]}},
			pathSeg{op: pathClose},
		)
	}

	addQuad := func(p0, p1, p2, p3 [2]float64) {
		out = append(out,
			pathSeg{op: pathMoveTo, args: [6]float64{p0[0], p0[1]}},
			pathSeg{op: pathLineTo, args: [6]float64{p1[0], p1[1]}},
			pathSeg{op: pathLineTo, args: [6]float64{p2[0], p2[1]}},
			pathSeg{op: pathLineTo, args: [6]float64{p3[0], p3[1]}},
			pathSeg{op: pathClose},
		)
	}

	addCap := func(cx, cy, dx, dy float64, start bool) {
		// dx,dy is the segment direction (not normalized yet).
		len_ := math.Hypot(dx, dy)
		if len_ < 1e-10 {
			return
		}
		// Perpendicular unit vector.
		px := -dy / len_
		py := dx / len_

		switch dc.gs.lineCap {
		case LineCapButt:
			// no cap geometry needed — ends of rectangle already cover it
		case LineCapSquare:
			// Extend by hw in the segment direction.
			var ux, uy float64
			if start {
				ux, uy = -dx/len_*hw, -dy/len_*hw
			} else {
				ux, uy = dx/len_*hw, dy/len_*hw
			}
			p0 := [2]float64{cx + px*hw + ux, cy + py*hw + uy}
			p1 := [2]float64{cx - px*hw + ux, cy - py*hw + uy}
			p2 := [2]float64{cx - px*hw, cy - py*hw}
			p3 := [2]float64{cx + px*hw, cy + py*hw}
			addQuad(p0, p1, p2, p3)
		case LineCapRound:
			// Approximate semicircle with 16 triangles.
			const steps = 16
			var baseAngle float64
			if start {
				baseAngle = math.Atan2(dy, dx) + math.Pi
			} else {
				baseAngle = math.Atan2(dy, dx)
			}
			for i := 0; i < steps; i++ {
				a1 := baseAngle + math.Pi*float64(i)/float64(steps)
				a2 := baseAngle + math.Pi*float64(i+1)/float64(steps)
				out = append(out,
					pathSeg{op: pathMoveTo, args: [6]float64{cx, cy}},
					pathSeg{op: pathLineTo, args: [6]float64{cx + hw*math.Cos(a1), cy + hw*math.Sin(a1)}},
					pathSeg{op: pathLineTo, args: [6]float64{cx + hw*math.Cos(a2), cy + hw*math.Sin(a2)}},
					pathSeg{op: pathClose},
				)
			}
		}
	}

	// emitJoin fills the outer corner between lines[i] (incoming) and
	// lines[next] (outgoing), on whichever side the path turns away from,
	// as Skia's joiners choose it by is_clockwise(before, after)
	// (src/core/SkStrokerPriv.cpp:50-56, RoundJoiner :103-139, MiterJoiner
	// :141-240 @ skia d19e557ac3175dc4f9e52d86dd1476c4dfe06a3e). Bevel emits
	// no patch — the existing per-segment quad ends already meet at a
	// chord-like seam.
	emitJoin := func(i, next int) {
		dx := lines[i][1][0] - lines[i][0][0]
		dy := lines[i][1][1] - lines[i][0][1]
		dlen := math.Hypot(dx, dy)
		nx := lines[next][1][0] - lines[next][0][0]
		ny := lines[next][1][1] - lines[next][0][1]
		nlen := math.Hypot(nx, ny)
		if dlen < 1e-10 || nlen < 1e-10 {
			return
		}
		P := [2]float64{lines[i][1][0], lines[i][1][1]}
		// Unit perpendiculars using the +perp convention from the quad
		// (rotates segment direction 90° math-CCW; image-CW since y is
		// down), flipped to the outer side: -perp when the cross product
		// is positive (a right turn in image coordinates).
		sign := 1.0
		if dx*ny > dy*nx {
			sign = -1
		}
		n1x, n1y := -sign*dy/dlen, sign*dx/dlen
		n2x, n2y := -sign*ny/nlen, sign*nx/nlen

		switch dc.gs.lineJoin {
		case LineJoinRound:
			// The arc from the incoming to the outgoing outer normal,
			// normalized to the shorter sweep so the ±π branch cut of
			// Atan2 doesn't turn a tiny corner into a ~360° fan.
			a1 := math.Atan2(n1y, n1x)
			delta := math.Atan2(n2y, n2x) - a1
			if delta > math.Pi {
				delta -= 2 * math.Pi
			} else if delta < -math.Pi {
				delta += 2 * math.Pi
			}
			const steps = 8
			for j := 0; j < steps; j++ {
				aa1 := a1 + delta*float64(j)/float64(steps)
				aa2 := a1 + delta*float64(j+1)/float64(steps)
				addTri(
					P,
					[2]float64{P[0] + hw*math.Cos(aa1), P[1] + hw*math.Sin(aa1)},
					[2]float64{P[0] + hw*math.Cos(aa2), P[1] + hw*math.Sin(aa2)},
				)
			}
		case LineJoinMiter:
			dotN := n1x*n2x + n1y*n2y
			if dotN > 1 {
				dotN = 1
			} else if dotN < -1 {
				dotN = -1
			}
			sinHalf := math.Sqrt((1 + dotN) / 2)
			A1 := [2]float64{P[0] + n1x*hw, P[1] + n1y*hw}
			A2 := [2]float64{P[0] + n2x*hw, P[1] + n2y*hw}
			// Fallback per SVG/CSS: degrade to bevel when miter length
			// (= hw / sinHalf) exceeds miterLimit · hw.
			if sinHalf*dc.gs.miterLimit < 1 || sinHalf < 1e-6 {
				addTri(A1, P, A2)
				return
			}
			// Miter point M = P + (n1+n2)·hw / (2·sinHalf²). Derivation:
			// bisector unit = (n1+n2)/||n1+n2||, ||n1+n2|| = 2·sinHalf,
			// miter length from pivot = hw / sinHalf.
			mScale := hw / (2 * sinHalf * sinHalf)
			M := [2]float64{P[0] + (n1x+n2x)*mScale, P[1] + (n1y+n2y)*mScale}
			// Kite {A1, P, A2, M} as two triangles sharing the pivot.
			addTri(P, A1, M)
			addTri(P, M, A2)
		}
	}

	for i, line := range lines {
		x0, y0 := line[0][0], line[0][1]
		x1, y1 := line[1][0], line[1][1]
		dx, dy := x1-x0, y1-y0
		length := math.Hypot(dx, dy)
		if length < 1e-10 {
			// A zero-length contour is capped as a dot, oriented along
			// the x axis (SkStroke draws a degenerate line's caps when
			// the cap is not butt; this is how a zero-length dash becomes
			// a round or square dot).
			if prevLine[i] == -1 && nextLine[i] == -1 {
				addCap(x0, y0, 1, 0, true)
				addCap(x0, y0, 1, 0, false)
			}
			continue
		}
		// Perpendicular unit vector scaled to half-width.
		px := -dy / length * hw
		py := dx / length * hw

		p0 := [2]float64{x0 + px, y0 + py}
		p1 := [2]float64{x0 - px, y0 - py}
		p2 := [2]float64{x1 - px, y1 - py}
		p3 := [2]float64{x1 + px, y1 + py}
		addQuad(p0, p1, p2, p3)

		// Caps at open-subpath endpoints only. Closed subpaths never
		// trigger a cap because the wrap fills both nextLine and prevLine.
		if prevLine[i] == -1 {
			addCap(x0, y0, dx, dy, true)
		}
		if nextLine[i] == -1 {
			addCap(x1, y1, dx, dy, false)
		}

		if next := nextLine[i]; next >= 0 {
			emitJoin(i, next)
		}
	}

	return out
}

func (dc *DrawContextImpl) Stroke() {
	dc.strokeWithPattern(dc.gs.strokePattern)
	dc.ClearPath()
}

func (dc *DrawContextImpl) StrokePreserve() {
	dc.strokeWithPattern(dc.gs.strokePattern)
}

func (dc *DrawContextImpl) strokeWithPattern(pat Pattern) {
	if len(dc.path) == 0 {
		return
	}
	if dc.projBehindCamera {
		// A vertex is on/behind the near-plane. The stroke is expanded in
		// device space, so stroking the near-plane-clipped outline would
		// paint the cut edge; drop the primitive (see projBehindCamera).
		return
	}
	expanded := dc.strokeExpand()
	if len(expanded) == 0 {
		return
	}

	// Temporarily replace path with expanded stroke path and fill it.
	saved := dc.path
	savedHasCurrent := dc.hasCurrent
	dc.path = expanded
	dc.hasCurrent = false
	dc.fillWithPattern(pat)
	dc.path = saved
	dc.hasCurrent = savedHasCurrent
}

// --- Fast-path fill ---

// FillRectangle fills an axis-aligned rectangle by writing pixels directly,
// bypassing the rasterizer. Uses the current fill pattern.
// fillRectAsPath fills a rectangle through the general path rasterizer (four
// transformed corners), so it is correct under any current transform —
// including rotation, shear, and projective (perspective) transforms — unlike
// the two-corner axis-aligned fast path in FillRectangle. It saves and
// restores any path the caller was mid-building.
func (dc *DrawContextImpl) fillRectAsPath(x, y, w, h float64) {
	dc.withScratchPath(func() {
		dc.MoveTo(x, y)
		dc.LineTo(x+w, y)
		dc.LineTo(x+w, y+h)
		dc.LineTo(x, y+h)
		dc.ClosePath()
		dc.fillWithPattern(dc.gs.fillPattern)
	})
}

// withScratchPath runs draw on an empty path and then puts back the path the
// caller was building.
func (dc *DrawContextImpl) withScratchPath(draw func()) {
	savedPath, savedCur, savedBehind := dc.path, dc.hasCurrent, dc.projBehindCamera
	savedStartX, savedStartY, savedX, savedY := dc.startX, dc.startY, dc.currentX, dc.currentY
	dc.path, dc.hasCurrent, dc.projBehindCamera = nil, false, false
	draw()
	dc.path, dc.hasCurrent, dc.projBehindCamera = savedPath, savedCur, savedBehind
	dc.startX, dc.startY, dc.currentX, dc.currentY = savedStartX, savedStartY, savedX, savedY
}

func (dc *DrawContextImpl) FillRectangle(x, y, w, h float64) {
	// The two-corner fast path below fills the axis-aligned screen bbox
	// between the transformed corners — correct only when the current
	// transform maps axes to axes (pure translate/scale). Under rotation,
	// shear, or a projective transform the rectangle becomes a (possibly
	// non-affine) quad, so route through the general path rasterizer.
	if dc.gs.hasProj || dc.gs.matrix.XY != 0 || dc.gs.matrix.YX != 0 {
		dc.fillRectAsPath(x, y, w, h)
		return
	}
	tx0, ty0 := dc.transformPoint(x, y)
	tx1, ty1 := dc.transformPoint(x+w, y+h)
	if tx0 > tx1 {
		tx0, tx1 = tx1, tx0
	}
	if ty0 > ty1 {
		ty0, ty1 = ty1, ty0
	}
	// The whole-pixel rectangle the fill covers — Skia's non-AA
	// SkScan::FillRect rounds the edges half up, the same rule as a non-AA
	// rect clip. An anti-aliased rectangle with an edge off the pixel grid
	// has partially covered edge pixels: rasterize it with coverage.
	pr, whole := pixelClipRect([4]float64{tx0, ty0, tx1, ty1}, dc.gs.antiAlias)
	if !whole {
		dc.fillRectAsPath(x, y, w, h)
		return
	}
	x0, y0, x1, y1 := pr.Min.X, pr.Min.Y, pr.Max.X, pr.Max.Y

	bounds := dc.im.Bounds()
	if dc.gs.hasClipRect {
		bounds = bounds.Intersect(dc.gs.clipRect)
	}
	if x0 < bounds.Min.X {
		x0 = bounds.Min.X
	}
	if y0 < bounds.Min.Y {
		y0 = bounds.Min.Y
	}
	if x1 > bounds.Max.X {
		x1 = bounds.Max.X
	}
	if y1 > bounds.Max.Y {
		y1 = bounds.Max.Y
	}

	pat := dc.gs.fillPattern
	// The xdraw.Draw fast path fills a whole rectangle and cannot honour a
	// per-pixel clip mask; skip it when a non-rectangular clip is active.
	if sp, ok := pat.(*solidPattern); ok && dc.gs.clipMask == nil {
		// Solid color fast path.
		r, g, b, a := sp.c.RGBA()
		// Convert from 0xffff to 0xff pre-multiplied.
		rc := uint8(r >> 8)
		gc := uint8(g >> 8)
		bc := uint8(b >> 8)
		ac := uint8(a >> 8)
		src := color.RGBA{R: rc, G: gc, B: bc, A: ac}
		rect := image.Rect(x0, y0, x1, y1)
		xdraw.Draw(dc.im, rect, image.NewUniform(src), image.Point{}, xdraw.Over)
		return
	}

	for py := y0; py < y1; py++ {
		for px := x0; px < x1; px++ {
			cov := dc.clipCoverageAt(px, py)
			if cov == 0 {
				continue
			}
			cr, cg, cb, ca := pat.ColorAt(px-x0, py-y0).RGBA()
			dc.blendOver(px, py, cr, cg, cb, ca, cov)
		}
	}
}

// --- Text ---

// OpenFont loads a font via the internal TextLayout, which keeps its
// metrics for GetFontMetrics.
func (dc *DrawContextImpl) OpenFont(family string, variant, size int32) (FontMetrics, error) {
	return dc.tl.OpenFont(OpenFontRequest{
		Family:  family,
		Variant: variant,
		Size:    size,
	})
}

// OpenTemporaryFont forwards to the underlying TextLayout's temp-pool
// open; GetFontMetrics(fontID) works as after OpenFont. Callers must
// pair with CloseTemporaryFont once the render scope ends; see the
// [DrawContext.OpenTemporaryFont] doc comment for permanent-fontID
// no-op semantics.
func (dc *DrawContextImpl) OpenTemporaryFont(family string, variant, size int32) (FontMetrics, error) {
	return dc.tl.OpenTemporaryFont(OpenFontRequest{
		Family:  family,
		Variant: variant,
		Size:    size,
	})
}

// CloseTemporaryFont releases a temporary fontID previously returned by
// OpenTemporaryFont. Forwards to the TextLayout (and through to the
// provider), which may give the fontID to the next font opened.
func (dc *DrawContextImpl) CloseTemporaryFont(fontID int32) error {
	return dc.tl.CloseTemporaryFont(fontID)
}

// RegisterBuffer forwards a font buffer registration to the underlying
// TextLayout / GlyphProvider. Used for CSS @font-face fonts.
func (dc *DrawContextImpl) RegisterBuffer(family string, variant int32, data []byte) error {
	return dc.tl.RegisterBuffer(family, variant, data)
}

// DrawText shapes, rasterizes, and composites text at (x, y) baseline.
// A draw matrix that is more than a translation transforms the glyphs too
// (drawTextTransformed).
func (dc *DrawContextImpl) DrawText(text string, fontID int32, x, y float64) {
	if dc.drawTextTransformed(text, fontID, x, y, nil, blendDrawText) {
		return
	}
	dc.drawTextUntransformed(text, fontID, x, y, nil, blendDrawText)
}

// drawTextUntransformed draws text whose matrix only moves its origin, with
// the provider's glyph masks.
func (dc *DrawContextImpl) drawTextUntransformed(text string, fontID int32, x, y float64, features []FontFeature, blend glyphBlend) {
	tx, ty := dc.transformPoint(x, y)
	if !isPixelCoord(tx) || !isPixelCoord(ty) {
		return
	}

	originX, fracPenX := splitPenX(tx)

	run, err := dc.tl.LayoutText(ShapingParams{
		Text:      text,
		FontID:    fontID,
		Direction: LTR,
		Script:    ScriptLatin,
		StartPenX: fracPenX,
		Features:  features,
	})
	if err != nil || run == nil {
		return
	}

	for _, g := range run.Glyphs {
		dc.compositeGlyph(g, originX, int32(math.Round(ty)), blend)
	}
}

// splitPenX splits a device x into an integer-pixel origin and the fractional
// sub-pixel carry in fixed.Int26_6 units, 0 to 64: the carry is rounded, so it
// can be a whole pixel. This matches Blink's sub-pixel pen accumulation: each
// glyph's position is
//
//	floor(x) + floor((frac + penX + XOffset) / 64)
//
// which equals floor(x + (penX + XOffset) / 64) — pixel-perfect regardless of
// how the line's text is split across inline runs.
func splitPenX(x float64) (px, frac int32) {
	floor := math.Floor(x)
	return int32(floor), int32(math.Round((x - floor) * 64))
}

// compositeGlyph draws a placed glyph, moved by (dx, dy) pixels.
func (dc *DrawContextImpl) compositeGlyph(g PositionedGlyph, dx, dy int32, blend glyphBlend) {
	if g.color != nil {
		dc.compositeColorGlyph(g.color, int(dx)+int(g.X), int(dy)+int(g.Y))
		return
	}
	if len(g.Alpha) == 0 {
		return
	}
	dc.compositeGlyphMask(g.Alpha, int(g.Width), int(g.Height), int(dx)+int(g.X), int(dy)+int(g.Y), blend)
}

// isPixelCoord reports whether v can be the device coordinate of something
// drawn: finite, and near enough for integer pixel arithmetic on it not to
// overflow. Text whose origin is not draws nothing.
func isPixelCoord(v float64) bool { return math.Abs(v) < maxPixelCoord }

const maxPixelCoord = 1 << 30

// clampToInt converts v to an int within [lo, hi], bounded first because a
// float out of int's range does not convert.
func clampToInt(v float64, lo, hi int) int {
	return int(min(max(v, float64(lo)), float64(hi)))
}

// glyphBlend selects the arithmetic that composites a glyph mask. DrawText
// and DrawTextWithFeatures have always rounded differently, and each keeps
// its own pixels.
type glyphBlend uint8

const (
	// blendDrawText premultiplies the color by the coverage first.
	blendDrawText glyphBlend = iota
	// blendWithFeatures divides the blended sum once.
	blendWithFeatures
)

// compositeGlyphMask draws the w×h alpha mask with its top-left at
// (originX, originY) in the current color, source-over, within the clip.
func (dc *DrawContextImpl) compositeGlyphMask(alpha []byte, w, h, originX, originY int, blend glyphBlend) {
	// Decompose current color into RGBA components.
	fr, fg, fb, fa := dc.gs.color.RGBA()
	// Values are 0..0xffff; we want 0..255.
	fR := uint8(fr >> 8)
	fG := uint8(fg >> 8)
	fB := uint8(fb >> 8)
	fA := uint8(fa >> 8)

	// The part of the mask on the canvas and inside the clip rect.
	bounds := dc.im.Bounds()
	visible := image.Rect(originX, originY, originX+w, originY+h).Intersect(bounds)
	if dc.gs.hasClipRect {
		visible = visible.Intersect(dc.gs.clipRect)
	}

	for dstY := visible.Min.Y; dstY < visible.Max.Y; dstY++ {
		for dstX := visible.Min.X; dstX < visible.Max.X; dstX++ {
			mask := alpha[(dstY-originY)*w+dstX-originX]
			if mask == 0 {
				continue
			}

			// Apply the clip mask's coverage.
			if dc.gs.clipMask != nil {
				if mask = mulCoverage(mask, dc.clipCoverageAt(dstX, dstY)); mask == 0 {
					continue
				}
			}

			if blend == blendWithFeatures {
				off := (dstY-bounds.Min.Y)*dc.im.Stride + (dstX-bounds.Min.X)*4
				dR := dc.im.Pix[off+0]
				dG := dc.im.Pix[off+1]
				dB := dc.im.Pix[off+2]
				dA := dc.im.Pix[off+3]

				srcA := uint32(fA) * uint32(mask) / 255
				invA := 255 - srcA
				dc.im.Pix[off+0] = uint8((uint32(fR)*srcA + uint32(dR)*invA) / 255)
				dc.im.Pix[off+1] = uint8((uint32(fG)*srcA + uint32(dG)*invA) / 255)
				dc.im.Pix[off+2] = uint8((uint32(fB)*srcA + uint32(dB)*invA) / 255)
				dc.im.Pix[off+3] = uint8((srcA + uint32(dA)*invA/255))
				continue
			}

			// Blend: src = foreground color * (mask/255) * (fA/255)
			// Use Porter-Duff Over.
			coverage := uint32(mask) * uint32(fA) / 255
			if coverage == 0 {
				continue
			}
			sR := uint32(fR) * coverage / 255
			sG := uint32(fG) * coverage / 255
			sB := uint32(fB) * coverage / 255
			sA := coverage

			dst := dc.im.RGBAAt(dstX, dstY)
			inv := uint32(255) - sA
			dc.im.SetRGBA(dstX, dstY, color.RGBA{
				R: uint8(sR + uint32(dst.R)*inv/255),
				G: uint8(sG + uint32(dst.G)*inv/255),
				B: uint8(sB + uint32(dst.B)*inv/255),
				A: uint8(sA + uint32(dst.A)*inv/255),
			})
		}
	}
}

// DrawStringAnchored draws text anchored at (x, y) with anchor point
// (ax, ay). ax controls horizontal alignment: 0=left, 0.5=center, 1=right.
// ay controls vertical alignment: 0=top of ascent, 0.5=center, 1=bottom of descent.
func (dc *DrawContextImpl) DrawStringAnchored(text string, fontID int32, x, y, ax, ay float64) {
	w := dc.MeasureText(text, fontID)
	m := dc.GetFontMetrics(fontID)
	ascent := float64(m.Ascent) / 64.0
	descent := float64(m.Descent) / 64.0
	h := ascent + descent

	// Baseline position: when ay=0, baseline = y + ascent (top-aligned).
	// When ay=1, baseline = y - descent (bottom-aligned).
	bx := x - ax*w
	by := y + ascent - ay*h
	dc.DrawText(text, fontID, bx, by)
}

// MeasureText returns the advance width of text in pixels.
func (dc *DrawContextImpl) MeasureText(text string, fontID int32) float64 {
	adv, err := dc.tl.MeasureText(ShapingParams{
		Text:      text,
		FontID:    fontID,
		Direction: LTR,
		Script:    ScriptLatin,
	})
	if err != nil {
		return 0
	}
	return float64(adv) / 64.0
}

// DrawTextWithFeatures is like DrawText but applies OpenType features during shaping.
func (dc *DrawContextImpl) DrawTextWithFeatures(text string, fontID int32, x, y float64, features []FontFeature) {
	if len(features) == 0 {
		dc.DrawText(text, fontID, x, y)
		return
	}
	if dc.drawTextTransformed(text, fontID, x, y, features, blendWithFeatures) {
		return
	}
	dc.drawTextUntransformed(text, fontID, x, y, features, blendWithFeatures)
}

// DrawGlyphs implements [DrawContext].
func (dc *DrawContextImpl) DrawGlyphs(fontID int32, glyphs []uint32, positions []Point) {
	of := dc.tl.openedFont(fontID)
	if of == nil {
		return
	}
	glyphs = glyphs[:min(len(glyphs), len(positions))]
	m, affine := dc.textMatrix()
	if !affine || !m.isTranslation() {
		dc.drawGlyphsTransformed(of, m, affine, placedGlyphs{glyphs, positions}, blendDrawText)
		return
	}
	for i, gid := range glyphs {
		dx, dy := dc.transformPoint(positions[i].X, positions[i].Y)
		if !isPixelCoord(dx) || !isPixelCoord(dy) {
			continue
		}
		px, frac := splitPenX(dx)
		g, err := dc.tl.placeGlyph(fontID, gid, frac>>6, 0)
		if err != nil {
			continue
		}
		dc.compositeGlyph(g, px, int32(math.Round(dy)), blendDrawText)
	}
}

// MeasureTextWithFeatures is like MeasureText but applies OpenType features during shaping.
func (dc *DrawContextImpl) MeasureTextWithFeatures(text string, fontID int32, features []FontFeature) float64 {
	if len(features) == 0 {
		return dc.MeasureText(text, fontID)
	}
	adv, err := dc.tl.MeasureText(ShapingParams{
		Text:     text,
		FontID:   fontID,
		Direction: LTR,
		Script:   ScriptLatin,
		Features: features,
	})
	if err != nil {
		return 0
	}
	return float64(adv) / 64.0
}

// GetFontMetrics returns the metrics of the font the TextLayout holds at
// fontID: the layout is the one place that follows a fontID from one font
// to the next (HarfBuzzTextLayout.registerOpenedFont), and contexts that
// share it (NewChildContext) see the same font.
func (dc *DrawContextImpl) GetFontMetrics(fontID int32) FontMetrics {
	return dc.tl.CachedFontMetrics(fontID)
}

// TextLayout returns the underlying TextLayout for direct access to
// shaping and measurement.
func (dc *DrawContextImpl) TextLayout() TextLayout {
	return dc.tl
}

// --- Compositing groups ---

// PushGroup saves the current image buffer and starts drawing onto a new
// transparent offscreen buffer of the same size.
func (dc *DrawContextImpl) PushGroup() {
	dc.groupStack = append(dc.groupStack, groupEntry{im: dc.im})
	dc.im = image.NewRGBA(image.Rect(0, 0, dc.width, dc.height))
}

// PopGroup composites the offscreen group buffer onto the parent surface
// at full opacity.
func (dc *DrawContextImpl) PopGroup() {
	dc.PopGroupWithAlpha(1.0)
}

// PopGroupWithAlpha composites the offscreen group buffer onto the parent
// surface with the given opacity.
func (dc *DrawContextImpl) PopGroupWithAlpha(opacity float64) {
	n := len(dc.groupStack)
	if n == 0 {
		return
	}
	entry := dc.groupStack[n-1]
	dc.groupStack = dc.groupStack[:n-1]

	group := dc.im

	if opacity < 1.0 {
		bounds := group.Bounds()
		for py := bounds.Min.Y; py < bounds.Max.Y; py++ {
			rowStart := group.PixOffset(bounds.Min.X, py)
			rowEnd := rowStart + (bounds.Max.X-bounds.Min.X)*4
			for i := rowStart; i < rowEnd; i += 4 {
				if group.Pix[i+3] > 0 {
					group.Pix[i] = uint8(float64(group.Pix[i]) * opacity)
					group.Pix[i+1] = uint8(float64(group.Pix[i+1]) * opacity)
					group.Pix[i+2] = uint8(float64(group.Pix[i+2]) * opacity)
					group.Pix[i+3] = uint8(float64(group.Pix[i+3]) * opacity)
				}
			}
		}
	}

	// Restore parent buffer and composite group onto it.
	dc.im = entry.im
	xdraw.Draw(dc.im, dc.im.Bounds(), group, image.Point{}, xdraw.Over)
}

// --- Image drawing ---

// DrawImage draws the image at integer coordinates (x, y).
func (dc *DrawContextImpl) DrawImage(im image.Image, x, y int) {
	dc.DrawImageAnchored(im, x, y, 0, 0)
}

// DrawImageAnchored draws the image, offsetting by -ax*w and -ay*h from (x,y).
// Uses BiLinear transform when the matrix has rotation/scale; plain draw.Draw otherwise.
// Every path honours the clip (clip rect and clip mask), as Skia clips each
// draw to the device clip.
// Under a projective transform — or, with anti-aliasing on, under any
// affine transform that puts the image's edges off the pixel grid — it uses the
// inverse-homography sampler (drawImageHomography), which weights the
// image's edge pixels by coverage as Skia's drawImageRect does with an
// anti-aliased paint.
func (dc *DrawContextImpl) DrawImageAnchored(im image.Image, x, y int, ax, ay float64) {
	s := im.Bounds().Size()
	ox := x - int(ax*float64(s.X))
	oy := y - int(ay*float64(s.Y))

	if dc.gs.hasProj {
		// gs.matrix is stale in projective mode (it diverged from the
		// active homography at promotion) and xdraw.BiLinear.Transform is
		// affine-only, so the affine paths below cannot be used.
		dc.drawImageHomography(im, mul3(dc.gs.proj, translate3(ox, oy)), 255)
		return
	}

	// Every draw is bounded by the device clip, as in Skia. ClipBounds is the
	// clip rect (the clip mask's bounding box when a mask is set) or the
	// canvas. A SubImage or scratch buffer at these bounds keeps canvas
	// coordinates, so the transforms below are unchanged.
	b := dc.ClipBounds().Intersect(dc.im.Bounds())

	fx, fy := float64(ox), float64(oy)
	m := dc.gs.matrix.Translate(fx, fy)

	if dc.gs.antiAlias && !imageEdgesOnPixelGrid(m, s) {
		dc.drawImageHomography(im, affineTo3(m), 255)
		return
	}

	// Check if matrix is identity-like (pure translation).
	isIdentityScale := m.isTranslation()

	if isIdentityScale {
		// Fast path: plain pixel copy.
		origMin := image.Pt(skRoundToInt(m.X0), skRoundToInt(m.Y0))
		dst := image.Rect(origMin.X, origMin.Y, origMin.X+s.X, origMin.Y+s.Y).Intersect(b)
		// Adjust source point to account for any clipping offset so that
		// the source-to-destination alignment is preserved after clipping.
		sp := image.Pt(
			im.Bounds().Min.X+(dst.Min.X-origMin.X),
			im.Bounds().Min.Y+(dst.Min.Y-origMin.Y),
		)
		if dc.gs.clipMask != nil {
			// Per-pixel masked Porter-Duff Over — the rectangular xdraw.Draw
			// cannot honour a non-rectangular clip.
			dc.blendImage(dst, im, sp, 255)
			return
		}
		xdraw.Draw(dc.im, dst, im, sp, xdraw.Over)
		return
	}

	s2d := f64.Aff3{m.XX, m.XY, m.X0, m.YX, m.YY, m.Y0}
	if dc.gs.clipMask != nil {
		// Transform into a scratch buffer, then composite through the clip
		// mask. xdraw.BiLinear.Transform cannot honour a per-pixel clip.
		scratch := image.NewRGBA(b)
		xdraw.BiLinear.Transform(scratch, s2d, im, im.Bounds(), xdraw.Over, nil)
		dc.blendImage(b, scratch, b.Min, 255)
		return
	}
	xdraw.BiLinear.Transform(dc.im.SubImage(b).(*image.RGBA), s2d, im, im.Bounds(), xdraw.Over, nil)
}

// blendImage composites im Over the canvas pixels dst at the given alpha and
// through the clip, its pixel sp at the corner of dst.
func (dc *DrawContextImpl) blendImage(dst image.Rectangle, im image.Image, sp image.Point, alpha uint8) {
	from := sp.Sub(dst.Min)
	at := func(x, y int) (r, g, b, a uint32) { return im.At(x, y).RGBA() }
	if im, ok := im.(*image.RGBA); ok {
		at = func(x, y int) (r, g, b, a uint32) { return im.RGBAAt(x, y).RGBA() }
	}
	for y := dst.Min.Y; y < dst.Max.Y; y++ {
		for x := dst.Min.X; x < dst.Max.X; x++ {
			if cov := mulCoverage(alpha, dc.clipCoverageAt(x, y)); cov != 0 {
				r, g, b, a := at(x+from.X, y+from.Y)
				dc.blendOver(x, y, r, g, b, a, cov)
			}
		}
	}
}

// blendOver composites the 16-bit premultiplied colour (r, g, b, a),
// scaled by coverage cov, Over canvas pixel (px, py) with 8-bit math.
func (dc *DrawContextImpl) blendOver(px, py int, r, g, b, a uint32, cov uint8) {
	r, g, b, a = scaleByCoverage(r, g, b, a, cov)
	if a == 0 {
		return
	}
	r8, g8, b8, a8 := r>>8, g>>8, b>>8, a>>8
	inv := uint32(255) - a8
	d := dc.im.RGBAAt(px, py)
	dc.im.SetRGBA(px, py, color.RGBA{
		R: uint8(r8 + uint32(d.R)*inv/255),
		G: uint8(g8 + uint32(d.G)*inv/255),
		B: uint8(b8 + uint32(d.B)*inv/255),
		A: uint8(a8 + uint32(d.A)*inv/255),
	})
}

// imageEdgesOnPixelGrid reports whether the affine m maps an image of size
// s onto an axis-aligned device rectangle with whole-pixel edges — where
// anti-aliased coverage equals xdraw's pixel-centre rule.
func imageEdgesOnPixelGrid(m Matrix, s image.Point) bool {
	if !m.isAxisAligned() {
		return false
	}
	x0, y0 := m.TransformPoint(0, 0)
	x1, y1 := m.TransformPoint(float64(s.X), float64(s.Y))
	return onPixelGrid(x0) && onPixelGrid(y0) && onPixelGrid(x1) && onPixelGrid(y1)
}

// translate3 is the 3×3 row-major translation by (x, y).
func translate3(x, y int) [9]float64 {
	return [9]float64{1, 0, float64(x), 0, 1, float64(y), 0, 0, 1}
}

// drawImageHomography draws im at the given alpha under the 3×3 homography h
// (image space to device space, row-major). Each device pixel centre in the
// clip is mapped back through the inverse homography to a source point, which
// is sampled bilinearly and composited Over — mirroring
// xdraw.BiLinear.Transform's affine sampler (pixel-centre convention, edge
// clamping, 16-bit Over blend) so an affine homography renders the same as the
// affine path.
//
// Edges: without anti-aliasing a pixel is drawn iff its centre maps inside
// the image (xdraw's rule). With anti-aliasing, and the image wholly in
// front of the camera, each pixel is weighted by the area of it the image's
// device quad covers, edge pixels sampling the clamped image — Skia's
// drawImageRect with an anti-aliased paint.
//
// Near-plane: a device pixel whose source point lies on or behind the camera
// (homogeneous W ≤ projNearEpsilon) is skipped — W < 0 points project
// mirrored. Like the near-plane clip of path primitives (nearPlaneClipPath),
// this keeps the W > 0 part of an image that straddles the near-plane,
// which is what Skia's perspective image draw produces
// (css-transforms/perspective-split-by-zero-w).
func (dc *DrawContextImpl) drawImageHomography(im image.Image, h [9]float64, alpha uint8) {
	sr := im.Bounds()
	if sr.Empty() {
		return
	}
	inv, ok := invert3(h)
	if !ok {
		return
	}

	// The clip rect is the clip path's bounding box, which may extend past
	// the canvas, so bound it by the canvas too.
	dr := dc.ClipBounds().Intersect(dc.im.Bounds())
	// When every corner is in front of the camera the image projects to a
	// convex quad, so its corners' bounding box bounds the affected pixels.
	// Otherwise the visible part is unbounded in device space and the whole
	// clip is scanned (the per-pixel W test does the culling).
	minX, minY := math.Inf(1), math.Inf(1)
	maxX, maxY := math.Inf(-1), math.Inf(-1)
	allFront := true
	var quad [4][2]float64
	for i, c := range [4]image.Point{sr.Min, {sr.Max.X, sr.Min.Y}, sr.Max, {sr.Min.X, sr.Max.Y}} {
		cx, cy := float64(c.X), float64(c.Y)
		w := h[6]*cx + h[7]*cy + h[8]
		if w <= projNearEpsilon {
			allFront = false
			break
		}
		X, Y := (h[0]*cx+h[1]*cy+h[2])/w, (h[3]*cx+h[4]*cy+h[5])/w
		quad[i] = [2]float64{X, Y}
		minX, maxX = math.Min(minX, X), math.Max(maxX, X)
		minY, maxY = math.Min(minY, Y), math.Max(maxY, Y)
	}
	if allFront {
		// A near-plane-adjacent corner (tiny W) has huge coordinates.
		dr = image.Rect(
			clampToInt(math.Floor(minX), dr.Min.X, dr.Max.X), clampToInt(math.Floor(minY), dr.Min.Y, dr.Max.Y),
			clampToInt(math.Ceil(maxX)+1, dr.Min.X, dr.Max.X), clampToInt(math.Ceil(maxY)+1, dr.Min.Y, dr.Max.Y),
		)
	}
	if dr.Empty() {
		return
	}
	// Anti-aliased edges: the device quad's area coverage of each pixel.
	var quadCov *image.Alpha
	if dc.gs.antiAlias && allFront {
		outline := make([]pathSeg, 0, 5)
		for i, q := range quad {
			op := pathLineTo
			if i == 0 {
				op = pathMoveTo
			}
			outline = append(outline, pathSeg{op: op, args: [6]float64{q[0], q[1]}})
		}
		outline = append(outline, pathSeg{op: pathClose})
		quadCov = edgeCoverage(flattenPath(outline, float32(dr.Min.X), float32(dr.Min.Y)), dr.Dx(), dr.Dy(), true)
	}

	for py := dr.Min.Y; py < dr.Max.Y; py++ {
		dy := float64(py) + 0.5
		for px := dr.Min.X; px < dr.Max.X; px++ {
			cov := mulCoverage(alpha, dc.clipCoverageAt(px, py))
			if quadCov != nil {
				cov = mulCoverage(cov, quadCov.Pix[(py-dr.Min.Y)*quadCov.Stride+px-dr.Min.X])
			}
			if cov == 0 {
				continue
			}
			dx := float64(px) + 0.5
			u := inv[0]*dx + inv[1]*dy + inv[2]
			v := inv[3]*dx + inv[4]*dy + inv[5]
			w := inv[6]*dx + inv[7]*dy + inv[8]
			// inv is the exact inverse of h, so the source point's forward
			// W is 1/w: skip it on or behind the near-plane (1/w ≤ ε).
			if w <= 0 || w*projNearEpsilon >= 1 {
				continue
			}
			rw := 1 / w
			sx, sy := u*rw, v*rw
			// Without coverage the pixel-centre rule decides the edge; with
			// it an edge pixel samples the clamped image.
			if quadCov == nil && !(image.Point{int(math.Floor(sx)), int(math.Floor(sy))}).In(sr) {
				continue
			}
			pr, pg, pb, pa := bilinearSample(im, sr, sx, sy)
			pr, pg, pb, pa = scaleByCoverage(pr, pg, pb, pa, cov)
			if pa == 0 {
				continue // Over with a transparent source leaves dst as is
			}
			pa1 := (0xffff - pa) * 0x101
			i := dc.im.PixOffset(px, py)
			d := dc.im.Pix[i : i+4 : i+4]
			d[0] = uint8((uint32(d[0])*pa1/0xffff + pr) >> 8)
			d[1] = uint8((uint32(d[1])*pa1/0xffff + pg) >> 8)
			d[2] = uint8((uint32(d[2])*pa1/0xffff + pb) >> 8)
			d[3] = uint8((uint32(d[3])*pa1/0xffff + pa) >> 8)
		}
	}
}

// bilinearSample returns the 16-bit premultiplied colour of src at the
// continuous source point (sx, sy), pixel centres at half-integers, with
// samples clamped to sr — the same filter as xdraw.BiLinear.
func bilinearSample(src image.Image, sr image.Rectangle, sx, sy float64) (r, g, b, a uint32) {
	sx0, sx1, xFrac0 := bilinearAxis(sx, sr.Min.X, sr.Max.X)
	sy0, sy1, yFrac0 := bilinearAxis(sy, sr.Min.Y, sr.Max.Y)
	xFrac1, yFrac1 := 1-xFrac0, 1-yFrac0

	// *image.RGBA (louis14's layer buffers) is read directly: At boxes a
	// color.Color per call, four times per device pixel.
	rgba, _ := src.(*image.RGBA)
	at := func(x, y int) (r, g, b, a uint32) {
		if rgba != nil {
			p := rgba.Pix[rgba.PixOffset(x, y):]
			return uint32(p[0]) * 0x101, uint32(p[1]) * 0x101, uint32(p[2]) * 0x101, uint32(p[3]) * 0x101
		}
		return src.At(x, y).RGBA()
	}
	lerpRow := func(y int) (r, g, b, a float64) {
		r0, g0, b0, a0 := at(sx0, y)
		r1, g1, b1, a1 := at(sx1, y)
		return xFrac1*float64(r0) + xFrac0*float64(r1),
			xFrac1*float64(g0) + xFrac0*float64(g1),
			xFrac1*float64(b0) + xFrac0*float64(b1),
			xFrac1*float64(a0) + xFrac0*float64(a1)
	}
	r0, g0, b0, a0 := lerpRow(sy0)
	r1, g1, b1, a1 := lerpRow(sy1)
	return uint32(yFrac1*r0 + yFrac0*r1), uint32(yFrac1*g0 + yFrac0*g1),
		uint32(yFrac1*b0 + yFrac0*b1), uint32(yFrac1*a0 + yFrac0*a1)
}

// bilinearAxis returns the two sample indices along one axis for the
// continuous coordinate s (pixel centres at half-integers) and the weight
// of the second, clamping to [lo, hi) as xdraw.BiLinear does.
func bilinearAxis(s float64, lo, hi int) (i0, i1 int, frac float64) {
	s -= 0.5
	f := math.Floor(s)
	i0, frac = int(f), s-f
	i1 = i0 + 1
	if i0 < lo {
		return lo, lo, 0
	}
	if i1 >= hi {
		return hi - 1, hi - 1, 1
	}
	return i0, i1, frac
}
