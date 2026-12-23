# GO_VERSION comes from the mazlink-smoke-image tasks in the root Taskfile:
# the version of the Go that built the mazlink and mazgo under test. It has
# no default on purpose, so a bare `docker build smoke` fails instead of
# building an image whose Go the tools refuse.
ARG GO_VERSION
FROM golang:${GO_VERSION}-alpine

# gcc + musl-dev: needed to build the host program, which imports "plugin"
# (stdlib plugin package uses dlopen via cgo). binutils-gold because Go's
# link driver invokes `gcc -fuse-ld=gold` when linking cgo binaries.
RUN apk add --no-cache gcc musl-dev binutils-gold file

# No default command — the harness invokes a one-shot shell script.
