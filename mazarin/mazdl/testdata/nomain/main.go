// Fixture: plain with its entry point under another name. The plugin
// still exports a function, but mazhost cannot start it, so mazlink
// must refuse to link it.
package main

import (
	"mazzy/mazarin/mazhost"
	"mazzy/mazarin/sys"
)

func init() { mazhost.PinEntry(Hello, nil) }

// Hello is plain's MazarinMain under another name.
//
//go:noinline
func Hello() { sys.RawWrite(1, 'n') }

func main() {}
