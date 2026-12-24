//go:build mazhost

package mazdl

// mprotectSegment is a no-op on Mazarin. kmazarin's SyscallMprotect
// (kmazarin/ksyscall/stubs.go:SyscallMprotect) already returns 0
// without touching page tables — userspace pages are implicitly RWX.
// The W^X hardening that the Linux smoke does after segment copies is
// intentionally skipped here, matching the rest of the Mazarin memory
// model. If and when the kernel gains real mprotect support, this
// function becomes the single place to thread it in.
func mprotectSegment(base, length uintptr, perms uint8) error {
	_ = base
	_ = length
	_ = perms
	return nil
}
