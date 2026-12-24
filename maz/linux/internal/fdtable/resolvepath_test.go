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

// TestResolveAt: the *at calls resolve against a directory fd or the cwd. An
// empty path is ENOENT, as on Linux.
func TestResolveAt(t *testing.T) {
	tbl := New()
	tbl.Cwd = "/work"
	tbl.Put(3, &Entry{Kind: KindDir, Path: "/dir"})
	tbl.Put(4, &Entry{Kind: KindFile, Path: "/file"})
	for _, c := range []struct {
		dirfd int32
		path  string
		want  string
		errno int64
	}{
		{AT_FDCWD, "a", "/work/a", 0},
		{3, "a", "/dir/a", 0},
		{9, "/abs", "/abs", 0},
		{AT_FDCWD, "", "", -2},
		{9, "a", "", -9},
		{4, "a", "", -20},
	} {
		if got, errno := tbl.ResolveAt(c.dirfd, c.path); got != c.want || errno != c.errno {
			t.Errorf("ResolveAt(%d, %q) = %q, %d, want %q, %d", c.dirfd, c.path, got, errno, c.want, c.errno)
		}
	}
}
