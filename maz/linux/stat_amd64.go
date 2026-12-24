//go:build amd64

package main

import "encoding/binary"

// fillModeStatBuf writes a stat struct that has only a mode, for fds that are
// not files.
// x86_64 layout: st_mode at offset 24 (uint32), after st_nlink (uint64 at offset 16).
func fillModeStatBuf(buf []byte, mode uint32) {
	for i := range buf[:128] {
		buf[i] = 0
	}
	le := binary.LittleEndian
	le.PutUint32(buf[24:], mode)
}
