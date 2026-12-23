// Command mazgo-toolexec is a Go `-toolexec` wrapper that substitutes a
// caller-supplied mazlink binary for the stock `link` tool. All other tool
// invocations (compile, asm, cgo, etc.) pass through unchanged.
//
// Usage:
//
//	go build -toolexec="/path/to/mazgo-toolexec /path/to/mazlink -policy=/path/to/policy.txt" ...
//
// The -toolexec mechanism is documented in `go help build`: the named
// command is invoked as
//
//	<cmd> <tool> <tool-args...>
//
// for every tool the `go` driver would run. We inspect <tool>; if it's
// link (by basename), we replace it with the mazlink path and exec. Every
// other tool is exec'd unchanged.
//
// -policy names the host-packages policy file that the same build passes
// to the linker as -dlopen-host-packages or -dlopen-host-exports. The
// wrapper needs it because it answers `link -V=full`, where no linker
// flag is visible; see linkVersionLine.
//
// The wrapper is its own standalone binary (not a `go tool`) so that it can
// be invoked as a single exec with no `go tool` wrapping overhead.
package main

import (
	"crypto/sha256"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
)

const usage = "usage: mazgo-toolexec <mazlink-path> -policy=<host-packages-policy-file> <tool> [args...]"

// fileHash returns the first 8 bytes of the file's SHA-256, in hex.
func fileHash(path string) (string, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256(data)
	return fmt.Sprintf("%x", sum[:8]), nil
}

// linkVersionLine answers `link -V=full` on mazlink's behalf. cmd/go uses
// that line as the link tool's action-cache ID, and for a release version
// string ("link version go1.26.4") it takes the line verbatim. Two things
// decide what a link produces without being visible to cmd/go, so a
// content hash of each is appended as an extra field (cmd/go accepts
// trailing fields on a release line and caches on the whole line):
//
//   - the mazlink binary. Without it two mazlink builds look the same and
//     go reuses .maz outputs linked by a stale mazlink.
//   - the host-packages policy file. cmd/go sees it only as a path inside
//     -ldflags and hashes that string, not the file, so without it an
//     edited policy reuses every cached host and plugin link (MAZ-256).
//
// A policy file that cannot be read is an error: an empty hash would be a
// valid-looking ID that never changes.
func linkVersionLine(mazlink, policy, argv0 string) (string, error) {
	// mazlink's own stderr goes to ours: cmd/go prints it with the failure,
	// and "exit status 2" alone does not say why mazlink would not start.
	cmd := exec.Command(mazlink, "-V=full")
	cmd.Stderr = os.Stderr
	out, err := cmd.Output()
	if err != nil {
		return "", fmt.Errorf("%s -V=full: %v", mazlink, err)
	}
	mazlinkHash, err := fileHash(mazlink)
	if err != nil {
		return "", fmt.Errorf("hashing mazlink: %v", err)
	}
	policyHash, err := fileHash(policy)
	if err != nil {
		return "", fmt.Errorf("hashing the host-packages policy: %v", err)
	}
	line := strings.TrimSpace(string(out))
	// mazlink prints "<its argv0 basename> version ..."; rewrite the tool
	// name to match what cmd/go expects ("link").
	if i := strings.Index(line, " version "); i >= 0 {
		line = filepath.Base(argv0) + line[i:]
	}
	return fmt.Sprintf("%s mazlink:%s policy:%s", line, mazlinkHash, policyHash), nil
}

// checkLinkPolicy refuses a link whose -dlopen-host-packages or
// -dlopen-host-exports flag names a file other than the wrapper's
// -policy. The two are separate arguments of one build command; if they
// differ, the hash in the tool ID is of a file the linker does not read.
func checkLinkPolicy(policy string, linkArgs []string) error {
	for i, arg := range linkArgs {
		if !strings.HasPrefix(arg, "-") {
			continue
		}
		name, value, hasValue := strings.Cut(strings.TrimLeft(arg, "-"), "=")
		if name != "dlopen-host-packages" && name != "dlopen-host-exports" {
			continue
		}
		if !hasValue && i+1 < len(linkArgs) {
			value = linkArgs[i+1]
		}
		if value != policy {
			return fmt.Errorf("the linker is given policy file %q (-%s) but the wrapper was given -policy=%q; they must be the same path", value, name, policy)
		}
	}
	return nil
}

func fail(code int, msg string) {
	fmt.Fprintln(os.Stderr, "mazgo-toolexec: "+msg)
	os.Exit(code)
}

func main() {
	if len(os.Args) < 4 || !strings.HasPrefix(os.Args[2], "-policy=") || os.Args[2] == "-policy=" {
		fail(2, usage)
	}
	mazlink := os.Args[1]
	policy := strings.TrimPrefix(os.Args[2], "-policy=")
	tool := os.Args[3]
	rest := os.Args[4:]
	isLink := filepath.Base(tool) == "link"

	if isLink && len(rest) == 1 && rest[0] == "-V=full" {
		line, err := linkVersionLine(mazlink, policy, tool)
		if err != nil {
			fail(1, err.Error())
		}
		fmt.Println(line)
		os.Exit(0)
	}

	target := tool
	// Preserve the original tool name as argv[0] even when we're redirecting
	// to mazlink. cmd/go parses `link -V=full` output as
	//   "<argv0> version <goversion> ..."
	// so if argv[0] is literally "/path/to/mazlink" the version line reads
	// "mazlink version ..." and cmd/go refuses it. Keeping argv[0] = tool
	// ("/.../link") makes the output parseable. mazlink's own logs pick
	// up argv[0] for identification — acceptable side effect.
	argv0 := tool
	if isLink {
		if err := checkLinkPolicy(policy, rest); err != nil {
			fail(1, err.Error())
		}
		target = mazlink
	}
	argv := append([]string{argv0}, rest...)
	if err := syscall.Exec(target, argv, os.Environ()); err != nil {
		fail(1, fmt.Sprintf("exec %s: %v", target, err))
	}
}
