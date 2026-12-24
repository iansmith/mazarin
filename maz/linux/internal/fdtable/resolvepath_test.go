package fdtable

import "testing"

// TestResolvePath: absolute paths pass through; relative ones resolve against
// the table's cwd; an empty path stays empty. execve and chdir use it.
func TestResolvePath(t *testing.T) {
	for _, c := range []struct{ path, cwd, want string }{
		{"/go/pkg/tool/linux_arm64/compile", "/work", "/go/pkg/tool/linux_arm64/compile"},
		{"a.out", "/work", "/work/a.out"},
		{"a.out", "/", "/a.out"},
		{"../bin/ls", "/work/sub", "/work/bin/ls"},
		{"", "/work", ""},
	} {
		tbl := New()
		tbl.Cwd = c.cwd
		if got := tbl.ResolvePath(c.path); got != c.want {
			t.Errorf("ResolvePath(%q) with cwd %q = %q, want %q", c.path, c.cwd, got, c.want)
		}
	}
}
