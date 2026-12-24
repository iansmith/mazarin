package ksyscall

// Mazzy ErrorCode values — must stay in sync with mazarin/error/codes.go.
// These are returned directly as syscall results (not negative errno).
const (
	errNullPointer     uint32 = 0x1003
	errInvalidFilename uint32 = 0x1004
	errInvalidELF      uint32 = 0x1007
	errWrongArch       uint32 = 0x1008
	errNoSpace         uint32 = 0x100B
)
