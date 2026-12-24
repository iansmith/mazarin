// Startup state a Shepherd gets when clone_exec creates it.

package proc

// SetStartupState records, as a single unit, every race-sensitive field a
// clone_exec child needs before it becomes schedulable: the parent identity
// (ParentPID), the buffered FD-flavored intent ops (StartupIntent /
// NumStartupIntent), the chdir target (StartupCwd / StartupCwdLen), and the
// stdio redirect mask (StdioRedirectMask, MAZ-149 — read by SyscallWrite on
// the child's very first write, so it must be set before enqueue).
//
// MAZ-112: CreateCloneExecThread calls this UNDER schedulerLock, BEFORE the
// child is enqueued to the ready queue, so a consumer racing the child's first
// instruction can never observe these fields unset. Consolidating the
// population into one nosplit helper keeps the lock-held critical section
// minimal (the live x86_64 nosplit-overflow bug means the in-lock code must
// stay tiny) and gives a host-testable seam for the populate-as-a-unit
// contract.
//
// The intent ops and cwd bytes are COPIED into the Shepherd's fixed arrays;
// the caller's slices are safe to modify or release after return. copy() into
// a fixed array clamps, so an over-cap slice (the caller cap-checks first, but
// the helper never overruns) stores at most MaxStartupIntentOps /
// MaxStartupCwdBytes. The returned counts reflect what was actually stored.
//
//go:nosplit
func (s *Shepherd) SetStartupState(parentPID ShepherdId, intent []CloneExecIntentOp, cwd []byte, stdioRedirectMask uint8) (intentCopied, cwdCopied int) {
	s.ParentPID = parentPID
	n := copy(s.StartupIntent[:], intent)
	s.NumStartupIntent = uint32(n)
	c := copy(s.StartupCwd[:], cwd)
	s.StartupCwdLen = uint32(c)
	s.StdioRedirectMask = stdioRedirectMask
	return n, c
}
