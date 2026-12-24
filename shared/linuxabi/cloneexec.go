// Package linuxabi holds Linux-ABI value types and caps that must be shared
// VERBATIM between the kernel (kmazarin/proc) and the linux shepherd
// (maz/linux). It is a pure-leaf package: it imports nothing from mazzy, so
// both the kernel and userspace sides can depend on it without an import
// cycle (shared/ never imports kmazarin/).
//
// =====================================================================
// SINGLE SOURCE OF TRUTH (MAZ-118 locked decision).
//
// The intent op (Kind + Arg0/1/2) is defined ONCE here. Never redefine the op
// kinds or the arg layout.
//
// The linux shepherd sends no intent ops and no cwd: it applies a vfork
// child's FD and cwd setup to the child's FD table as the calls arrive. The
// params wire format still carries both fields, and the kernel ignores them.
// =====================================================================

package linuxabi

// IntentKind discriminates the buffered FD-flavored ops. IntentNone is the
// sentinel zero value, so a zeroed op is never read as a real one.
type IntentKind uint8

const (
	IntentNone   IntentKind = iota // sentinel / zero
	IntentDup3                     // Arg0=oldfd, Arg1=newfd, Arg2=flags
	IntentClose                    // Arg0=fd
	IntentFSetFD                   // Arg0=fd, Arg1=flags (FD_CLOEXEC, etc.)
)

// IntentOp is one buffered FD-flavored op. Its size is pinned at 16 bytes
// (see TestIntentOpSize) because it is part of the params wire format. The
// explicit _pad keeps Arg0 4-byte-aligned and the struct at exactly 16 bytes.
//
// Chdir is NOT an op kind — at most one chdir per clone_exec is meaningful,
// so it lives in the params' cwd field, not here.
type IntentOp struct {
	Kind IntentKind
	_pad [3]byte // alignment to 4 so Arg0 is 4-byte-aligned; pins size at 16
	Arg0 int32
	Arg1 int32
	Arg2 int32
}
