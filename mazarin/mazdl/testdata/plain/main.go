// Fixture: a small plugin mazlink accepts, shaped like maz/helloworld.
// It is the control for the fixtures beside it, which each differ from
// it in one way.
//
// Like every fixture plugin it pins its entry point and makes one
// system call. A plugin that uses nothing from the host does not link
// at all today (mazlink fails in DWARF generation), and no real .maz is
// that empty.
package main

import (
	"mazzy/mazarin/mazhost"
	"mazzy/mazarin/sys"
)

func init() { mazhost.PinEntry(MazarinMain, nil) }

// MazarinMain is the entry point mazhost looks up after loading.
//
//go:noinline
func MazarinMain() { sys.RawWrite(1, 'p') }

func main() {}
