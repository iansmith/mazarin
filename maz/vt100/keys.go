package main

import (
	"strings"

	"mazzy/mazarin/mancini"
	"mazzy/shared/wm"
)

// What keyBytes returns for the keys the terminal itself acts on.
const (
	ctrlC    = "\x03"
	xon      = "\x11" // Ctrl-Q
	xoff     = "\x13" // Ctrl-S
	noScroll = "NO SCROLL"
)

var actionBytes = map[wm.Action]string{
	wm.ActionEscape:     "\x1b",
	wm.ActionBackspace:  "\x7f",
	wm.ActionTab:        "\t",
	wm.ActionEnter:      "\r",
	wm.ActionKPEnter:    "\r",
	wm.ActionDelete:     "\x1b[3~",
	wm.ActionHome:       "\x1b[H",
	wm.ActionEnd:        "\x1b[F",
	wm.ActionUp:         "\x1b[A",
	wm.ActionDown:       "\x1b[B",
	wm.ActionRight:      "\x1b[C",
	wm.ActionLeft:       "\x1b[D",
	wm.ActionScrollLock: noScroll,
}

// keyBytes returns what the terminal sends for a key, or "" for nothing.
func keyBytes(k wm.KeyPress, appCursor bool) string {
	if s, ok := actionBytes[k.Action]; ok {
		if appCursor && len(s) == 3 {
			s = strings.Replace(s, "[", "O", 1)
		}
		return s
	}
	if k.Char == 0 || mancini.IsMetaDown(k.Mods) {
		return ""
	}
	if mancini.IsControlDown(k.Mods) {
		switch c := k.Char; {
		case c >= 'a' && c <= 'z', c >= '@' && c <= '_':
			return string(rune(c & 0x1f))
		}
		return ""
	}
	return string(rune(k.Char))
}
