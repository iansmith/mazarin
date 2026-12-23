// Fixture: a plugin host. The tests link it with -dlopen-host-exports
// and read its symbol table the way the kernel does for a real shepherd.
package main

import (
	"mazzy/mazarin/mazdl/testdata/hostpkg"
	"mazzy/mazarin/mazhost"
)

func main() {
	mazhost.PinEntry(main, nil)
	hostpkg.Touch(&hostpkg.Record{})
}
