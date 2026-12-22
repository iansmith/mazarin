package textshape

import (
	"fmt"

	goFont "github.com/go-text/typesetting/font"
	"github.com/go-text/typesetting/font/opentype"
	"github.com/go-text/typesetting/harfbuzz"
	"github.com/go-text/typesetting/language"
)

// HarfBuzzShaper performs text shaping using go-text/typesetting's
// HarfBuzz implementation.
type HarfBuzzShaper struct {
	fonts [MaxFonts]*harfbuzz.Font
}

// MaxFonts caps how many distinct (family, variant, size, variations)
// combinations a provider/shaper/layout can hold open at once. Embedded
// mazzy contexts touch a handful of fonts, but host visualtest accumulates ~120+ unique
// combos across thousands of WPT cases sharing one shared provider, so
// the cap is sized generously. Memory cost: ~8 bytes per slot × number of
// per-slot pointer arrays in the package — negligible at this size.
//
// Exported so fontcache.FontSvcGlyphProvider can size its own slot table
// to match (single-source-of-truth: the client's allocation ceiling
// equals its upstream array index ceiling).
const MaxFonts = 256

// NewHarfBuzzShaper creates a new HarfBuzz-based shaper.
func NewHarfBuzzShaper() *HarfBuzzShaper {
	return &HarfBuzzShaper{}
}

// RegisterFont registers a parsed font face with the shaper at the given
// fontID and point size. The font scale is set to size*64 so that
// shaping output is in fixed.Int26_6 units.
func (s *HarfBuzzShaper) RegisterFont(fontID int32, face *goFont.Face, size int32) {
	if fontID < 0 || fontID >= MaxFonts {
		return
	}
	hbFont := harfbuzz.NewFont(face)
	scale := int32(size) * 64
	hbFont.XScale = scale
	hbFont.YScale = scale
	s.fonts[fontID] = hbFont
}

// Shape performs text shaping using HarfBuzz.
func (s *HarfBuzzShaper) Shape(params ShapingParams) (ShapedRun, error) {
	if params.FontID < 0 || params.FontID >= MaxFonts || s.fonts[params.FontID] == nil {
		return ShapedRun{}, fmt.Errorf("font %d not registered with shaper", params.FontID)
	}

	hbFont := s.fonts[params.FontID]

	runes := []rune(params.Text)
	offset, length := params.ItemOffset, params.ItemLength
	if offset < 0 || offset > len(runes) || length < 0 || length > len(runes)-offset {
		return ShapedRun{}, fmt.Errorf("item at %d of length %d is not in the text's %d runes", offset, length, len(runes))
	}
	if length == 0 {
		length = len(runes) - offset
	}
	// The buffer takes the runes around the item as context and numbers
	// clusters from the start of runes.
	buf := harfbuzz.NewBuffer()
	buf.AddRunes(runes, offset, length)

	// Set segment properties. Explicit values override; ScriptCommon
	// and an LTR that is not explicit signal "auto-detect via
	// GuessSegmentProperties".
	if params.Direction != LTR || params.ExplicitDirection {
		buf.Props.Direction = toHBDirection(params.Direction)
	}
	if params.Script != ScriptCommon {
		buf.Props.Script = language.Script(params.Script)
	}
	if params.Language != "" {
		buf.Props.Language = language.NewLanguage(params.Language)
	}
	buf.GuessSegmentProperties()

	// Convert FontFeature slice to harfbuzz.Feature slice.
	var hbFeatures []harfbuzz.Feature
	for _, f := range params.Features {
		end := harfbuzz.FeatureGlobalEnd
		if f.End != 0 {
			end = int(f.End)
		}
		hbFeatures = append(hbFeatures, harfbuzz.Feature{
			Tag:   otTag(f.Tag),
			Value: f.Value,
			Start: int(f.Start),
			End:   end,
		})
	}

	// Shape with requested features (nil when no features specified).
	buf.Shape(hbFont, hbFeatures)

	// Convert output.
	glyphs := make([]ShapedGlyph, len(buf.Info))
	for i, info := range buf.Info {
		pos := buf.Pos[i]
		glyphs[i] = ShapedGlyph{
			GID:      uint32(info.Glyph),
			Cluster:  uint32(info.Cluster),
			XAdvance: pos.XAdvance,
			YAdvance: pos.YAdvance,
			XOffset:  pos.XOffset,
			YOffset:  pos.YOffset,

			UnsafeToBreak: info.Mask&harfbuzz.GlyphUnsafeToBreak != 0,
		}
	}

	return ShapedRun{
		FontID:    params.FontID,
		Direction: params.Direction,
		Glyphs:   glyphs,
	}, nil
}

func otTag(tag [4]byte) opentype.Tag {
	return opentype.NewTag(tag[0], tag[1], tag[2], tag[3])
}

func toHBDirection(d Direction) harfbuzz.Direction {
	switch d {
	case RTL:
		return harfbuzz.RightToLeft
	case TTB:
		return harfbuzz.TopToBottom
	case BTT:
		return harfbuzz.BottomToTop
	default:
		return harfbuzz.LeftToRight
	}
}
