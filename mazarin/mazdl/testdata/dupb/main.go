// Fixture: one of two plugins that both carry package dupshared.
package main

import (
	"mazzy/mazarin/mazdl/testdata/dupshared"
	"mazzy/mazarin/mazhost"
	"mazzy/mazarin/sys"
)

func init() { mazhost.PinEntry(MazarinMain, nil) }

// Sink keeps the result reachable.
var Sink uint64

// MazarinMain is the entry point mazhost looks up after loading.
//
//go:noinline
func MazarinMain() {
	Sink = dupshared.Marker[0]
	sys.RawWrite(1, 'b')
}

func main() {}
