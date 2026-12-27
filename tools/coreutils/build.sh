#!/bin/sh
# Build GNU coreutils for mazzy: the programs that the disk images have in /bin.
#
# Usage: tools/coreutils/build.sh arm64|amd64
#
# Writes build/coreutils-arm64/ or build/coreutils-amd64/, which the disk-arm64
# and disk-x86_64 tasks copy to /bin of the image. The programs are static: C
# library is musl.
#
#   arm64   compiled by gaston (https://github.com/iansmith/gaston), at the
#           commit below. GASTON=/path/to/gaston uses one that is there
#           already; it needs its musl sysroot beside it. On an x86-64
#           machine set AR and RANLIB to binutils for aarch64.
#   amd64   compiled by gcc, since gaston makes only arm64 programs. X86_CC
#           names the compiler; the default is x86_64-linux-gnu-gcc.
#
# It runs on Linux, arm64 or x86-64. On a Mac, use a container, from the root of
# this repository:
#
#   docker run --rm -v "$PWD":/mazzy -w /mazzy golang:1.26 \
#       sh tools/coreutils/build.sh arm64
#
# For amd64, install the compiler in the container first:
# apt-get update && apt-get install -y gcc-x86-64-linux-gnu
#
# Requires: curl, make, xz and a C compiler for the machine it runs on (for
# amd64 also X86_CC); go and git for arm64 unless GASTON is set.
set -eu

GASTON_COMMIT=04870e5ba8de94714d84133a55521242b38ab72b
COREUTILS=coreutils-9.5
COREUTILS_SHA256=cd328edeac92f6a665de9f323c93b712af1858bc2e0d88f3f7100469470a1b8a
MUSL=musl-1.2.5
MUSL_SHA256=a9a118bbe84d8764da0ea0d28b3ab3fae8477fc7e4085d90102b8596fc7c75e4

die() { echo "coreutils/build.sh: $*" >&2; exit 1; }

[ $# -eq 1 ] || die "usage: build.sh arm64|amd64"
ARCH=$1
case $ARCH in
arm64) HOST=aarch64-linux-musl MACHINE=AArch64 ;;
amd64) HOST=x86_64-linux-musl MACHINE=X86-64 ;;
*) die "unknown architecture $ARCH" ;;
esac
[ "$(uname -s)" = Linux ] || die "this needs Linux; the top of this file has a docker command"

ROOT=$(cd "$(dirname "$0")/../.." && pwd)
DL=$ROOT/build/dl
OUT=$ROOT/build/coreutils-$ARCH
JOBS=$(nproc)
mkdir -p "$DL"
WS=$(mktemp -d "${TMPDIR:-/tmp}/mazzy-coreutils.XXXXXX")
trap 'rm -rf "$WS"' EXIT
trap 'exit 1' HUP INT TERM

fetch() { # fetch FILE SHA256 URL...
	file=$DL/$1 sum=$2
	shift 2
	for url; do
		echo "$sum  $file" | sha256sum -c - >/dev/null 2>&1 && return
		curl -fsSL --connect-timeout 20 -o "$file" "$url" || echo "cannot download $url" >&2
	done
	echo "$sum  $file" | sha256sum -c - >/dev/null 2>&1 || die "cannot get $file with the checksum $sum"
}

run() { # run LOG COMMAND...: show the output only when it fails
	log=$WS/$1.log
	shift
	"$@" >"$log" 2>&1 || { tail -40 "$log" >&2; die "failed: $*"; }
}

fetch $COREUTILS.tar.xz $COREUTILS_SHA256 \
	https://ftp.gnu.org/gnu/coreutils/$COREUTILS.tar.xz \
	https://mirrors.kernel.org/gnu/coreutils/$COREUTILS.tar.xz

if [ "$ARCH" = arm64 ]; then
	if [ -z "${GASTON:-}" ]; then
		echo "building gaston $GASTON_COMMIT"
		git clone -q https://github.com/iansmith/gaston "$WS/gaston"
		cd "$WS/gaston"
		git checkout -q $GASTON_COMMIT
		run musl sh third-party/musl/fetch.sh
		run gaston go build -o build/gaston .
		run sysroot go run ./cmd/muslbuild -install build/musl-sysroot
		GASTON=$WS/gaston/build/gaston
	fi
	CC="$GASTON -musl"
else
	X86_CC=${X86_CC:-x86_64-linux-gnu-gcc}
	command -v "$X86_CC" >/dev/null || die "no $X86_CC; set X86_CC to a gcc for x86-64"
	AR=$("$X86_CC" -print-prog-name=ar) RANLIB=$("$X86_CC" -print-prog-name=ranlib)
	fetch $MUSL.tar.gz $MUSL_SHA256 https://musl.libc.org/releases/$MUSL.tar.gz
	echo "building $MUSL"
	tar -xzf "$DL/$MUSL.tar.gz" -C "$WS"
	cd "$WS/$MUSL"
	run musl-configure env CC="$X86_CC" ./configure --target=x86_64-linux-musl \
		--prefix="$WS/musl" --syslibdir="$WS/musl/lib" --disable-shared --enable-wrapper=gcc
	run musl-make make -j"$JOBS" AR="$AR" RANLIB="$RANLIB" install
	CC="$WS/musl/bin/musl-gcc -static"
fi

echo "building $COREUTILS for $ARCH"
tar -xJf "$DL/$COREUTILS.tar.xz" -C "$WS"
cd "$WS/$COREUTILS"
# Root is not special to configure in a container. stdbuf works through a shared
# library that it has the dynamic linker load, and these programs are static.
run configure env CC="$CC" CFLAGS=-O2 AR="${AR:-ar}" RANLIB="${RANLIB:-ranlib}" FORCE_UNSAFE_CONFIGURE=1 \
	./configure --host=$HOST --prefix=/ --disable-nls \
	--enable-install-program=arch,hostname --enable-no-install-program=stdbuf
run make make -j"$JOBS"
run install make install-exec DESTDIR="$WS/image"

rm -rf "$OUT"
mkdir -p "$OUT"
for f in "$WS"/image/bin/*; do
	readelf -hW "$f" | grep -q "$MACHINE" || die "$f is not a program for $MACHINE"
	if readelf -lW "$f" | grep -q INTERP; then die "$f is not static"; fi
	cp "$f" "$OUT/"
	chmod 755 "$OUT/${f##*/}"
done
echo "$(ls "$OUT" | wc -l) programs in $OUT ($(du -sh "$OUT" | cut -f1))"
