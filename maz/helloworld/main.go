
// helloworld is the smallest example .maz: it writes one line to stdout with
// raw write syscalls and returns, after which its shepherd exits.
//
// It is on the disk image but is not started at boot. To start it, add this
// entry to config/startup.<arch>.toml:
//
//	[[shepherd]]
//	name = "helloworld"
//	path = "/helloworld.maz"
package main

import (
	"mazzy/mazarin/mazhost"
	"mazzy/mazarin/sys"
)

func init() { mazhost.PinEntry(MazarinMain, nil) }

// MazarinMain is the entry point called by the shepherd when this .maz is loaded.
// init registers it with mazhost.PinEntry, and the shepherd runs it.
//
//go:noinline
func MazarinMain() {
	// Use raw syscall writes to avoid fmt/os.Stdout (nil in .maz — init doesn't run)
	msg := []byte("hello world from .maz!\n")
	for _, ch := range msg {
		sys.RawWrite(1, ch)
	}
}

func main() {
	MazarinMain()
}
