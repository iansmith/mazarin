package textshape

import (
	"slices"

	goFont "github.com/go-text/typesetting/font"
	ot "github.com/go-text/typesetting/font/opentype"
	"github.com/go-text/typesetting/language"
)

// Feature lookup in a GSUB or GPOS table, by HarfBuzz's rules for choosing
// the script and language system. go-text has these for shaping
// (harfbuzz/ot_tag.go and ot_layout.go, v0.3.4) but does not export them.

var (
	defaultScriptTag   = ot.MustNewTag("DFLT")
	defaultLanguageTag = ot.MustNewTag("dflt")
	latinScriptTag     = ot.MustNewTag("latn")
)

// newScriptTags are the script tags of the second Indic shaping
// specification (newTagFromScript).
var newScriptTags = map[language.Script]ot.Tag{
	language.Bengali:    ot.MustNewTag("bng2"),
	language.Devanagari: ot.MustNewTag("dev2"),
	language.Gujarati:   ot.MustNewTag("gjr2"),
	language.Gurmukhi:   ot.MustNewTag("gur2"),
	language.Kannada:    ot.MustNewTag("knd2"),
	language.Malayalam:  ot.MustNewTag("mlm2"),
	language.Oriya:      ot.MustNewTag("ory2"),
	language.Tamil:      ot.MustNewTag("tml2"),
	language.Telugu:     ot.MustNewTag("tel2"),
	language.Myanmar:    ot.MustNewTag("mym2"),
}

// irregularScriptTags are the script tags that are not the ISO 15924 code in
// lower case (oldTagFromScript).
var irregularScriptTags = map[language.Script]ot.Tag{
	language.Mathematical_notation: ot.MustNewTag("math"),
	language.Hiragana:              ot.MustNewTag("kana"),
	language.Lao:                   ot.MustNewTag("lao "),
	language.Yi:                    ot.MustNewTag("yi  "),
	language.Nko:                   ot.MustNewTag("nko "),
	language.Vai:                   ot.MustNewTag("vai "),
}

// scriptTags returns the OpenType tags of script, best first
// (allTagsFromScript).
func scriptTags(script language.Script) []ot.Tag {
	tags := make([]ot.Tag, 0, 6) // room for layoutHasFeature's three defaults
	if tag, ok := newScriptTags[script]; ok {
		if script != language.Myanmar { // there is no 'mym3'
			tags = append(tags, tag|'3')
		}
		tags = append(tags, tag)
	}
	if tag, ok := irregularScriptTags[script]; ok {
		return append(tags, tag)
	}
	return append(tags, ot.Tag(script|0x20000000)) // the first letter in lower case
}

// layoutHasFeature implements [TextLayout.HasFeature] on one table
// (selectScript, selectLanguage and findFeatureForLang).
func layoutHasFeature(table *goFont.Layout, feature ot.Tag, script language.Script, langSys [4]byte) bool {
	if script == 0 {
		_, ok := table.FindFeatureIndex(feature)
		return ok
	}

	scriptIndex := -1
	for _, tag := range append(scriptTags(script), defaultScriptTag, defaultLanguageTag, latinScriptTag) {
		if scriptIndex = table.FindScript(tag); scriptIndex != -1 {
			break
		}
	}
	if scriptIndex == -1 {
		return false
	}

	s := &table.Scripts[scriptIndex]
	langIndex := s.FindLanguage(otTag(langSys))
	if langIndex == -1 {
		langIndex = s.FindLanguage(defaultLanguageTag)
	}
	// -1 becomes 0xFFFF, harfbuzz.DefaultLanguageIndex.
	return slices.ContainsFunc(s.GetLangSys(uint16(langIndex)).FeatureIndices, func(i uint16) bool {
		return int(i) < len(table.Features) && table.Features[i].Tag == feature
	})
}
