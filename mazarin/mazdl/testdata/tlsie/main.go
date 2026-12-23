// Fixture (arm64 only): a plugin whose assembly reads the thread-local
// slot runtime.tls_g. Assembled with -shared that is an initial-exec
// TLS access (R_ARM64_TLS_IE), which in a shared object needs a
// load-time TLS relocation. mazdl has none, so mazlink must refuse it.
package main

import (
	"mazzy/mazarin/mazhost"
	"mazzy/mazarin/sys"
)

func init() { mazhost.PinEntry(MazarinMain, nil) }

// Sink keeps the result reachable.
var Sink uintptr

func tlsOffset() uintptr

// MazarinMain is the entry point mazhost looks up after loading.
//
//go:noinline
func MazarinMain() {
	Sink = tlsOffset()
	sys.RawWrite(1, 't')
}

func main() {}
