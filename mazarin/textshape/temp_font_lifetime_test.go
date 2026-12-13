package textshape

import (
	"image"
	"testing"
)

// TestCloseTemporaryFontPreservesPermanentSlot exercises the bug at
// rasterize.go where CloseTemporaryFont used to nil any in-range slot,
// including ones that had been allocated by OpenFont. Long-lived
// callers (e.g. louis14's pkg/text.fontIDCache) rely on permanent
// slots staying alive across CloseTemporaryFont passes.
func TestCloseTemporaryFontPreservesPermanentSlot(t *testing.T) {
	p := NewDirectGlyphProvider(fontDir(t))
	// Permanent open (e.g. layout side).
	mPerm, err := p.OpenFont(OpenFontRequest{Family: testFontLatin, Size: 18})
	if err != nil {
		t.Fatalf("OpenFont permanent: %v", err)
	}
	if p.fonts[mPerm.FontID] == nil {
		t.Fatalf("permanent slot %d is nil after OpenFont", mPerm.FontID)
	}
	if p.fonts[mPerm.FontID].isTemporary {
		t.Errorf("permanent slot %d marked isTemporary", mPerm.FontID)
	}

	// Temporary open of the SAME key (e.g. render side) — permanent-first
	// returns the same fontID. CloseTemporaryFont must NOT nil this slot.
	mTemp, err := p.OpenTemporaryFont(OpenFontRequest{Family: testFontLatin, Size: 18}, nil)
	if err != nil {
		t.Fatalf("OpenTemporaryFont same key: %v", err)
	}
	if mTemp.FontID != mPerm.FontID {
		t.Errorf("OpenTemporaryFont returned fontID %d, want %d (permanent-first)",
			mTemp.FontID, mPerm.FontID)
	}
	if err := p.CloseTemporaryFont(mTemp.FontID); err != nil {
		t.Fatalf("CloseTemporaryFont: %v", err)
	}
	if p.fonts[mPerm.FontID] == nil {
		t.Fatalf("permanent slot %d nilled by CloseTemporaryFont", mPerm.FontID)
	}
	// Permanent metrics still readable — proves fontData isn't dangling.
	m := p.metricsFor(mPerm.FontID)
	if m.Ascent <= 0 {
		t.Errorf("permanent slot Ascent = %d after temp close, want > 0", m.Ascent)
	}
}

// TestCloseTemporaryFontPreservesSharedFontData exercises the cross-size
// sharing path: OpenFont's findExistingFont reuses a sibling slot's mmap'd
// fontData by slice reference. CloseTemporaryFont used to Munmap that
// region unconditionally, dangling the sibling. The fix: only Munmap when
// no other slot still references the same base address.
func TestCloseTemporaryFontPreservesSharedFontData(t *testing.T) {
	p := NewDirectGlyphProvider(fontDir(t))
	// Permanent open at size 18 — mmaps the file.
	mPerm, err := p.OpenFont(OpenFontRequest{Family: testFontLatin, Size: 18})
	if err != nil {
		t.Fatalf("OpenFont size 18: %v", err)
	}
	if p.fonts[mPerm.FontID] == nil || len(p.fonts[mPerm.FontID].fontData) == 0 {
		t.Fatalf("permanent slot has no fontData")
	}
	permData := p.fonts[mPerm.FontID].fontData

	// Temporary open at DIFFERENT size — findExistingFont reuses fontData.
	mTemp, err := p.OpenTemporaryFont(OpenFontRequest{Family: testFontLatin, Size: 24}, nil)
	if err != nil {
		t.Fatalf("OpenTemporaryFont size 24: %v", err)
	}
	if mTemp.FontID == mPerm.FontID {
		t.Fatalf("OpenTemporaryFont reused permanent fontID %d for different size", mTemp.FontID)
	}
	tempSlot := p.fonts[mTemp.FontID]
	if tempSlot == nil {
		t.Fatalf("temporary slot is nil after OpenTemporaryFont")
	}
	if !tempSlot.isTemporary {
		t.Errorf("temporary slot %d not marked isTemporary", mTemp.FontID)
	}
	if &tempSlot.fontData[0] != &permData[0] {
		t.Errorf("temporary slot fontData base %p != permanent fontData base %p — sharing path not exercised",
			&tempSlot.fontData[0], &permData[0])
	}

	// Close the temporary. The permanent slot's mmap must still be live.
	if err := p.CloseTemporaryFont(mTemp.FontID); err != nil {
		t.Fatalf("CloseTemporaryFont: %v", err)
	}
	if p.fonts[mTemp.FontID] != nil {
		t.Errorf("temporary slot %d not nilled by CloseTemporaryFont", mTemp.FontID)
	}
	// Reading the permanent slot's metrics should not segfault — pre-fix
	// behavior was Munmap of the shared region, dangling the slice.
	m := p.metricsFor(mPerm.FontID)
	if m.Ascent <= 0 {
		t.Errorf("permanent slot Ascent = %d after temp close, want > 0", m.Ascent)
	}
}

// TestOpenFontUpgradesTemporaryToPermanent exercises the upgrade path:
// when OpenFont's cache hit lands on a slot previously allocated by
// OpenTemporaryFont, the slot is upgraded to permanent so the eventual
// CloseTemporaryFont becomes a no-op for it.
func TestOpenFontUpgradesTemporaryToPermanent(t *testing.T) {
	p := NewDirectGlyphProvider(fontDir(t))
	// Render side opens temporarily first.
	mTemp, err := p.OpenTemporaryFont(OpenFontRequest{Family: testFontLatin, Size: 18}, nil)
	if err != nil {
		t.Fatalf("OpenTemporaryFont: %v", err)
	}
	if !p.fonts[mTemp.FontID].isTemporary {
		t.Fatalf("slot %d not marked temporary", mTemp.FontID)
	}

	// Layout side opens via OpenFont — same key, cache hit, must upgrade.
	mPerm, err := p.OpenFont(OpenFontRequest{Family: testFontLatin, Size: 18})
	if err != nil {
		t.Fatalf("OpenFont upgrade: %v", err)
	}
	if mPerm.FontID != mTemp.FontID {
		t.Errorf("OpenFont returned different fontID (%d != %d) — cache hit failed",
			mPerm.FontID, mTemp.FontID)
	}
	if p.fonts[mPerm.FontID].isTemporary {
		t.Errorf("slot %d still temporary after OpenFont upgrade", mPerm.FontID)
	}

	// Close the original tempID. Slot must survive — layout still holds it.
	if err := p.CloseTemporaryFont(mTemp.FontID); err != nil {
		t.Fatalf("CloseTemporaryFont: %v", err)
	}
	if p.fonts[mPerm.FontID] == nil {
		t.Fatalf("upgraded slot %d nilled by CloseTemporaryFont", mPerm.FontID)
	}
}

// TestTextLayoutReregistersRecycledSlot: when the provider hands a layout a
// fontID it has freed and given to another font, the layout shapes and
// measures with the new font. CloseTemporaryFont frees the slot and
// allocFontID returns the lowest free one, so the next font opened lands in
// it. The layout used to keep the first font's harfbuzz.Font, metrics and
// cached runs for that ID (MAZ-223).
func TestTextLayoutReregistersRecycledSlot(t *testing.T) {
	first := OpenFontRequest{Family: testFontLatin, Size: 18}
	for _, tc := range []struct {
		name   string
		second OpenFontRequest
		text   string
		// held, when set, stays open throughout, so that the provider
		// shares its face with the fonts of the same family.
		held *OpenFontRequest
	}{
		{"another size", OpenFontRequest{Family: testFontLatin, Size: 36}, "Hello", nil},
		{"another face", OpenFontRequest{Family: testFontCJK, Size: 18}, "Hello", nil},
		{"another size of a shared face", OpenFontRequest{Family: testFontLatin, Size: 36}, "Hello",
			&OpenFontRequest{Family: testFontLatin, Size: 24}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			shape := func(tl *HarfBuzzTextLayout, fontID int32) ShapedRun {
				t.Helper()
				run, err := tl.ShapeText(ShapingParams{Text: tc.text, FontID: fontID, Direction: LTR, Script: ScriptLatin})
				if err != nil {
					t.Fatalf("ShapeText: %v", err)
				}
				return run
			}

			fresh := NewTextLayout(fontDir(t))
			wantMetrics, err := fresh.OpenFont(tc.second)
			if err != nil {
				t.Fatalf("OpenFont on a fresh layout: %v", err)
			}
			want := shape(fresh, wantMetrics.FontID)

			tl := NewTextLayout(fontDir(t))
			if tc.held != nil {
				if _, err := tl.OpenFont(*tc.held); err != nil {
					t.Fatalf("OpenFont held: %v", err)
				}
			}
			old, err := tl.OpenTemporaryFont(first)
			if err != nil {
				t.Fatalf("OpenTemporaryFont first: %v", err)
			}
			// Shape with the first font, so that the cache holds a run for
			// the slot.
			shape(tl, old.FontID)
			if err := tl.CloseTemporaryFont(old.FontID); err != nil {
				t.Fatalf("CloseTemporaryFont: %v", err)
			}
			got, err := tl.OpenTemporaryFont(tc.second)
			if err != nil {
				t.Fatalf("OpenTemporaryFont second: %v", err)
			}
			if got.FontID != old.FontID {
				t.Fatalf("second font got fontID %d, want the recycled %d: the test no longer exercises slot reuse", got.FontID, old.FontID)
			}

			if tc.held != nil && tl.provider.Face(got.FontID) != tl.provider.Face(0) {
				t.Fatalf("the recycled slot does not share the held font's face: the test no longer exercises a shared face")
			}
			if cached := tl.CachedFontMetrics(got.FontID); cached != got {
				t.Errorf("CachedFontMetrics = %+v, want the second font's %+v", cached, got)
			}
			run := shape(tl, got.FontID)
			if len(run.Glyphs) != len(want.Glyphs) {
				t.Fatalf("shaped %d glyphs, want %d", len(run.Glyphs), len(want.Glyphs))
			}
			for i := range run.Glyphs {
				if run.Glyphs[i].GID != want.Glyphs[i].GID || run.Glyphs[i].XAdvance != want.Glyphs[i].XAdvance {
					t.Errorf("glyph %d: GID %d advance %d, want GID %d advance %d (a fresh layout's)",
						i, run.Glyphs[i].GID, run.Glyphs[i].XAdvance, want.Glyphs[i].GID, want.Glyphs[i].XAdvance)
				}
			}
		})
	}
}

// TestDrawContextMetricsFollowRecycledSlot: a draw context reports the
// metrics of the font its layout holds at a fontID, also when the fontID was
// recycled through a context that shares the layout. Each context used to
// keep its own copy, refreshed only by its own opens, so a parent kept the
// first font's metrics after its child reused the slot (MAZ-223).
func TestDrawContextMetricsFollowRecycledSlot(t *testing.T) {
	parent := NewDrawContext(4, 4, NewDirectGlyphProvider(fontDir(t)))
	old, err := parent.OpenTemporaryFont(testFontLatin, 0, 18)
	if err != nil {
		t.Fatalf("OpenTemporaryFont 18px: %v", err)
	}
	child := parent.NewChildContext(image.NewRGBA(image.Rect(0, 0, 4, 4)))
	if err := child.CloseTemporaryFont(old.FontID); err != nil {
		t.Fatalf("CloseTemporaryFont: %v", err)
	}
	got, err := child.OpenTemporaryFont(testFontLatin, 0, 36)
	if err != nil {
		t.Fatalf("OpenTemporaryFont 36px: %v", err)
	}
	if got.FontID != old.FontID {
		t.Fatalf("second font got fontID %d, want the recycled %d: the test no longer exercises slot reuse", got.FontID, old.FontID)
	}
	if m := parent.GetFontMetrics(got.FontID); m != got {
		t.Errorf("parent GetFontMetrics = %+v, want the 36px font's %+v", m, got)
	}
	if m := child.GetFontMetrics(got.FontID); m != got {
		t.Errorf("child GetFontMetrics = %+v, want the 36px font's %+v", m, got)
	}
}
