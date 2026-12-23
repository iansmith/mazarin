//go:build (darwin && arm64) || (linux && !mazhost)

package mazdl

import (
	"strings"
	"testing"
)

var linkArches = []string{"arm64", "amd64"}

// A plugin that mazhost could not start must not link. mazhost looks
// up MazarinMain right after loading (mazhost/load.go), so a .maz
// without it is only found out at boot.
func TestPluginWithoutMazarinMainIsRefusedAtLink(t *testing.T) {
	mt := tools(t)
	for _, arch := range linkArches {
		t.Run(arch, func(t *testing.T) {
			dir := t.TempDir()
			mt.mustLink(t, dir, link{arch: arch, pkg: "plain"})
			_, log, err := mt.run(t, dir, link{arch: arch, pkg: "nomain"})
			if err == nil {
				t.Fatalf("a plugin without MazarinMain linked; want mazlink to refuse it")
			}
			if !strings.Contains(log, "MazarinMain") {
				t.Fatalf("link failed, but not because of MazarinMain:\n%s", log)
			}
		})
	}
}
