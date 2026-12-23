package textshape

import (
	"bytes"
	"image"
	"image/color"
	"image/draw"
	"image/png"
	"math"
	"slices"

	goFont "github.com/go-text/typesetting/font"
)

// Glyphs that are colour bitmaps (LOU-1372): the PNG strikes of a font such as
// Noto Color Emoji (CBDT) or Apple Color Emoji (sbix).
//
// Skia makes the bitmap a mask of the glyph like any other, but one with
// colours: it scales the PNG from the strike's size to the text's under the
// 2×2 of the draw matrix (SkFontationsScalerContext::generateMetrics and
// generateImage, src/ports/SkTypeface_fontations.cpp:540-830 @ skia
// 0426edc17189413179d678b2cb18ba27d97a364b, the Skia of Chrome 159). Such a
// glyph has no path, so it is never filled as one
// (GlyphRunListPainter::drawForBitmapDevice, src/core/SkGlyphRunPainter.cpp:319-420
// @ the same commit), and of the paint only the alpha applies.
//
// Not drawn, for lack of support in go-text or here: the black and white
// strikes of EBDT, and sbix bitmaps in JPEG or TIFF. An sbix bitmap is placed
// without the left side bearing and yMin of the glyph's outline, which
// Fontations adds. One whose PNG has a bad header gives way to the outline,
// where Skia leaves a blank, and in a font with both sbix and CBDT the strikes
// of the two are mixed up: go-text does not say which it answers from.

// strikeGlyph is a glyph's colour bitmap in one of the font's strikes.
type strikeGlyph struct {
	png  []byte
	size image.Point // of the PNG; zero when its header is bad or it is past maxStrikePixels
	ppem float32     // the strike's pixels per em, along y
	// The bitmap's top-left corner in the strike's pixels: right of the
	// glyph's origin and above it.
	left, top float32
}

// maxStrikePixels bounds the PNG that is decoded, whose size is the font's
// claim: 4096×4096.
const maxStrikePixels = 1 << 24

// glyphPNG returns the PNG that glyph gid of the font is drawn from at size
// pixels per em, and its strike, false when it is drawn from its outline.
//
// The strike is the nearest that is not smaller, else the largest
// (best_strike_size, src/ports/fontations/src/bitmap.rs @ skia
// 0426edc17189413179d678b2cb18ba27d97a364b). The glyph must be in that one, and
// in the font's first (has_bitmap_glyph, bitmap.rs:181-190 @ the same commit).
func (of *openedFont) glyphPNG(gid uint32, size float32) (data []byte, strike goFont.BitmapSize, ok bool) {
	if len(of.strikes) == 0 || gid > math.MaxUint16 {
		return nil, strike, false
	}
	first := of.strikes[0]
	best := first
	for _, s := range of.strikes[1:] {
		ppem, bestPpem := float32(s.YPpem), float32(best.YPpem)
		if size <= ppem && ppem < bestPpem || size > bestPpem && ppem > bestPpem {
			best = s
		}
	}
	if best != first {
		if _, ok := of.strikePNG(gid, first); !ok {
			return nil, strike, false
		}
	}
	data, ok = of.strikePNG(gid, best)
	return data, best, ok
}

// strikeGlyph returns the colour bitmap that glyph gid of the font is drawn
// from at size pixels per em, false when it is drawn from its outline.
func (of *openedFont) strikeGlyph(gid uint32, size float32) (strikeGlyph, bool) {
	data, strike, ok := of.glyphPNG(gid, size)
	if !ok {
		return strikeGlyph{}, false
	}
	g := strikeGlyph{png: data, ppem: float32(strike.YPpem)}
	config, err := png.DecodeConfig(bytes.NewReader(data))
	if err != nil || config.Width > maxStrikePixels/max(config.Height, 1) {
		return g, true // the glyph has a bitmap, of which nothing can be drawn
	}
	g.size = image.Point{X: config.Width, Y: config.Height}
	// go-text gives the bearings in font units; in the strike's pixels they
	// are whole numbers.
	extents, _ := strikeFace(of.face, strike).GlyphExtents(goFont.GID(gid))
	pixels := func(units float32, ppem uint16) float32 {
		return float32(math.Round(float64(units) * float64(ppem) / float64(of.face.Upem())))
	}
	g.left, g.top = pixels(extents.XBearing, strike.XPpem), pixels(extents.YBearing, strike.YPpem)
	return g, true
}

// hasBitmap reports whether glyph gid of the font has a colour bitmap in the
// strike for size pixels per em.
func (of *openedFont) hasBitmap(gid uint32, size float32) bool {
	_, _, ok := of.glyphPNG(gid, size)
	return ok
}

// hasBitmapAsPath is hasBitmap for text drawn as paths. Skia first looks for an
// outline at outlineTextSize, and only a glyph with a bitmap in the strike for
// that size has none.
func (of *openedFont) hasBitmapAsPath(gid uint32, size float32) bool {
	return of.hasBitmap(gid, outlineTextSize) && of.hasBitmap(gid, size)
}

// reachableStrikes returns the strikes of a font that go-text can be asked for.
// It tells them apart by the larger ppem alone, and answers from the first of
// that size.
func reachableStrikes(strikes []goFont.BitmapSize) []goFont.BitmapSize {
	seen := make(map[uint16]bool, len(strikes))
	return slices.DeleteFunc(strikes, func(s goFont.BitmapSize) bool {
		ppem := max(s.XPpem, s.YPpem)
		if seen[ppem] {
			return true
		}
		seen[ppem] = true
		return false
	})
}

// strikePNG returns the PNG of glyph gid in one strike.
func (of *openedFont) strikePNG(gid uint32, strike goFont.BitmapSize) ([]byte, bool) {
	bitmap, ok := strikeFace(of.face, strike).GlyphDataBitmap(uint16(gid))
	return bitmap.Data, ok && bitmap.Format == goFont.PNG && len(bitmap.Data) > 0
}

// strikeFace returns a face that takes the bitmaps of its font from strike.
// The font's own face is shared and has no size, so it is left as it is.
func strikeFace(face *goFont.Face, strike goFont.BitmapSize) *goFont.Face {
	f := &goFont.Face{Font: face.Font}
	f.SetPpem(strike.XPpem, strike.YPpem)
	return f
}

// strikeSize is the size that picks the strike for text of the given size
// under m: along the text's y axis, with a rotation and a skew along x taken off
// (SkScalerContextRec::computeMatrices with kVertical,
// src/core/SkScalerContext.cpp @ skia 0426edc17189413179d678b2cb18ba27d97a364b).
// 0 when m is singular.
func (m glyphMatrix) strikeSize(size float32) float32 {
	x := math.Hypot(float64(m.xx), float64(m.yx))
	if x == 0 {
		return 0
	}
	return size * float32(math.Abs(float64(m.xx)*float64(m.yy)-float64(m.xy)*float64(m.yx))/x)
}

// colorGlyph is a colour bitmap at one text size and under one matrix.
type colorGlyph struct {
	bitmap strikeGlyph
	// toDevice maps the PNG's pixels to device pixels relative to the pen.
	toDevice Matrix
	// bounds is the box of the bitmap in device pixels, relative to the pen.
	bounds image.Rectangle
	// pixels is the glyph drawn within bounds, premultiplied: nil until it is
	// drawn, and for one too large to keep.
	pixels *image.RGBA
}

// colorGlyph returns glyph gid at size pixels per em under m if the font has a
// colour bitmap for it, else nil. It comes without its pixels.
func (of *openedFont) colorGlyph(gid uint32, size float32, m glyphMatrix) *colorGlyph {
	pixelSize := m.strikeSize(size)
	bitmap, ok := of.strikeGlyph(gid, pixelSize)
	if !ok {
		return nil
	}
	g := &colorGlyph{bitmap: bitmap}
	if pixelSize == 0 {
		return g
	}
	// In steps, with each rounded, as in Skia's matrix.
	scale := pixelSize / bitmap.ppem
	entry := func(v float32) float32 { return float32(float32(float32(v*size)/pixelSize) * scale) }
	xx, xy, yx, yy := entry(m.xx), entry(m.xy), entry(m.yx), entry(m.yy)
	g.toDevice = Matrix{
		XX: float64(xx), XY: float64(xy), X0: float64(float32(xx*bitmap.left) - float32(xy*bitmap.top)),
		YX: float64(yx), YY: float64(yy), Y0: float64(float32(yx*bitmap.left) - float32(yy*bitmap.top)),
	}
	g.bounds = roundOut(g.toDevice, bitmap.size)
	return g
}

// roundOut returns the whole pixels that an image of the given size touches
// under m, as far as pixel arithmetic goes: none for an empty image, or one
// that does not map to numbers.
func roundOut(m Matrix, size image.Point) image.Rectangle {
	if size.X == 0 || size.Y == 0 {
		return image.Rectangle{}
	}
	minX, minY := math.Inf(1), math.Inf(1)
	maxX, maxY := math.Inf(-1), math.Inf(-1)
	w, h := float64(size.X), float64(size.Y)
	for _, corner := range [4]Point{{}, {X: w}, {X: w, Y: h}, {Y: h}} {
		x, y := m.TransformPoint(corner.X, corner.Y)
		// Skia's precision, in which 16·(1/16) and the like come out whole.
		x, y = float64(float32(x)), float64(float32(y))
		minX, maxX = min(minX, x), max(maxX, x)
		minY, maxY = min(minY, y), max(maxY, y)
	}
	if math.IsNaN(minX) || math.IsNaN(minY) { // then so is the maximum
		return image.Rectangle{}
	}
	whole := func(v float64) int { return clampToInt(v, -maxPixelCoord, maxPixelCoord) }
	return image.Rect(whole(math.Floor(minX)), whole(math.Floor(minY)), whole(math.Ceil(maxX)), whole(math.Ceil(maxY)))
}

// draw returns the part of the glyph in the given box, which is relative to
// the pen: the PNG sampled from the nearest mipmap level at the centre of each
// pixel, SkSamplingOptions(kLinear, kNearest) without anti-aliasing. nil when
// there is nothing in it.
func (g *colorGlyph) draw(within image.Rectangle) *image.RGBA {
	if within = within.Intersect(g.bounds); within.Empty() {
		return nil
	}
	source, ok := g.bitmap.decode()
	if !ok {
		return nil
	}
	return g.drawFrom(source, within)
}

// rasterize draws the whole glyph into pixels if they take no more than limit
// bytes, and returns how many they take. A glyph of which nothing can be drawn
// loses its bounds: it has no ink, and is not to be decoded again.
func (g *colorGlyph) rasterize(limit int) int {
	if g.bounds.Empty() {
		return 0
	}
	source, ok := g.bitmap.decode()
	if !ok {
		g.bounds = image.Rectangle{}
		return 0
	}
	if g.bounds.Dy() > limit/4/g.bounds.Dx() { // the product can overflow
		return 0
	}
	if g.pixels = g.drawFrom(source, g.bounds); g.pixels == nil {
		g.bounds = image.Rectangle{}
		return 0
	}
	return len(g.pixels.Pix)
}

// drawFrom is draw for a box within the glyph's bounds, given the decoded PNG.
func (g *colorGlyph) drawFrom(source *image.RGBA, within image.Rectangle) *image.RGBA {
	level := mipmapLevel(source, math.Sqrt(math.Abs(g.toDevice.XX*g.toDevice.YY-g.toDevice.XY*g.toDevice.YX)))
	toLevel, ok := toBitmap(g.toDevice, g.bounds.Min, g.bitmap.size, level.Rect.Size())
	if !ok {
		return nil
	}
	w, h := float64(level.Rect.Dx()), float64(level.Rect.Dy())

	// A pixel whose centre is on the bitmap's edge belongs to it at the right
	// and the bottom, not at the left and the top, as Skia rounds edges.
	const onEdge = 1.0 / 1024
	belongs := func(x, y int) bool {
		u, v := toLevel.TransformPoint(float64(x)+0.5-onEdge, float64(y)+0.5-onEdge)
		return u >= 0 && u < w && v >= 0 && v < h
	}
	local := within.Sub(g.bounds.Min)
	pixels := image.NewRGBA(local)
	for y := local.Min.Y; y < local.Max.Y; y++ {
		first := 0
		for first < g.bounds.Dx() && !belongs(first, y) {
			first++
		}
		// The first pixel's point has Skia's precision, and the others step
		// from it (SkBitmapProcStateAutoMapper, src/core/SkBitmapProcState.h
		// @ skia 0426edc17189413179d678b2cb18ba27d97a364b).
		u0, v0 := toLevel.TransformPoint(float64(first)+0.5, float64(y)+0.5)
		u0, v0 = float64(float32(u0)), float64(float32(v0))
		for x := max(first, local.Min.X); x < local.Max.X && belongs(x, y); x++ {
			step := float64(x - first)
			pixels.SetRGBA(x, y, sampleLinear(level, u0+step*toLevel.XX, v0+step*toLevel.YX))
		}
	}
	pixels.Rect = within
	return pixels
}

// decode returns the pixels of the PNG, false when it is bad.
func (g strikeGlyph) decode() (*image.RGBA, bool) {
	decoded, err := png.Decode(bytes.NewReader(g.png))
	if err != nil {
		return nil, false
	}
	return premultiplied(decoded), true
}

// premultiplied returns a decoded PNG with its corner at (0, 0), as draw.Draw
// converts it but quicker for one with a palette, which emoji have.
func premultiplied(im image.Image) *image.RGBA {
	b := im.Bounds()
	dst := image.NewRGBA(image.Rectangle{Max: b.Size()})
	paletted, ok := im.(*image.Paletted)
	if !ok {
		draw.Draw(dst, dst.Rect, im, b.Min, draw.Src)
		return dst
	}
	var palette [256]color.RGBA // an index past the palette is transparent
	for i, c := range paletted.Palette {
		palette[i] = color.RGBAModel.Convert(c).(color.RGBA)
	}
	for y := range b.Dy() {
		row := paletted.Pix[y*paletted.Stride:][:b.Dx()]
		for x, index := range row {
			dst.SetRGBA(x, y, palette[index])
		}
	}
	return dst
}

// toBitmap returns the map from pixels, counted from corner, to the pixels of
// a bitmap's mipmap level, false when toDevice is singular. It is rounded where
// Skia rounds, which decides the weights of a point on a sixteenth of a pixel:
// after the inverse (SkMatrix::invert, src/core/SkMatrix.cpp:788-880) and after
// the level's scale (SkBitmapProcState::init, src/core/SkBitmapProcState.cpp:205
// @ skia 0426edc17189413179d678b2cb18ba27d97a364b).
func toBitmap(toDevice Matrix, corner, size, level image.Point) (Matrix, bool) {
	round := func(m Matrix) Matrix {
		f := func(v float64) float64 { return float64(float32(v)) }
		return Matrix{XX: f(m.XX), XY: f(m.XY), X0: f(m.X0), YX: f(m.YX), YY: f(m.YY), Y0: f(m.Y0)}
	}
	fromCorner := toDevice
	fromCorner.X0 -= float64(corner.X)
	fromCorner.Y0 -= float64(corner.Y)
	fromCorner = round(fromCorner)
	inv, ok := invert3(affineTo3(fromCorner))
	if !ok {
		return Matrix{}, false
	}
	m := round(Matrix{XX: inv[0], XY: inv[1], X0: inv[2], YX: inv[3], YY: inv[4], Y0: inv[5]})
	if fromCorner.XY == 0 && fromCorner.YX == 0 {
		m.X0 = -fromCorner.X0 * m.XX
		m.Y0 = -fromCorner.Y0 * m.YY
	}
	sx := float64(float32(level.X) / float32(size.X))
	sy := float64(float32(level.Y) / float32(size.Y))
	return round(m.Multiply(Matrix{XX: sx, YY: sy})), true
}

// sampleLinear returns the colour of src at the point (u, v), interpolated
// between pixels with weights in sixteenths, rounded down
// (S32_alpha_D32_filter_DX and _DXDY, src/opts/SkBitmapProcState_opts.h, with
// the coordinates of src/core/SkBitmapProcState_matrixProcs.cpp @ skia
// 0426edc17189413179d678b2cb18ba27d97a364b). On x86 Skia has only the first,
// and there weighs exactly under a rotation or a skew.
func sampleLinear(src *image.RGBA, u, v float64) color.RGBA {
	// The pixels on either side of the point, and the weight of the second.
	axis := func(at float64, side int) (lo, hi int, weight uint32) {
		sixteenths := int(math.Floor((at - 0.5) * 16))
		i := sixteenths >> 4
		return min(max(i, 0), side-1), min(max(i+1, 0), side-1), uint32(sixteenths & 15)
	}
	x0, x1, wx := axis(u, src.Rect.Dx())
	y0, y1, wy := axis(v, src.Rect.Dy())
	p00, p01 := src.PixOffset(x0, y0), src.PixOffset(x1, y0)
	p10, p11 := src.PixOffset(x0, y1), src.PixOffset(x1, y1)
	channel := func(i int) uint8 {
		top := uint32(src.Pix[p00+i])*(16-wx) + uint32(src.Pix[p01+i])*wx
		bottom := uint32(src.Pix[p10+i])*(16-wx) + uint32(src.Pix[p11+i])*wx
		return uint8((top*(16-wy) + bottom*wy) >> 8)
	}
	return color.RGBA{R: channel(0), G: channel(1), B: channel(2), A: channel(3)}
}

// mipmapLevel returns the level of base's mipmap that Skia samples when base
// is drawn at the given scale: the one whose size is nearest, with a bias
// towards the larger (SkMipmap::ComputeLevel, src/core/SkMipmap.cpp:196-219, and
// SkMipmapAccessor, src/core/SkMipmapAccessor.cpp:34-108 @ skia
// 0426edc17189413179d678b2cb18ba27d97a364b). Past the last level it is base.
func mipmapLevel(base *image.RGBA, scale float64) *image.RGBA {
	if !(scale > 0 && scale < 1) {
		return base
	}
	n := skRoundToInt(max(-math.Log2(scale)-0.5, 0))
	if max(base.Rect.Dx(), base.Rect.Dy())>>n == 0 {
		return base
	}
	level := base
	for range n {
		level = halveImage(level)
	}
	return level
}

// halveImage returns the next level of a mipmap, half as wide and as high: a
// box filter along an even side, and a triangle over three pixels along an odd
// one (SkMipmapHQDownSampler.cpp @ skia
// 0426edc17189413179d678b2cb18ba27d97a364b).
func halveImage(src *image.RGBA) *image.RGBA {
	taps := func(side int) []uint32 {
		switch {
		case side == 1:
			return []uint32{1}
		case side%2 == 0:
			return []uint32{1, 1}
		}
		return []uint32{1, 2, 1}
	}
	w, h := src.Rect.Dx(), src.Rect.Dy()
	xTaps, yTaps := taps(w), taps(h)
	dst := image.NewRGBA(image.Rect(0, 0, max(w/2, 1), max(h/2, 1)))
	var weight uint32
	for _, yTap := range yTaps {
		for _, xTap := range xTaps {
			weight += yTap * xTap
		}
	}
	for y := range dst.Rect.Dy() {
		for x := range dst.Rect.Dx() {
			var r, g, b, a uint32
			for dy, yTap := range yTaps {
				row := src.Pix[(2*y+dy)*src.Stride+8*x:]
				for dx, xTap := range xTaps {
					p, tap := row[4*dx:4*dx+4], yTap*xTap
					r += tap * uint32(p[0])
					g += tap * uint32(p[1])
					b += tap * uint32(p[2])
					a += tap * uint32(p[3])
				}
			}
			dst.SetRGBA(x, y, color.RGBA{
				R: uint8(r / weight), G: uint8(g / weight), B: uint8(b / weight), A: uint8(a / weight),
			})
		}
	}
	return dst
}

// compositeColorGlyph draws a colour glyph whose pen is at device pixel
// (penX, penY), source-over, within the clip. Of the current colour only the
// alpha applies.
func (dc *DrawContextImpl) compositeColorGlyph(g *colorGlyph, penX, penY int) {
	pen := image.Point{X: penX, Y: penY}
	visible := dc.ClipBounds().Intersect(dc.im.Bounds()).Intersect(g.bounds.Add(pen))
	alpha := dc.colorAlpha()
	if visible.Empty() || alpha == 0 {
		return
	}
	pixels := g.pixels
	if pixels == nil {
		if pixels = g.draw(visible.Sub(pen)); pixels == nil {
			return
		}
	}
	dc.blendImage(visible, pixels, visible.Min.Sub(pen), alpha)
}

// colorAlpha is the alpha of the current colour.
func (dc *DrawContextImpl) colorAlpha() uint8 {
	_, _, _, a := dc.gs.color.RGBA()
	return uint8(a >> 8)
}

// drawColorGlyphImages draws the colour glyphs that are no mask on the device,
// for a perspective or their size: as images of up to maxGlyphMaskSize pixels
// per em that go through the current transform, the last step of
// drawForBitmapDevice (src/core/SkGlyphRunPainter.cpp:344-420 @ skia
// 0426edc17189413179d678b2cb18ba27d97a364b). A bitmap so many ems wide that the
// glyph cache does not take it is not drawn.
func (dc *DrawContextImpl) drawColorGlyphImages(of *openedFont, run placedGlyphs) {
	toDevice := dc.gs.proj
	if !dc.gs.hasProj {
		toDevice = affineTo3(dc.gs.matrix)
	}
	project := func(x, y float64) Point {
		h := dc.projectHomogeneous(x, y)
		return Point{X: h.x / h.w, Y: h.y / h.w}
	}

	// The scale at which no edge of a glyph's box is longer on the device
	// than in its image.
	size := float64(of.size)
	scale := 0.0
	for i, gid := range run.glyphs {
		box := of.glyphBounds(gid, float32(of.size))
		w, h := box.Width, box.Height
		if w == 0 || h == 0 {
			continue
		}
		x, y := run.positions[i].X+box.X, run.positions[i].Y+box.Y
		corners := [4]Point{project(x, y), project(x+w, y), project(x+w, y+h), project(x, y+h)}
		for i, side := range [4]float64{w, h, w, h} {
			from, to := corners[i], corners[(i+1)%4]
			if edge := math.Hypot(to.X-from.X, to.Y-from.Y) / side; edge > scale {
				scale = edge
			}
		}
	}
	scale = min(scale, maxGlyphMaskSize/size)
	if scale == 0 {
		return
	}

	saved := dc.gs.antiAlias
	dc.gs.antiAlias = true
	for i, gid := range run.glyphs {
		g := dc.tl.transformedGlyph(of, float32(size*scale), gid, identityGlyphMatrix).color
		if g == nil || g.pixels == nil { // Skia too draws no outline here
			continue
		}
		toUser := Matrix{XX: 1 / scale, YY: 1 / scale, X0: run.positions[i].X, Y0: run.positions[i].Y}
		dc.drawImageHomography(g.pixels, mul3(toDevice, affineTo3(toUser)), dc.colorAlpha())
	}
	dc.gs.antiAlias = saved
}
