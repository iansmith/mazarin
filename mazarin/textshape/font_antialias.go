package textshape

// SetFontAntiAlias sets whether this package anti-aliases the edges of the
// glyphs it draws.
func SetFontAntiAlias(on bool) (restore func()) { return func() {} }
