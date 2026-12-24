#!/bin/sh
# The mazlink smoke test, inside the container.
#
#   run-smoke.sh <dir>
#
# <dir> holds what the root Taskfile's mazlink-smoke-build made:
#
#   host-mazdl           the plugin host (smoke/host-mazdl)
#   plugin.maz           the plugin (smoke/plugin)
#   plugin-owncopy.maz   the same plugin linked with a policy that lacks
#                        internal/runtime/..., so that it carries its own
#                        copy: a broken input
#
# Nothing is built here. The script runs the host six times: once as the
# test proper, and five times on an input that one of the checks must
# refuse. A check that passes its broken input is a check that cannot
# fail, which is what this test used to be made of (MAZ-258).
#
# Every failure goes through fail(), which is the only place "[FAIL]" is
# printed and which sets the exit status. No step ends the script early,
# so one run shows every failure.
set -u

DIR="${1:?usage: run-smoke.sh <dir with host-mazdl, plugin.maz, plugin-owncopy.maz>}"
HOST="${DIR}/host-mazdl"
PLUGIN="${DIR}/plugin.maz"
BROKEN="${DIR}/plugin-owncopy.maz"
OUT="$(mktemp)"

FAILED=0
fail() {
    echo "    [FAIL] $*"
    FAILED=1
}
ok() {
    echo "    [OK] $*"
}

# run <command...>: runs it, keeps its output in $OUT and its status in
# $RC, and shows the first lines of the output.
run() {
    "$@" > "${OUT}" 2>&1
    RC=$?
    head -n 14 "${OUT}" | cut -c1-160 | sed 's/^/        | /'
    LINES="$(wc -l < "${OUT}")"
    if [ "${LINES}" -gt 14 ]; then
        echo "        | ... ($((LINES - 14)) more lines)"
    fi
}

# refused <what> <text>: the last run must have exited non-zero and said
# <text>. Failing for another reason does not count: the input would
# then not be testing the check it was made for.
refused() {
    if [ "${RC}" -eq 0 ]; then
        fail "$1: the host exited 0; this input must be refused"
    elif ! grep -q -F -- "$2" "${OUT}"; then
        fail "$1: the host exited ${RC}, but did not say \"$2\""
    else
        ok "$1: refused (exit ${RC}): $2"
    fi
}

echo "==> mazlink smoke: $(uname -m), ${DIR}"
for f in "${HOST}" "${PLUGIN}" "${BROKEN}"; do
    [ -f "${f}" ] || fail "missing ${f}"
done

echo
echo "==> 1. the host loads plugin.maz and runs it"
run "${HOST}" "${PLUGIN}"
if [ "${RC}" -eq 0 ]; then
    ok "host-mazdl exited 0"
else
    fail "host-mazdl exited ${RC}"
fi
for n in 1 2 3 4; do
    if grep -q "^mazlink smoke: exit${n} ok" "${OUT}"; then
        ok "exit${n}"
    else
        fail "the host did not print \"exit${n} ok\""
    fi
done

echo
echo "==> 2. broken input: a goroutine list without system goroutines"
echo "       (runtime.Stack, which is what the check used to count)"
run env MAZSMOKE_INJECT=own-stack "${HOST}" "${PLUGIN}"
refused "system-goroutine count" "runtime.forcegchelper appears 0 times, want exactly 1"

echo
echo "==> 3. broken input: a system goroutine twice in the list"
run env MAZSMOKE_INJECT=dup-sysgoroutine "${HOST}" "${PLUGIN}"
refused "system-goroutine count" "runtime.forcegchelper appears 2 times, want exactly 1"

echo
echo "==> 4. broken input: a plugin with its own copy of internal/runtime/..."
run "${HOST}" "${BROKEN}"
refused "mazdl.Open" "different host-package policy"

echo
echo "==> 5. broken input: a file that is not a plugin (the host itself)"
run "${HOST}" "${HOST}"
refused "mazdl.Open" "expected ET_DYN"

echo
echo "==> 6. broken input: a plugin whose runtime.GC is not the host's"
run env MAZSMOKE_INJECT=other-runtime "${HOST}" "${PLUGIN}"
refused "one runtime" "the plugin is bound to another runtime"

rm -f "${OUT}"
echo
if [ "${FAILED}" -eq 0 ]; then
    echo "==> SMOKE PASS"
    exit 0
fi
echo "==> SMOKE FAIL"
exit 1
