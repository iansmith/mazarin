// Package hostpkg is a fixture host-resident package: the tests add it
// to the dlopen policy, so the fixture host carries its code and the
// fixture plugins import it.
package hostpkg

// Record is the type whose layout the "changed host package" test
// changes (see ../hostpkg_changed.go.txt).
type Record struct {
	ID int
}

// Count is package state that must exist once, in the host.
var Count int

// Touch reads a Record by layout, so a plugin compiled against a
// different Record would read the wrong memory.
func Touch(r *Record) int {
	Count++
	return r.ID
}
