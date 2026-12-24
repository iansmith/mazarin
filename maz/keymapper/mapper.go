package main

import "mazzy/mazarin/mancini"

// layout is the characters a keyboard layout types, unshifted and shifted,
// indexed by evdev keycode.
type layout struct {
	normal, shifted *[128]rune
}

var (
	usLayout     = layout{&usNormal, &usShifted}
	dvorakLayout = layout{&dvorakNormal, &dvorakShifted}
)

// tableKeyMapper translates evdev keycodes to the characters of its tables.
type tableKeyMapper struct {
	name     string
	typing   layout
	withMeta layout // used while Meta is held
	capsLock bool
}

func newUSKeyMapper() *tableKeyMapper {
	return &tableKeyMapper{name: "us", typing: usLayout, withMeta: usLayout}
}

// newDvorakQwertyKeyMapper returns the Mac "Dvorak - QWERTY Cmd" layout.
// Normal typing uses Dvorak key positions; when Meta (Cmd) is held, keys
// revert to QWERTY so that keyboard shortcuts remain familiar.
func newDvorakQwertyKeyMapper() *tableKeyMapper {
	return &tableKeyMapper{name: "dvorak-qwerty", typing: dvorakLayout, withMeta: usLayout}
}

func (k *tableKeyMapper) Name() string { return k.name }

func (k *tableKeyMapper) Map(code uint16, pressed bool, mods uint64) (rune, string) {
	// Toggle capslock on press.
	if code == 58 && pressed {
		k.capsLock = !k.capsLock
	}

	// Modifier keys produce nothing.
	if isModifier(code) {
		return 0, ""
	}

	// Only produce output on press.
	if !pressed {
		return 0, ""
	}

	// Action keys are the same in every layout.
	if a := actionForCode(code); a != "" {
		return 0, a
	}

	// Character lookup.
	chars := k.typing
	if mancini.IsMetaDown(mods) {
		chars = k.withMeta
	}
	return chars.lookup(code, mancini.IsShiftDown(mods), k.capsLock), ""
}
