// Fixture: a plugin whose assembly takes the address of a host symbol.
// Built normally (-dynlink) the reference goes through the GOT and
// links. Built with -asmflags=-dynlink=false it becomes a direct
// relocation against a symbol the plugin does not contain, which no
// dynamic relocation can express, so mazlink must refuse it.
package main

import (
	"mazzy/mazarin/mazhost"
	"mazzy/mazarin/sys"
)

func init() { mazhost.PinEntry(MazarinMain, nil) }

// Sink keeps the result reachable.
var Sink uintptr

func hostAddr() uintptr

// MazarinMain is the entry point mazhost looks up after loading.
//
//go:noinline
func MazarinMain() {
	Sink = hostAddr()
	sys.RawWrite(1, 'b')
}

func main() {}
