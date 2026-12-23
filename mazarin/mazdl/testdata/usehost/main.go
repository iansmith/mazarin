// Fixture: a plugin that uses the fixture host package.
package main

import (
	"mazzy/mazarin/mazdl/testdata/hostpkg"
	"mazzy/mazarin/mazhost"
	"mazzy/mazarin/sys"
)

func init() { mazhost.PinEntry(MazarinMain, nil) }

// Sink keeps the result reachable.
var Sink int

// MazarinMain is the entry point mazhost looks up after loading.
//
//go:noinline
func MazarinMain() {
	Sink = hostpkg.Touch(&hostpkg.Record{ID: 7})
	sys.RawWrite(1, 'u')
}

func main() {}
