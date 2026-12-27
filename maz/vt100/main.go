// vt100 is a terminal that looks like the DEC VT100: a green screen of 80 by
// 24 characters in its case, with the keyboard below. A small shell for work
// with files runs in it.
//
// The shell runs in its own goroutine and talks to the screen through two
// channels, as a computer does through a serial line. The main goroutine owns
// the screen and the window. When the output is held (Ctrl-S), the main
// goroutine stops reading and the shell blocks.
package main

import (
	"bytes"
	_ "embed"
	"fmt"
	"image"
	"image/color"
	"image/png"
	"os"
	"sync"
	"time"
	"unsafe"

	"mazzy/maz/vt100/internal/crt"
	"mazzy/maz/vt100/internal/shell"
	"mazzy/maz/vt100/internal/term"
	"mazzy/mazarin/attr"
	"mazzy/mazarin/fontcache"
	"mazzy/mazarin/mancini"
	"mazzy/mazarin/mancini/std"
	mctheme "mazzy/mazarin/mancini/theme"
	"mazzy/mazarin/mazhost"
	"mazzy/mazarin/sys"
	"mazzy/mazarin/uring"
	mfont "mazzy/shared/font"
	"mazzy/shared/ipc"
	"mazzy/shared/wm"
)

// startDir is where the shell starts. It is the only place that can be
// written.
const startDir = "/tmp"

const (
	blinkTime = 530 * time.Millisecond
	// The cursor stops blinking this long after the last key or output. Each
	// blink makes rachel copy the whole window to the screen.
	blinkFor = 10 * time.Second

	// frameTime is the least time from the end of one redraw to the start of
	// the next. Fast typing is drawn in batches: rachel copies the whole
	// window each time, and keys are lost when it cannot keep up.
	frameTime = 40 * time.Millisecond
	// blitRetry is the wait after rachel did not take a message.
	blitRetry = 100 * time.Millisecond
)

// casePNG is the picture of the terminal with an unlit screen, made with
// design/vt100/gen.py. The file is saved without PNG row filters (optipng
// -f0), which makes it smaller and takes less than half the time to decode.
//
//go:embed case.png
var casePNG []byte

var wmCh = make(chan any, 128)

func init() { mazhost.PinEntry(MazarinMain, nil) }

// MazarinMain is the .maz plugin entry point.
func MazarinMain() { main() }

func startUringDispatcher(fc *fontcache.FontCache) {
	d := uring.NewDispatcher()
	d.OnFunc(ipc.ProtoShepherdNotify, wm.DecodeShepherdNotify, func(v any) { wmCh <- v })
	d.On(ipc.ProtoFontResponse, wm.DecodeFontResponse, fc.ReplyCh)
	d.OnDeath(func(deadSID int16) {
		fmt.Printf("[vt100] shepherd %d died\n", deadSID)
	})
	d.Start()
}

// loadFont returns the function that draws one character of the font.
func loadFont(provider *fontcache.FontSvcGlyphProvider) crt.GlyphFunc {
	tile := image.NewRGBA(image.Rect(0, 0, crt.CellW, crt.CellH))
	dc := mancini.NewDrawContextForImage(tile, provider)
	open := func(style string) int32 {
		m, err := dc.OpenFont(mfont.AtkinsonHyperlegibleMono, fontcache.StyleToVariant(style), crt.FontSize)
		if err != nil {
			panic(fmt.Sprintf("[vt100] FATAL: open font %s: %v", style, err))
		}
		return m.FontID
	}
	regular := open(mfont.Regular)
	// Opening a font is slow on an emulated machine, and the shell prints
	// nothing in bold, so the bold font waits for its first character.
	boldFont := sync.OnceValue(func() int32 { return open(mfont.Bold) })
	return func(r rune, bold bool) *crt.Glyph {
		id := regular
		if bold {
			id = boldFont()
		}
		dc.SetColor(color.Black)
		dc.FillRectangle(0, 0, crt.CellW, crt.CellH)
		dc.SetColor(color.White)
		dc.DrawText(string(r), id, 0, crt.Baseline)
		g := &crt.Glyph{}
		for i := range g {
			g[i] = tile.Pix[i*4]
		}
		return g
	}
}

// output carries what the shell prints to the main goroutine.
type output chan []byte

func (o output) Write(p []byte) (int, error) {
	o <- append([]byte(nil), p...)
	return len(p), nil
}

// window is the terminal's window and all that is drawn in it.
type window struct {
	app    *std.AppWindow
	store  image.RGBA // the backing store that rachel shares
	inset  image.Point
	w, h   int
	behind color.NRGBA

	screen  *term.Screen
	painter *crt.Painter
	state   crt.State

	blits     chan wm.Blit     // the newest message that rachel must get
	frame     <-chan time.Time // the next redraw; nil when nothing changed
	lastFrame time.Time
}

// sendBlits tells rachel to show the window. It has its own goroutine because
// a send waits when rachel is busy, and the main goroutine must take keys.
func sendBlits(rachelSID int, blits <-chan wm.Blit) {
	for b := range blits {
		msg := wm.EncodeBlit(&b)
		for uring.Send(rachelSID, &msg) != nil {
			time.Sleep(blitRetry)
		}
	}
}

// changed plans a redraw: at once after a pause, else when frameTime is over.
func (w *window) changed() {
	if w.frame == nil {
		w.frame = time.After(time.Until(w.lastFrame.Add(frameTime)))
	}
}

// setStore takes the backing store and the size that rachel granted.
func (w *window) setStore(b wm.BackingStoreReady) {
	if b.BackingStoreAddr != 0 {
		size := int(b.TotalStride) * int(b.TotalHeight)
		w.store = image.RGBA{
			Pix:    unsafe.Slice((*byte)(unsafe.Pointer(uintptr(b.BackingStoreAddr))), size),
			Stride: int(b.TotalStride),
			Rect:   image.Rect(0, 0, int(b.TotalWidth), int(b.TotalHeight)),
		}
		w.inset = image.Pt(int(b.LeftInset), int(b.TopInset))
	}
	w.setSize(int(b.AppWidth), int(b.AppHeight))
}

func (w *window) setSize(width, height int) {
	w.w, w.h = width, height
	w.app.SetSize(int64(width), int64(height))
}

// redraw paints what changed on the screen and shows it.
func (w *window) redraw() {
	w.frame = nil
	defer func() { w.lastFrame = time.Now() }()
	if part := w.painter.Paint(w.screen, w.state); !part.Empty() {
		w.show(part)
	}
}

// redrawAll fills the window, whose size may differ from the picture's.
func (w *window) redrawAll() {
	w.painter.Paint(w.screen, w.state)
	area := image.Rect(0, 0, w.w, w.h).Add(w.inset).Intersect(w.store.Rect)
	for y := area.Min.Y; y < area.Max.Y; y++ {
		row := w.store.Pix[w.store.PixOffset(area.Min.X, y):w.store.PixOffset(area.Max.X, y)]
		for i := 0; i < len(row); i += 4 {
			row[i], row[i+1], row[i+2], row[i+3] = w.behind.R, w.behind.G, w.behind.B, 255
		}
	}
	w.show(w.painter.Frame.Rect)
}

// show copies a part of the picture to the window. The picture is centered in
// a larger window; a smaller one cuts it at the right and at the bottom.
func (w *window) show(part image.Rectangle) {
	frame := w.painter.Frame
	origin := w.inset.Add(image.Pt(max(0, w.w-frame.Rect.Dx())/2, max(0, w.h-frame.Rect.Dy())/2))
	area := image.Rect(0, 0, w.w, w.h).Add(w.inset).Intersect(w.store.Rect)
	dst := part.Add(origin).Intersect(area)
	for y := dst.Min.Y; y < dst.Max.Y; y++ {
		src := frame.Pix[frame.PixOffset(dst.Min.X-origin.X, y-origin.Y):]
		copy(w.store.Pix[w.store.PixOffset(dst.Min.X, y):w.store.PixOffset(dst.Max.X, y)], src)
	}
	// A message that still waits is replaced: the new one covers it.
	select {
	case <-w.blits:
	default:
	}
	w.blits <- wm.Blit{SID: int32(os.Getpid()), DrawnWidth: int32(w.w), DrawnHeight: int32(w.h)}
}

func main() {
	attr.Init()
	mancini.Init()
	if err := sys.WaitForCoreServices(20); err != nil {
		panic(fmt.Sprintf("[vt100] FATAL: core services: %v", err))
	}
	rachelSID := sys.MustGetShepherdByName("rachel")
	fc := fontcache.New(rachelSID)
	startUringDispatcher(fc)

	housing, err := png.Decode(bytes.NewReader(casePNG))
	if err != nil {
		panic(fmt.Sprintf("[vt100] FATAL: case.png: %v", err))
	}
	size := housing.Bounds().Size()

	screenW := attr.ConstraintI64(attr.ShepherdURI("int64", "screen_w"),
		mancini.BindStrings(mancini.ProgIdentityI64, "_source_", "attr:///kernel/int64/screen/width"))
	screenH := attr.ConstraintI64(attr.ShepherdURI("int64", "screen_h"),
		mancini.BindStrings(mancini.ProgIdentityI64, "_source_", "attr:///kernel/int64/screen/height"))

	// The palette is in the byte order of the backing store.
	pal := mctheme.NewDefaultPaletteSwapRB()
	win := &window{
		app:    std.NewAppWindow(pal, "VT100"),
		behind: pal.SurfaceTint(),
		screen: term.New(),
		state:  crt.State{CursorOn: true, TextOn: true},
		blits:  make(chan wm.Blit, 1),
	}
	go sendBlits(rachelSID, win.blits)
	win.app.RachelSID = rachelSID
	lh := win.app.GetLayout()
	lh.X.Set(0)
	lh.Y.Set(0)
	win.app.SetSize(int64(size.X), int64(size.Y))
	_ = lh.Bounds.Get()
	_ = attr.ValueBool(wm.ReadyURI(attr.SID()), true)

	// At the right edge, so that the Linux console stays in view. rachel
	// keeps the window on the screen.
	win.app.AnnounceToWM(int32(screenW.Get()), int32(screenH.Get()-int64(size.Y))/2, int32(size.X), int32(size.Y))
	for {
		if b, ok := (<-wmCh).(wm.BackingStoreReady); ok {
			win.setStore(b)
			break
		}
	}
	behind := color.RGBA{R: win.behind.B, G: win.behind.G, B: win.behind.R, A: 255} // the picture is RGBA
	win.painter = crt.New(housing, behind, loadFont(fontcache.NewFontSvcGlyphProvider(fc)), true)
	win.redrawAll()

	keys := make(chan byte, 1024)
	out := make(output, 16)
	sh := shell.New(keys, out, startDir)
	win.screen.Reply = func(a string) { send(keys, a) }
	go sh.Run()
	fmt.Printf("[vt100] ready, window %dx%d\n", win.w, win.h)

	win.run(keys, out, sh)
}

// send queues bytes for the shell, all or none. Nobody reads them while a
// long command runs, and the window must not wait for that.
func send(keys chan byte, s string) {
	if cap(keys)-len(keys) < len(s) {
		return
	}
	for i := 0; i < len(s); i++ {
		keys <- s[i]
	}
}

func (w *window) run(keys chan byte, out output, sh *shell.Shell) {
	blink := time.NewTicker(blinkTime)
	defer blink.Stop()
	held := false // NO SCROLL
	active := time.Now()
	for {
		from := out
		if held {
			from = nil
		}
		select {
		case p := <-from:
			active = time.Now()
			w.state.CursorOn = true
			w.screen.Write(p)
			w.changed()

		case <-w.frame:
			w.redraw()

		case <-blink.C:
			blinking := w.state.Focused && time.Since(active) < blinkFor
			if on := !blinking || !w.state.CursorOn; on != w.state.CursorOn {
				w.state.CursorOn = on
				w.markCursor()
			}
			w.state.TextOn = !w.state.TextOn
			w.markBlinking()
			w.changed()

		case msg := <-wmCh:
			switch m := msg.(type) {
			case wm.BackingStoreReady:
				w.setStore(m)
				w.redrawAll()
			case wm.WindowResized:
				w.setSize(int(m.AppWidth), int(m.AppHeight))
				w.redrawAll()
			case wm.KeyboardFocusGained, wm.YouHaveFocus:
				active = time.Now()
				w.app.Focus()
				w.focus(true)
			case wm.KeyboardFocusLost, wm.YouLostFocus:
				w.app.Unfocus()
				w.focus(false)
			case wm.KeyPress:
				switch s := keyBytes(m, w.screen.AppCursor); s {
				case "":
				case xoff:
					held = true
				case xon:
					held = false
				case noScroll:
					held = !held
				case ctrlC:
					held = false
					send(keys, s)
					sh.Interrupt()
				default:
					send(keys, s)
				}
			}
		}
	}
}

func (w *window) focus(on bool) {
	w.state.Focused, w.state.CursorOn = on, true
	w.markCursor()
	w.changed()
}

func (w *window) markCursor() {
	row, _, _ := w.screen.Cursor()
	w.screen.MarkRow(row)
}

func (w *window) markBlinking() {
	for r := 0; r < term.Rows; r++ {
		for c := 0; c < term.Cols; c++ {
			if w.screen.Cell(r, c).Attr&term.Blink != 0 {
				w.screen.MarkRow(r)
				break
			}
		}
	}
}
