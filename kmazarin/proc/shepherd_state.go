// Startup state a Shepherd gets when clone_exec creates it.

package proc

// SetStartupState records the fields a clone_exec child needs before it
// becomes schedulable: the parent identity (ParentPID) and the stdio redirect
// mask (StdioRedirectMask, MAZ-149 — read by SyscallWrite on the child's very
// first write).
//
// MAZ-112: CreateCloneExecThread calls this UNDER schedulerLock, BEFORE the
// child is enqueued to the ready queue, so a consumer racing the child's first
// instruction can never observe these fields unset.
//
//go:nosplit
func (s *Shepherd) SetStartupState(parentPID ShepherdId, stdioRedirectMask uint8) {
	s.ParentPID = parentPID
	s.StdioRedirectMask = stdioRedirectMask
}
