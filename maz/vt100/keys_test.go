package main

import (
	"testing"

	"mazzy/shared/hid"
	"mazzy/shared/wm"
)

func TestKeyBytes(t *testing.T) {
	for _, c := range []struct {
		key  wm.KeyPress
		app  bool
		want string
	}{
		{wm.KeyPress{Char: 'a'}, false, "a"},
		{wm.KeyPress{Char: 'é'}, false, "é"},
		{wm.KeyPress{Char: 'c', Mods: hid.ModLCtrl}, false, ctrlC},
		{wm.KeyPress{Char: 's', Mods: hid.ModRCtrl}, false, xoff},
		{wm.KeyPress{Char: '1', Mods: hid.ModLCtrl}, false, ""},
		{wm.KeyPress{Char: 'c', Mods: hid.ModLMeta}, false, ""},
		{wm.KeyPress{Action: wm.ActionUp}, false, "\x1b[A"},
		{wm.KeyPress{Action: wm.ActionUp}, true, "\x1bOA"},
		{wm.KeyPress{Action: wm.ActionDelete}, true, "\x1b[3~"},
		{wm.KeyPress{Action: wm.ActionScrollLock}, false, noScroll},
		{wm.KeyPress{Action: wm.ActionF1}, false, ""},
	} {
		if got := keyBytes(c.key, c.app); got != c.want {
			t.Errorf("%+v sends %q, want %q", c.key, got, c.want)
		}
	}
}
