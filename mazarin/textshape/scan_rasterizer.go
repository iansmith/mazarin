package textshape

import (
	"cmp"
	"math"
	"math/bits"
	"slices"

	goFont "github.com/go-text/typesetting/font"
	ot "github.com/go-text/typesetting/font/opentype"
)

// The mask of a glyph without anti-aliasing, as Skia fills it.
//
// Chrome's font scanner on Linux is Fontations, for web fonts and system fonts,
// and that has Skia fill the outline of a glyph as it fills any path
// (src/ports/SkTypeface_fontations.cpp:732, 820;
// SkScalerContext::GenerateImageFromPath, src/core/SkScalerContext.cpp:594-616).
// So a pixel is painted when its centre is inside the outline, and a stem that
// lies between two centres is not: there is no drop-out control, as FreeType has.
//
// Which side of a centre an edge is on is a matter of 1/64 pixel for small
// glyphs, so this has the arithmetic of SkEdge and not only its rule. Names and
// numbers are those of src/core/SkEdge.cpp, unless said otherwise. All of
// Skia's lines here are @ skia 0426edc17189413179d678b2cb18ba27d97a364b.
//
// Coordinates come in three kinds: float32 pixels, int in 1/64 pixel (SkFDot6)
// and int in 1/65536 pixel (SkFixed).

// snapOutline returns an outline of font units with its points on 1/64 pixel, as
// Chrome's font scaler hands it to Skia, and the scale from the new units, which
// are 1/64 pixel, to pixels.
//
// A TrueType outline leaves out a point on the curve halfway between two control
// points. The scaler puts it halfway between the control points it has rounded,
// itself truncated to 1/64 pixel (midpoint_i32, read-fonts 0.46.0,
// src/tables/glyf.rs:850, used by src/tables/glyf/outline/path.rs:169, 266-271 @
// 47a301615fd95acf0da9fb7dbcd0ea7c7df36943). go-text has filled such points in
// and does not say which, so here one is any point that is exactly halfway. Where
// the font has that point itself, it can be 1/64 pixel off. So can a component of
// a composite glyph: the scaler rounds its points and its offset apart (skrifa
// 0.49.0, src/outline/glyf/mod.rs:1000 @ the same), and go-text has only their sum.
func snapOutline(outline goFont.GlyphOutline, scale float32) (goFont.GlyphOutline, float32) {
	from := outline.Segments
	to := make([]ot.Segment, len(from))
	var first ot.SegmentPoint // of the contour
	closed := true            // the contour is back there
	for i, seg := range from {
		args := seg.ArgsSlice()
		end := args[len(args)-1]
		switch {
		case seg.Op == ot.SegmentOpMoveTo:
			first, closed = end, false
		case closed && seg.Op == ot.SegmentOpQuadTo && end == first:
			// A contour of one control point, for which go-text has a curve from
			// the end of the contour before and back. It encloses nothing.
			seg.Op, args = ot.SegmentOpMoveTo, args[1:]
		default:
			closed = end == first
		}
		to[i].Op = seg.Op
		for j, p := range args {
			to[i].Args[j] = ot.SegmentPoint{X: roundToFDot6(p.X * scale), Y: roundToFDot6(p.Y * scale)}
		}
	}
	// halfway puts the end of curve i halfway to the control point of curve next,
	// if it is there in the font.
	halfway := func(i, next int) {
		a, end, b := from[i].Args[0], from[i].Args[1], from[next].Args[0]
		if end.X == (a.X+b.X)/2 && end.Y == (a.Y+b.Y)/2 {
			a, b = to[i].Args[0], to[next].Args[0]
			to[i].Args[1] = ot.SegmentPoint{X: truncate((a.X + b.X) / 2), Y: truncate((a.Y + b.Y) / 2)}
		}
	}
	start := 0 // of the contour
	for i, seg := range to {
		switch last := i+1 == len(to) || to[i+1].Op == ot.SegmentOpMoveTo; {
		case seg.Op == ot.SegmentOpMoveTo:
			start = i
		case seg.Op != ot.SegmentOpQuadTo:
		case !last && to[i+1].Op == ot.SegmentOpQuadTo:
			halfway(i, i+1)
		case last && to[start+1].Op == ot.SegmentOpQuadTo:
			halfway(i, start+1)
			to[start].Args[0] = to[i].Args[1]
		}
	}
	return goFont.GlyphOutline{Segments: to}, 1.0 / 64
}

// roundToFDot6 rounds pixels to a whole number of 1/64.
func roundToFDot6(v float32) float32 { return float32(math.Round(float64(v) * 64)) }

func truncate(v float32) float32 { return float32(math.Trunc(float64(v))) }

// scanPoint is a point in pixels of the mask, y down.
type scanPoint struct{ x, y float32 }

// scanEdge is a straight edge over the rows whose centres it crosses (SkEdge).
type scanEdge struct {
	x, dxDy       int // SkFixed: where it crosses the centre of firstY, and the step to the next row
	firstY, lastY int // the rows, both included
	winding       int // 1 down, -1 up
}

// scanRasterizer is an [outlineRasterizer] that collects edges. Points left of
// or above the mask are not provided for.
type scanRasterizer struct {
	start, pen scanPoint
	edges      []scanEdge
}

// maxCurveShift limits a curve to 1<<maxCurveShift lines (MAX_COEFF_SHIFT, :237).
const maxCurveShift = 6

// toFDot6 truncates pixels to 1/64 (SkFloatToFDot6, src/core/SkFDot6.h:67).
func toFDot6(v float32) int { return int(v * 64) }

// roundFDot6 returns the first row or column whose centre is after v
// (SkFDot6Round, src/core/SkFDot6.h:57).
func roundFDot6(v int) int { return (v + 32) >> 6 }

// MoveTo starts a contour, and closes the one before.
func (r *scanRasterizer) MoveTo(x, y float32) {
	r.close()
	r.start = scanPoint{x, y}
	r.pen = r.start
}

// close adds the line back to where the contour started.
func (r *scanRasterizer) close() {
	if r.pen != r.start {
		r.LineTo(r.start.x, r.start.y)
	}
}

// LineTo adds a line (SkEdge::setLine, :120-167).
func (r *scanRasterizer) LineTo(x, y float32) {
	x0, y0, x1, y1, winding := toFDot6(r.pen.x), toFDot6(r.pen.y), toFDot6(x), toFDot6(y), 1
	if y0 > y1 {
		x0, y0, x1, y1, winding = x1, y1, x0, y0, -1
	}
	r.addEdge(x0, y0, x1, y1, winding)
	r.pen = scanPoint{x, y}
}

// QuadTo adds a quadratic curve, in two parts if it turns back in y
// (SkChopQuadAtYExtrema, src/core/SkGeometry.cpp:279-304).
func (r *scanRasterizer) QuadTo(bx, by, cx, cy float32) {
	a, b, c := r.pen, scanPoint{bx, by}, scanPoint{cx, cy}
	r.pen = c
	if (a.y-b.y)*(b.y-c.y) < 0 {
		if t, ok := unitDivide(a.y-b.y, a.y-b.y-b.y+c.y); ok {
			ab, bc := lerp(a, b, t), lerp(b, c, t)
			top := lerp(ab, bc, t)
			ab.y, bc.y = top.y, top.y
			r.addQuad(a, ab, top)
			r.addQuad(top, bc, c)
			return
		}
		if abs(a.y-b.y) < abs(b.y-c.y) {
			b.y = a.y
		} else {
			b.y = c.y
		}
	}
	r.addQuad(a, b, c)
}

// CubeTo adds a cubic curve, in parts that do not turn back in y
// (SkChopCubicAtYExtrema, src/core/SkGeometry.cpp:698-713).
func (r *scanRasterizer) CubeTo(bx, by, cx, cy, dx, dy float32) {
	a, b, c, d := r.pen, scanPoint{bx, by}, scanPoint{cx, cy}, scanPoint{dx, dy}
	r.pen = d
	ts := cubicExtrema(a.y, b.y, c.y, d.y)
	if len(ts) == 0 {
		r.addCubic(a, b, c, d)
		return
	}
	// Both cuts are of the whole curve, and the part between them has its control
	// points from both (SkChopCubicAt, src/core/SkGeometry.cpp:504-539).
	first, last := chopCubic(a, b, c, d, ts[0]), chopCubic(a, b, c, d, ts[len(ts)-1])
	r.addCubic(a, first.ab, scanPoint{first.abc.x, first.top.y}, first.top)
	if len(ts) == 2 {
		r.addCubic(first.top,
			scanPoint{lerp(first.abc, first.bcd, ts[1]).x, first.top.y},
			scanPoint{lerp(last.abc, last.bcd, ts[0]).x, last.top.y}, last.top)
	}
	r.addCubic(last.top, scanPoint{last.bcd.x, last.top.y}, last.cd, d)
}

// cubicChop has the control points of the two parts of a cubic curve: ab and abc,
// then bcd and cd. The parts meet at top.
type cubicChop struct{ ab, abc, top, bcd, cd scanPoint }

// chopCubic cuts a cubic curve at t.
func chopCubic(a, b, c, d scanPoint, t float32) cubicChop {
	ab, bc, cd := lerp(a, b, t), lerp(b, c, t), lerp(c, d, t)
	abc, bcd := lerp(ab, bc, t), lerp(bc, cd, t)
	return cubicChop{ab, abc, lerp(abc, bcd, t), bcd, cd}
}

// cubicExtrema returns, in order, the parameters inside (0, 1) at which one
// coordinate of a cubic curve turns back (SkFindCubicExtrema and
// SkFindUnitQuadRoots, src/core/SkGeometry.cpp:454-462, 95-130).
func cubicExtrema(p0, p1, p2, p3 float32) []float32 {
	// A third of the derivative is a·t² + b·t + c.
	a, b, c := p3-p0+3*(p1-p2), 2*(p0-p1-p1+p2), p1-p0
	var ts []float32
	add := func(numer, denom float32) {
		if t, ok := unitDivide(numer, denom); ok {
			ts = append(ts, t)
		}
	}
	if a == 0 {
		add(-c, b)
		return ts
	}
	discriminant := float64(b)*float64(b) - 4*float64(a)*float64(c)
	if discriminant < 0 {
		return nil
	}
	root := float32(math.Sqrt(discriminant))
	if b < 0 {
		root = -root
	}
	q := -(b + root) / 2
	add(q, a)
	add(c, q)
	slices.Sort(ts)
	return slices.Compact(ts)
}

// unitDivide returns numer/denom if that is inside (0, 1)
// (valid_unit_divide, src/core/SkGeometry.cpp:54).
func unitDivide(numer, denom float32) (float32, bool) {
	if denom == 0 {
		return 0, false
	}
	t := numer / denom
	return t, t > 0 && t < 1
}

// lerp returns the point at t between a and b.
func lerp(a, b scanPoint, t float32) scanPoint {
	x, y := lerp32(t, a.x, a.y, b.x, b.y)
	return scanPoint{x, y}
}

func abs[T int | float32](v T) T { return max(v, -v) }

// addEdge adds a line, top end first, in SkFDot6. One that crosses the centre
// of no row is left out (SkEdge::updateLine, :182-213).
func (r *scanRasterizer) addEdge(x0, y0, x1, y1, winding int) {
	top, bottom := roundFDot6(y0), roundFDot6(y1)
	if top == bottom {
		return
	}
	slope := (x1 - x0) << 16 / (y1 - y0)
	toCentre := top<<6 + 32 - y0
	x := x0 + slope*toCentre>>16
	r.edges = append(r.edges, scanEdge{x: x << 10, dxDy: slope, firstY: top, lastY: bottom - 1, winding: winding})
}

// curveShift returns the number of halvings after which a curve that is (dx, dy)
// off its chord is drawn with lines (diff_to_steps, :255-270).
func curveShift(dx, dy, accuracy int) int {
	dx, dy = abs(dx), abs(dy)
	dist := max(dx, dy) + min(dx, dy)/2
	dist = (dist + 1<<(2+accuracy)) >> (3 + accuracy)
	return bits.Len(uint(dist)) / 2
}

// addQuad adds the lines of a quadratic curve that does not turn back in y, by
// forward differences (SkQuadraticEdge::setQuadratic and nextSegment, :272-425).
func (r *scanRasterizer) addQuad(a, b, c scanPoint) {
	winding := 1
	if toFDot6(a.y) > toFDot6(c.y) {
		a, c, winding = c, a, -1
	}
	xs := [3]int{toFDot6(a.x), toFDot6(b.x), toFDot6(c.x)}
	ys := [3]int{toFDot6(a.y), toFDot6(b.y), toFDot6(c.y)}
	if roundFDot6(ys[0]) == roundFDot6(ys[2]) {
		return
	}
	offChord := func(p [3]int) int { return (2*p[1] - p[0] - p[2]) >> 2 }
	shift := min(max(curveShift(offChord(xs), offChord(ys), 0), 1), maxCurveShift)
	// The first step and what each step adds to it, both halved.
	steps := func(p [3]int) (d, dd int) {
		a, b := (p[0]-p[1]-p[1]+p[2])<<9, (p[1]-p[0])<<10
		return b + a>>shift, a >> (shift - 1)
	}
	dx, ddx := steps(xs)
	dy, ddy := steps(ys)
	x, y := xs[0]<<10, ys[0]<<10
	for range 1<<shift - 1 {
		nextX, nextY := x+dx>>(shift-1), y+dy>>(shift-1)
		dx, dy = dx+ddx, dy+ddy
		r.addEdge(x>>10, y>>10, nextX>>10, nextY>>10, winding)
		x, y = nextX, nextY
	}
	r.addEdge(x>>10, y>>10, xs[2], ys[2], winding)
}

// addCubic adds the lines of a cubic curve that does not turn back in y, by
// forward differences (SkCubicEdge::setCubic and nextSegment, :450-663).
func (r *scanRasterizer) addCubic(a, b, c, d scanPoint) {
	winding := 1
	if toFDot6(a.y) > toFDot6(d.y) {
		a, b, c, d, winding = d, c, b, a, -1
	}
	xs := [4]int{toFDot6(a.x), toFDot6(b.x), toFDot6(c.x), toFDot6(d.x)}
	ys := [4]int{toFDot6(a.y), toFDot6(b.y), toFDot6(c.y), toFDot6(d.y)}
	if roundFDot6(ys[0]) == roundFDot6(ys[3]) {
		return
	}
	// cubic_delta_from_line, :441-448: 19/512 is about 1/27.
	offChord := func(p [4]int) int {
		return max(abs((p[0]*8-p[1]*15+6*p[2]+p[3])*19>>9), abs((p[0]+6*p[1]-p[2]*15+p[3]*8)*19>>9))
	}
	shift := min(curveShift(offChord(xs), offChord(ys), 2)+1, maxCurveShift)
	// The coefficients are scaled up by up, and a step down by down.
	up := max(6, 10-shift)
	down := shift + up - 10
	steps := func(p [4]int) (d, dd, ddd int) {
		a, b, c := (p[3]+3*(p[1]-p[2])-p[0])<<up, 3*(p[0]-2*p[1]+p[2])<<up, 3*(p[1]-p[0])<<up
		ddd = 3 * a >> (shift - 1)
		return a>>(2*shift) + b>>shift + c, ddd + 2*b, ddd
	}
	dx, ddx, dddx := steps(xs)
	dy, ddy, dddy := steps(ys)
	x, y := xs[0]<<10, ys[0]<<10
	for range 1<<shift - 1 {
		nextX, nextY := x+dx>>down, max(y+dy>>down, y)
		dx, dy = dx+ddx>>shift, dy+ddy>>shift
		ddx, ddy = ddx+dddx, ddy+dddy
		r.addEdge(x>>10, y>>10, nextX>>10, nextY>>10, winding)
		x, y = nextX, nextY
	}
	r.addEdge(x>>10, y>>10, xs[3], max(y>>10, ys[3]), winding)
}

// draw closes the last contour and returns the w×h mask, a pixel 0 or 255:
// each row is painted between the rounded crossings where the winding number is
// not zero (walk_edges, src/core/SkScan_Path.cpp:115).
func (r *scanRasterizer) draw(w, h int) []byte {
	r.close()
	mask := make([]byte, w*h)
	type crossing struct{ x, winding int }
	var row []crossing
	for y := range h {
		row = row[:0]
		for _, e := range r.edges {
			if e.firstY <= y && y <= e.lastY {
				row = append(row, crossing{e.x + e.dxDy*(y-e.firstY), e.winding})
			}
		}
		slices.SortFunc(row, func(a, b crossing) int { return cmp.Compare(a.x, b.x) })
		winding, left := 0, 0
		for _, c := range row {
			x := min(max((c.x+1<<15)>>16, 0), w)
			if winding == 0 {
				left = x
			}
			winding += c.winding
			if winding == 0 {
				for i := left; i < x; i++ {
					mask[y*w+i] = math.MaxUint8
				}
			}
		}
	}
	return mask
}
