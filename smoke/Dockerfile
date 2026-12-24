# The mazlink smoke test's container: a Linux with glibc's dynamic loader
# at the path a Go executable names in PT_INTERP, and nothing else. The
# host and the plugin are built on the build machine by the root
# Taskfile (mazlink-smoke-build) and mounted in; this image only runs
# them. The smoke host needs no library, so no package is installed.
FROM debian:bookworm-slim
