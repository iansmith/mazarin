package textshape

import "sync/atomic"

// noFontAntiAlias is Blink's WebFontRenderStyle::use_anti_alias
// (public/platform/web_font_render_style.h:85 @
// feb46ee808abee961e9321277b70b55697d3f8ad), negated: the zero value has it on.
var noFontAntiAlias atomic.Bool

// SetFontAntiAlias sets whether this package anti-aliases the edges of the
// glyphs it draws, as it does unless this turns it off, for the whole process
// (WebFontRenderStyle::SetAntiAlias, :64). Without it every pixel of a glyph is
// painted or not: SkFont::Edging::kAlias, which Blink also sets under its
// feature NoFontAntialiasing, as WPT runs Chrome (FontPlatformData::CreateSkFont,
// platform/fonts/font_platform_data.cc:275-278 @
// feb46ee808abee961e9321277b70b55697d3f8ad).
//
// It is about the text that a [DrawContext] or a [TextLayout] draws or lays out,
// colour glyphs excepted. The anti-aliasing of shapes is
// [DrawContext].SetAntiAlias. The masks that [RenderGlyph], a [GlyphProvider] or
// [BuildGlyphCacheInto] hands out are anti-aliased whatever is set here.
//
// It must not change while a text is drawn. restore sets what was set before.
func SetFontAntiAlias(on bool) (restore func()) {
	before := fontAntiAlias()
	noFontAntiAlias.Store(!on)
	return func() { SetFontAntiAlias(before) }
}

// fontAntiAlias reports what SetFontAntiAlias set.
func fontAntiAlias() bool { return !noFontAntiAlias.Load() }
