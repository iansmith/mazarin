package textshape

import (
	"image"
	"image/color"
)

// DrawContext is the unified drawing surface for all rendering in both
// louis14 and the mazarin UI toolkit. The concrete implementation is
// [DrawContextImpl], constructed via [NewDrawContext] with a [GlyphProvider]
// that supplies glyph bitmaps either in-process ([DirectGlyphProvider]) or
// via fontsvc IPC (mazarin's FontClient).
//
// Application code and UI components always program to this interface.
// The GlyphProvider is the only point of variation between platforms.
type DrawContext interface {
	// --- Shape primitives (add to current path) ---
	DrawRectangle(x, y, w, h float64)
	DrawRoundedRectangle(x, y, w, h, r float64)
	DrawCircle(x, y, r float64)
	DrawLine(x1, y1, x2, y2 float64)

	// --- Path building ---
	MoveTo(x, y float64)
	LineTo(x, y float64)
	QuadraticTo(x1, y1, x2, y2 float64)
	CubicTo(x1, y1, x2, y2, x3, y3 float64)
	ClosePath()
	ClearPath()

	// --- Path rendering ---
	Fill()
	FillPreserve()
	Stroke()
	StrokePreserve()

	// Fast-path solid rectangle fill (bypasses path rasterizer).
	FillRectangle(x, y, w, h float64)

	// --- Text ---
	// OpenFont loads a font and returns its metrics including a FontID
	// for use in subsequent DrawText/MeasureText/FontMetrics calls.
	// The family parameter is a logical font family name (e.g.,
	// "AtkinsonHyperlegible"), not a filesystem path.
	OpenFont(family string, variant, size int32) (FontMetrics, error)

	// OpenTemporaryFont opens a font scoped to a single render pass.
	// The returned fontID MUST be paired with [CloseTemporaryFont] at
	// the end of the render. The provider may return a fontID from its
	// permanent pool when the requested face is already loaded — in
	// that case CloseTemporaryFont is a no-op. Callers (e.g. louis14's
	// HTML renderer) can therefore defer-close every fontID they open
	// without inspecting the ID. See [GlyphProvider.OpenTemporaryFont].
	OpenTemporaryFont(family string, variant, size int32) (FontMetrics, error)

	// CloseTemporaryFont releases a fontID returned by
	// OpenTemporaryFont. Tolerates fontIDs in the permanent range
	// (returns nil) so callers may close indiscriminately. See
	// [GlyphProvider.CloseTemporaryFont].
	CloseTemporaryFont(fontID int32) error

	// RegisterBuffer registers a parsed font buffer with the underlying
	// [GlyphProvider] under (family, variant). Used for CSS @font-face
	// fonts, which are fetched/decompressed by the caller and shaped
	// in-process. See [GlyphProvider.RegisterBuffer] for details.
	RegisterBuffer(family string, variant int32, data []byte) error

	// DrawText shapes, rasterizes, and composites text at (x, y) baseline.
	DrawText(text string, fontID int32, x, y float64)

	// DrawStringAnchored draws text anchored at (x, y) with anchor point
	// (ax, ay). ax=0 is left-aligned, 0.5 is centered, 1.0 is right-aligned.
	// ay=0 is top of ascent, 0.5 is vertically centered, 1.0 is bottom of descent.
	DrawStringAnchored(text string, fontID int32, x, y, ax, ay float64)

	// MeasureText returns the advance width of text in pixels.
	MeasureText(text string, fontID int32) float64

	// DrawTextWithFeatures is like DrawText but applies OpenType features.
	DrawTextWithFeatures(text string, fontID int32, x, y float64, features []FontFeature)

	// MeasureTextWithFeatures is like MeasureText but applies OpenType features.
	MeasureTextWithFeatures(text string, fontID int32, features []FontFeature) float64

	// DrawGlyphs draws glyphs that are already shaped, glyphs[i] with its
	// origin on the baseline at positions[i], in user space. Nothing is
	// reshaped; rasterization, blending, caching, clipping and transforms are
	// those of DrawText (not of DrawTextWithFeatures, which rounds a blend
	// differently). A glyph without a position, or the reverse, is not drawn.
	// The slices are not kept.
	DrawGlyphs(fontID int32, glyphs []uint32, positions []Point)

	// FontMetrics returns the cached metrics for a previously opened font.
	GetFontMetrics(fontID int32) FontMetrics

	// TextLayout returns the underlying [TextLayout] for direct access
	// to shaping and measurement. This allows louis14 and other callers
	// to use the layout engine without going through DrawContext's
	// convenience methods.
	TextLayout() TextLayout

	// --- Graphics state ---
	SetColor(c color.Color)
	SetFillStyle(pattern Pattern)
	SetStrokeStyle(pattern Pattern)
	SetLineWidth(lineWidth float64)
	SetLineCap(lineCap LineCap)
	SetLineJoin(lineJoin LineJoin)
	// SetMiterLimit sets the ratio cap for [LineJoinMiter]. If the miter
	// length (corner extension from the join center) divided by half the
	// line width exceeds this limit, the join degrades to a bevel.
	// SVG/CSS default is 4. Has no effect when the active line join is
	// not [LineJoinMiter].
	SetMiterLimit(limit float64)
	SetFillRule(fillRule FillRule)
	SetDash(dashes ...float64)
	// SetDashPhase sets how far into the dash pattern a stroke starts,
	// Skia's SkDashPathEffect phase (SkDashPath::CalcDashParameters,
	// src/utils/SkDashPath.cpp:54-90 @ skia
	// d19e557ac3175dc4f9e52d86dd1476c4dfe06a3e): a negative phase counts
	// back from the pattern's end, and the phase wraps by the pattern's
	// length. Default 0.
	SetDashPhase(phase float64)

	// SetAntiAlias sets whether Fill, Stroke, FillRectangle and DrawImage*
	// anti-alias their edges. Mirrors SkPaint::setAntiAlias (and
	// cc::PaintFlags::setAntiAlias): on, an edge pixel is weighted by the
	// area of it the shape covers; off, Skia's non-anti-aliased scan
	// conversion paints a pixel iff its centre is inside the shape (edges
	// round half up). On by default, as in Blink's GraphicsContextState
	// (platform/graphics/graphics_context_state.cc:22-30 @
	// a9f50e522efa9005e6ec765a9a785c74f5c2c86b), whose fill and stroke
	// flags anti-alias unless a call opts out. Part of the saved graphics
	// state (Push/Pop); NewChildContext inherits it.
	SetAntiAlias(antiAlias bool)
	// IsAntiAlias reports the flag set by SetAntiAlias (SkPaint::isAntiAlias).
	IsAntiAlias() bool

	// Clip intersects the current clipping region with the current path,
	// then clears the path. Subsequent drawing is masked to the clipped area.
	// Equivalent to ClipPath(ClipOpIntersect, false).
	Clip()
	// ClipPath combines the current path with the clipping region by op,
	// anti-aliasing the path's edge when doAntiAlias is set, then clears the
	// path. Mirrors SkCanvas::clipPath(path, op, doAntiAlias). The clip
	// keeps per-pixel coverage, so nested anti-aliased clips multiply.
	ClipPath(op ClipOp, doAntiAlias bool)
	// ResetClip removes the clipping region (restores full-canvas clipping).
	ResetClip()
	// ClipBounds returns the axis-aligned bounding box of the current clip in
	// canvas coordinates, or the full image bounds when no clip is active.
	// When a non-rectangular clip mask is active the returned rectangle is the
	// mask's bounding box; sub-rect coverage must be consulted via the mask.
	ClipBounds() image.Rectangle

	// --- Transform stack ---
	Push()
	Pop()
	Translate(x, y float64)
	Scale(x, y float64)
	Rotate(angle float64)
	RotateAbout(angle, x, y float64)
	// MultiplyMatrix pre-multiplies the current transform by the given
	// 2D affine matrix (CSS matrix(a,b,c,d,e,f) parameter order).
	MultiplyMatrix(xx, yx, xy, yy, x0, y0 float64)

	// MultiplyProjectiveMatrix composes a 3×3 projective (homography)
	// transform, row-major, onto the current transform and switches the
	// graphics state into projective mode (point transforms apply a
	// perspective divide). Used to render CSS 3D transforms whose composed
	// projection of the z=0 element plane carries a perspective component.
	//
	// Scope and limitations (current implementation):
	//   - Vector path fills/strokes are projected exactly for straight-edged
	//     shapes (perspective preserves lines), so solid-color boxes under
	//     perspective are correct.
	//   - Images (DrawImage*) are perspective-warped by a per-pixel
	//     inverse-homography bilinear sampler. Device pixels whose source
	//     point is on or behind the camera near-plane (homogeneous W ≤ ε)
	//     are skipped, so the W > 0 part of an image straddling the
	//     near-plane still renders.
	//   - Text (DrawText*) under perspective is drawn as projected glyph
	//     outlines, which are paths: the path limitations below apply to
	//     them.
	//   - A straight-edged path with a vertex on or behind the near-plane
	//     (W ≤ ε) is clipped against it (Sutherland–Hodgman in homogeneous
	//     space, as Skia's PerspectiveClip) for Fill and Clip, so its W > 0
	//     part renders. Strokes and curved paths crossing the near-plane
	//     are still dropped whole.
	//   - Stroke width is a uniform scalar (no per-vertex perspective
	//     widening) and curves are flattened in local space before
	//     projection; both are quality, not correctness, concerns.
	MultiplyProjectiveMatrix(m00, m01, m02, m10, m11, m12, m20, m21, m22 float64)

	// --- Compositing groups ---
	PushGroup()
	PopGroup()
	PopGroupWithAlpha(opacity float64)

	// --- Image drawing ---
	DrawImage(im image.Image, x, y int)
	DrawImageAnchored(im image.Image, x, y int, ax, ay float64)

	// TransformPoint applies the current matrix to a point, returning
	// the transformed (image-space) coordinates. Used by code that needs
	// to composite directly onto dc.Image() at the correct position.
	TransformPoint(x, y float64) (float64, float64)

	// --- Canvas ---
	// Clear fills the entire canvas with the current color (set via SetColor).
	Clear()
	Image() image.Image
	Width() int
	Height() int

	// NewChildContext creates an off-screen DrawContext rendering onto
	// the given image, sharing the same text/font backend. Useful for
	// off-screen rendering that needs text support.
	NewChildContext(target *image.RGBA) DrawContext
}
