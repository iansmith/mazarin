// Package execve holds the host-testable part of the linux shepherd's execve
// handling (MAZ-79): target-path resolution. maz/linux is `package main` (a
// shepherd binary), which cannot be tested on the host.
package execve

import "path"

// ResolvePath resolves a target path for execve. An absolute path (leading
// '/') is cleaned and returned (cmd/go hands absolute tool paths — design
// doc §1). A relative path is joined onto cwd and cleaned. There is no $PATH
// search in v1. Uses stdlib "path" (Linux "/"-separated targets), NOT
// path/filepath.
func ResolvePath(p, cwd string) string {
	if len(p) > 0 && p[0] == '/' {
		return path.Clean(p)
	}
	return path.Clean(cwd + "/" + p)
}
