---
layout: default
title: Quick Start
---

# Quick Start

A short admission first: in practice, mazarin is tested almost
exclusively on **ARM64 macOS with QEMU and the HVF accelerator turned
on**. The kernel and the build system support x86_64 too (boot, build,
and run all work), but the ARM64-on-Apple-Silicon-with-HVF path is the
one that gets exercised every day. If you are on that platform, you
should have no trouble. If you are not, you should still be able to
follow along, but expect a few rough edges that we have not seen.

## Prerequisites

Two tools:

- **Go 1.26.4 or later** ([go.dev/dl](https://go.dev/dl/)). This is a
  hard floor, not a suggestion: mazarin's runtime overlays are rebased
  onto the 1.26.4 runtime sources, and an older toolchain fails at
  kernel link time.
- **QEMU 10.2 or later**, with `qemu-system-aarch64`. On macOS:
  `brew install qemu`.

Use a **stock** Go toolchain. mazarin does not want a patched `GOROOT`
-- every runtime customization lives in `runtime-patches/` and is
applied through overlay manifests at build time.

That is it. No make, no bash, no shell scripts -- the entire build
runs through `go tool`. Every utility the build needs (echo, mkdir,
rm, mkext2, the task runner itself) is a Go program declared as a tool
dependency in `go.mod`. You never have to install a separate package
manager or scripting language.

## Get the source

mazarin is split across two repositories that live as siblings inside
a parent directory called `mazos`:

```bash
mkdir mazos
cd mazos
git clone git@github.com:iansmith/mazarin.git mazzy
git clone git@github.com:iansmith/louis14.git
```

You should now have:

```
mazos/
  mazzy/     ← kernel, bootloader, shepherds, build system
  louis14/   ← fonts, HTML/CSS rendering, and supporting assets
```

The build looks for `louis14` as a sibling of the `mazzy` checkout
(`../louis14`), so as long as both repos are inside `mazos/` you do
not need to set anything else.

All commands below should be run from inside `mazos/mazzy`.

## Environment

Three required variables, plus one more if you want to run x86_64:

| Variable | Purpose |
|----------|---------|
| `GOTOOLCHAIN` | Must be `auto`. Tells Go to select the right toolchain version. |
| `GO` | Path to a stock Go 1.26.4+ binary. |
| `QEMU` | Path to `qemu-system-aarch64` (>= 10.2). |
| `QEMU_X86_64` | Path to `qemu-system-x86_64`. Only needed for the x86_64 targets. |

On macOS with Homebrew, the typical values are:

```bash
export GOTOOLCHAIN=auto
export GO=/opt/homebrew/bin/go
export QEMU=/opt/homebrew/Cellar/qemu/10.2.0/bin/qemu-system-aarch64
export QEMU_X86_64=/opt/homebrew/Cellar/qemu/10.2.0/bin/qemu-system-x86_64
```

You do **not** need to set `GOEXPERIMENT`, build tags, `CGO_ENABLED`,
or `GOARCH` by hand. The Taskfile sets all of them, which is also why
you should never invoke `go build` or `go test` on this tree directly
-- a bare `go build` skips the overlay generation and the userspace
build flags, and reports errors that are not real.

To confirm the environment before you build anything:

```bash
$GO tool task check-env
```

It checks `GOTOOLCHAIN`, both tool versions, and the kernel load
address, and prints `Environment check passed`.

## Build and run

Build everything -- bootloader, kernel, all shepherds, and the disk
image:

```bash
$GO tool task
```

The first build is slow: it builds `mazlink` and `mazgo` (mazarin's
patched linker and `go` driver) from overlayed Go toolchain sources
before it can build a single shepherd. Later builds are incremental.

Run mazarin under QEMU with HVF acceleration (ARM64 macOS, the
recommended path):

```bash
TIMEOUT=0 $GO tool task run-arm64-hvf
```

**`TIMEOUT` matters.** The run targets exist mainly to support
automated boot tests, so they default to killing QEMU after **5
seconds** and dumping the serial log. `TIMEOUT=0` means "run until I
stop it", which is what you want when you are actually driving the
system. Any other number is a boot-and-quit in that many seconds.

After QEMU stops, the run targets grade the boot with `go tool
boot-grade`: the task exits non-zero if any line of the serial log
holds the word `FAIL` or reports a crash (a Go `panic: ` or `fatal
error: ` line, the word `PANIC` or `FATAL`, or one of the kernel's death
reports listed at the top of `cmd/boot-grade/main.go`), or if a PASS line listed
in `config/boot-markers.<arch>.txt` is missing. The default 5 seconds is
too short for the boot tests to finish, so a 5-second run always
grades as failed; use `TIMEOUT=45` with `run-arm64-hvf` (more on a
busy host) for a real grade. `run-arm64` and `run-x86_64` emulate the
CPU and need far longer. Measured on a Linux host that emulates both,
with five boots running at once: the last ARM64 test line came 105 to
155 s after QEMU started and the last x86_64 one after 180 to 210 s, so
`TIMEOUT=240` and `TIMEOUT=300`. (`TIMEOUT=100` was enough for
`run-x86_64` on a Mac when the x86_64 image held one test program; it
now holds the same ones as ARM64, and that has not been timed on a Mac.)
On x86_64 the real grade is a failing one today, for two kernel gaps
that `config/boot-markers.amd64.txt` describes: forkexectest's fork/exec
stages fail with "function not implemented" (MAZ-157), and two
`[fpregs]` cases fail because the x86_64 kernel does not save MXCSR.
A `TIMEOUT=0` run is not graded: it ends when you stop it, not when the
tests are done, and the task says so in its last line.

A test stage that waits for something that never comes prints
`[<tag>] FAIL <stage> timed out after N s` and the tests after it still
run. The limits are sized for emulated boots (60 s and more), so in a
`TIMEOUT=45` run a hang shows as a missing PASS line first.

**No default boot calls a paid service.** One test program does:
`sophie` asks the Anthropic API one question per boot. It is on the disk
image but is launched only when the image is built with `EXTERNAL=1`,
which appends `config/startup-external.toml` to the image's startup
list:

```bash
EXTERNAL=1 $GO tool task all                       # build both images with sophie launched
EXTERNAL=1 TIMEOUT=45 $GO tool task run-arm64-hvf  # the same for one run
$GO tool task all                                  # back to the default: the images are rebuilt without it
```

`sophie` needs the key file
`sophie/secrets/anthropic/claude-api-key.toml`, which is not in the
repository; without it an `EXTERNAL=1` boot prints `[sophie] SKIP`. It
has no line in `config/boot-markers.<arch>.txt`, so its PASS is not
required, but its `FAIL` line fails the boot like any other.

A QEMU window opens, shows the UEFI splash, then mazarin's kernel
boots and rachel (the window manager) starts compositing application
windows. Within a few seconds the mail app comes up -- a real message
list over maildb and fti -- and you can click, focus and drag windows
with the mouse. Several boot-time self-tests run in the background and
write `PASS` lines into the serial log as they go.

If you are not on Apple Silicon, use one of:

```bash
TIMEOUT=0 $GO tool task run-arm64        # software-emulated ARM64 (TCG)
TIMEOUT=0 $GO tool task run-x86_64       # x86_64
```

Be warned that `run-arm64` under TCG is roughly **100x slower** than
HVF -- fine for a single boot, impossible for interactive use. The
x86_64 target is accelerated only if the host can accelerate it, which
an Apple Silicon Mac cannot: running x86_64 at speed needs an x86_64
Linux host with KVM.

Run `$GO tool task --list` to see every available task.

## Reading the serial log

Serial output goes to a file in `/tmp`
(`/tmp/diplomat-arm64-serial.log` for ARM64,
`/tmp/diplomat-serial.log` for x86_64). Do **not** read it with `cat`,
`tail`, or a text editor -- a runaway loop in the kernel can produce
lines with millions of characters that will hang or crash most tools.
Use the shipped safe reader:

```bash
$GO tool safe-serial-read /tmp/diplomat-arm64-serial.log
```

Or page through the most recent log with:

```bash
$GO tool task show
```

## Stop

```bash
$GO tool task stop-arm64     # or: stop-x86_64
```

Sends a `quit` to that architecture's QEMU monitor over TCP (port 4446
for ARM64, 4445 for x86_64). Safe to run even when nothing is running.

You can also talk to a live VM's QEMU monitor directly on that port:

```bash
echo "info registers" | nc 127.0.0.1 4446
```

## Where to next

- Read the [news](news.md) for what is in the system right now.
- Read the [Mancini API reference](mancini/index.md) for the UI
  toolkit.
- Browse the source on [GitHub](https://github.com/iansmith/mazarin).
