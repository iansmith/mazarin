//go:build arm64

package main

import "encoding/binary"

// fillModeStatBuf writes a stat struct that has only a mode, for fds that are
// not files.
// ARM64 layout: st_mode at offset 16 (uint32).
func fillModeStatBuf(buf []byte, mode uint32) {
	for i := range buf[:128] {
		buf[i] = 0
	}
	le := binary.LittleEndian
	le.PutUint32(buf[16:], mode)
}
