package std

import (
	"bytes"
	"image"
	"image/color"
	"image/draw"
	"testing"

	"mazzy/mazarin/mancini"
	"mazzy/mazarin/mancini/theme"
)

// insetBox draws the inset box of a 700x38 text field at (x, 20).
func insetBox(pal mancini.Palette, x float64) *image.RGBA {
	img := image.NewRGBA(image.Rect(0, 0, 800, 100))
	draw.Draw(img, img.Rect, image.NewUniform(color.RGBA{200, 190, 220, 255}), image.Point{}, draw.Src)
	dc := mancini.NewDrawContextForImage(img, nil)
	params := theme.NewDefaultNeumorphicParams()
	neuInset(pal, dc, x, 20, x+700, 58, 6, pal.Base(), params.Light().Inset)
	return img
}

// TestInsetCache checks that the shadow layers that neuInset keeps give the
// picture that new layers give, also after a box of another place or color.
func TestInsetCache(t *testing.T) {
	light := theme.NewDefaultPalette()
	swapped := theme.NewDefaultPaletteSwapRB()
	boxes := []struct {
		name string
		pal  mancini.Palette
		x    float64
	}{{"middle", light, 50}, {"at the edge", light, 2}, {"half a pixel", light, 50.5}, {"other colors", swapped, 50}}

	want := make([]*image.RGBA, len(boxes))
	for i, b := range boxes {
		clear(neuInsetCache)
		want[i] = insetBox(b.pal, b.x)
	}
	clear(neuInsetCache)
	for round := range 2 {
		for i, b := range boxes {
			if !bytes.Equal(insetBox(b.pal, b.x).Pix, want[i].Pix) {
				t.Errorf("round %d, box %s: the picture differs from one with new layers", round, b.name)
			}
		}
	}
	if len(neuInsetCache) != len(boxes) {
		t.Errorf("%d entries for %d boxes", len(neuInsetCache), len(boxes))
	}
	for x := range 3 * neuInsetCacheMax {
		insetBox(light, float64(x))
		if len(neuInsetCache) > neuInsetCacheMax {
			t.Fatalf("%d entries, more than %d", len(neuInsetCache), neuInsetCacheMax)
		}
	}
}

func BenchmarkInset(b *testing.B) {
	pal := theme.NewDefaultPalette()
	img := image.NewRGBA(image.Rect(0, 0, 800, 100))
	dc := mancini.NewDrawContextForImage(img, nil)
	p := theme.NewDefaultNeumorphicParams().Light().Inset
	for _, kept := range []bool{false, true} {
		name := map[bool]string{false: "new", true: "kept"}[kept]
		b.Run(name, func(b *testing.B) {
			for b.Loop() {
				if !kept {
					clear(neuInsetCache)
				}
				neuInset(pal, dc, 50, 20, 750, 58, 6, pal.Base(), p)
			}
		})
	}
}
