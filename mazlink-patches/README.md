# mazlink-patches

Source overlays for `mazlink`, our patched copy of `cmd/link`, and `mazgo`,
our patched copy of `cmd/go`. Together they build Go plugins (`.maz`) with the
internal linker, without cgo or an external linker.

## Layout

Files under `cmd/` mirror `$GOROOT/src/`. For example

    mazlink-patches/cmd/link/internal/ld/config.go

overlays

    $GOROOT/src/cmd/link/internal/ld/config.go

`ld/mazdl.go` has no stock counterpart: the overlay adds it. `policy/` is not
overlaid; it holds the list of host-resident packages that the linker reads at
link time.

## Build

The root Taskfile targets `mazlink-build` and `mazgo-build` run
`gen-overlay -type mazlink` to write `build/mazlink-overlay.json`, then
`go build -overlay=...` into `bin/mazlink` and `bin/mazgo`. Both are rebuilt
when a `.go` or `.txt` file in this tree changes.

## What the patches do

- `-buildmode=plugin` works with `-linkmode=internal`, and `mazgo` no longer
  pulls in `runtime/cgo` for it.
- `-dlopen-host-packages=<policy>` makes a plugin: functions and writable
  variables of the listed packages become imports, resolved against the host
  when the plugin is loaded.
- `-dlopen-host-exports=<policy>` makes a host: the listed packages are
  exported for plugins to bind against.
- A plugin gets an `.init_array` entry that registers its moduledata, and the
  dynamic relocations `mazarin/mazdl` applies.
- Host and plugin both carry an ABI stamp, which `mazdl` compares before it
  binds a plugin.

The targets are linux/arm64 and linux/amd64.
