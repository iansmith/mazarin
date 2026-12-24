package fdtable

import "mazzy/shared/linuxabi"

// StdioRedirectMask computes a child's per-process stdio redirect mask
// (MAZ-149, bit assignments linuxabi.StdioRedirectFd1/Fd2) from the table the
// child will get. It does not change the table.
//
// A bit is set when the fd is anything other than its console kind (KindStdout
// for fd 1, KindStderr for fd 2), closed included: a write to a closed fd must
// take the delegate path so the shepherd can reply EBADF instead of the console
// fast path printing it. An fd with Cloexec set counts as closed, because
// CloseCloexecFDs closes it at exec, before the child's first write.
func (t *Table) StdioRedirectMask() uint8 {
	isConsole := func(fd int, console Kind) bool {
		e := t.Get(fd)
		return e != nil && e.Kind == console && !e.Cloexec
	}
	var mask uint8
	if !isConsole(1, KindStdout) {
		mask |= linuxabi.StdioRedirectFd1
	}
	if !isConsole(2, KindStderr) {
		mask |= linuxabi.StdioRedirectFd2
	}
	return mask
}
