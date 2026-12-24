// Command importaudit checks built .maz plugins against the plugin host
// that loads them, and fails the build when the host could not load one.
// It runs before each disk image is made (root Taskfile, disk-arm64 and
// disk-x86_64), on the files that go onto the disk.
//
// For each plugin it reports, with the file and the symbol:
//
//   - an import the host does not define, or any other reason mazdl
//     would refuse the plugin when it binds it (shared/importcheck);
//   - a function of a host-resident package that the plugin defines
//     itself: a second copy of the runtime, or of a package with state.
//
// Without it, either mistake shows only when the plugin is opened at
// boot, and only if that boot happens to start the plugin.
package main

import (
	"flag"
	"fmt"
	"os"

	"mazzy/shared/importcheck"
)

// maxShown bounds what is printed for one plugin. A plugin with its own
// runtime defines thousands of host functions; the first few say it.
const maxShown = 12

func main() {
	hostPath := flag.String("host", "", "the plugin host ELF that loads the plugins (shepherd.elf, net.elf)")
	policyPath := flag.String("policy", "", "the host-packages policy file the host and plugins were linked with")
	flag.Usage = func() {
		fmt.Fprintln(os.Stderr, "usage: importaudit -host <host.elf> -policy <policy.txt> <plugin.maz> [<plugin.maz> ...]")
	}
	flag.Parse()
	if *hostPath == "" || *policyPath == "" || flag.NArg() == 0 {
		flag.Usage()
		os.Exit(2)
	}
	host, err := importcheck.ReadHost(*hostPath)
	if err != nil {
		fmt.Fprintf(os.Stderr, "importaudit: %v\n", err)
		os.Exit(1)
	}
	policy, err := importcheck.ReadPolicy(*policyPath)
	if err != nil {
		fmt.Fprintf(os.Stderr, "importaudit: %v\n", err)
		os.Exit(1)
	}

	failed := false
	for _, plugin := range flag.Args() {
		found, err := host.Check(plugin)
		if err == nil {
			var own []importcheck.Finding
			own, err = policy.OwnCopies(plugin)
			found = append(found, own...)
		}
		if err != nil {
			fmt.Fprintf(os.Stderr, "importaudit: %v\n", err)
			failed = true
			continue
		}
		for i, f := range found {
			if i == maxShown {
				fmt.Fprintf(os.Stderr, "importaudit: %s: ... and %d more\n", plugin, len(found)-maxShown)
				break
			}
			fmt.Fprintf(os.Stderr, "importaudit: %s\n", f)
		}
		failed = failed || len(found) > 0
	}
	if failed {
		fmt.Fprintf(os.Stderr, "importaudit: FAIL: host %s could not load every plugin above\n", *hostPath)
		os.Exit(1)
	}
	fmt.Printf("importaudit: %d plugin(s) load into %s\n", flag.NArg(), *hostPath)
}
