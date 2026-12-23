// Package mazhost: see load.go for the package overview.
//
// # Build Tag: mazhost
//
// Only wait.go needs the "mazhost" build tag (it reaches the kernel
// through mazarin/sys); load.go and pin.go build without it, as load.go
// explains.
//
// Everything that takes part in plugin loading is built with
// -tags mazhost: the two plugin hosts (shepherd.elf and net.elf) and
// every .maz plugin. The plugins need it even though mazhost's code
// stays in the host, because a plugin is compiled against this
// package's export data and mazdl refuses a plugin whose view of a
// host-resident package differs from the host's (mazarin/mazdl/abi.go).
// The root Taskfile's MAZ_ABI_FLAGS carries the tag and the overlay for
// the plugin builds.
//
// Standalone ELF shepherds that load no .maz (fs.elf) do not import
// this package. A plain host build (go build ./mazarin/...) skips
// wait.go.
package mazhost
