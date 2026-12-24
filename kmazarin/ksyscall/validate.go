package ksyscall

import "mazzy/kmazarin/kmem"

// readNullTerminatedString reads a null-terminated string from userspace memory.
// Used to read filename arguments from userspace.
// Returns empty string if ptr is null or memory is not accessible.
//
//go:nosplit
func readNullTerminatedString(ptr uintptr) string {
	if ptr == 0 {
		return ""
	}
	maxLen := 256
	buf := make([]byte, 0, maxLen)
	for i := 0; i < maxLen; i++ {
		b, ok := kmem.ReadUserByte(ptr + uintptr(i))
		if !ok {
			return "" // Memory not readable
		}
		if b == 0 {
			break
		}
		buf = append(buf, b)
	}
	return string(buf)
}
