// Package dupshared is linked into two fixture plugins, so both export
// a symbol with the same name: dupshared.Marker.
package dupshared

// Marker is referenced from each plugin's main package, which puts it
// in each plugin's export table.
var Marker = [4]uint64{1, 2, 3, 4}
