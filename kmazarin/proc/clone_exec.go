// The clone_exec request (MAZ-75).
//
// The linux shepherd turns an execve into one kernel-internal clone_exec call.
// This file declares the request the SVC entry hands to the kernel worker
// thread (DoCloneExecWork). The worker has heap access, so the request uses
// slices freely (Argv, Envp, Filename).

package proc

// CloneExecRequest is the transient work-request passed from the shepherd-
// side caller (eventually maz/linux's execve dispatch, MAZ-79) to the kernel
// worker thread's DoCloneExecWork. Slices are OK here because the worker
// thread has heap access (matches the existing RunShepherdWorkRequest +
// DoRunShepherdWork pattern).
type CloneExecRequest struct {
	// --- ELF source ---
	// The shepherd-side caller has pre-loaded the ELF binary into its own
	// VA (typically via fsclient IPC against the fs shepherd). The kernel
	// reads via copyPagesFromUser, matching DoRunShepherdWork.
	ELFStartVA  uintptr
	ELFNumBytes int
	ELFNumPages int
	CallerL0PA  uintptr // caller's L0 page table root for the user-page walk

	// --- Parent identity ---
	// The kernel sets the new child's ParentPID to ParentSID, or to
	// CallerShepherd.PID when ParentSID is 0.
	CallerShepherd *Shepherd

	// --- Stack setup ---
	// Argv / envp for the new shepherd's setupUserStack call.
	Argv [][]byte
	Envp [][]byte

	// StdioRedirectMask (MAZ-149) — the child's per-process stdio redirect
	// flag (bit 0 = fd 1, bit 1 = fd 2), computed by sysExecve from the
	// child's final FD-table state. Stored on the child Shepherd via
	// SetStartupState before enqueue.
	StdioRedirectMask uint8

	// --- PID reservation (MAZ-127 vfork) ---
	// ReservedPID is the child PID reserved at clone time. 0 = no reservation
	// (boot path); non-zero = adopt this PID instead of allocating a fresh one.
	// Set by SyscallCloneExec from the clone-time linkage.
	ReservedPID ShepherdId

	// TransientTID is the TID of the transient vfork thread that issued the
	// CloneExec SVC. Used by DoCloneExecWork to wake the parked parent — the
	// worker runs on thread 0, so GetCurrentThreadTID() there would return the
	// wrong TID. 0 = non-vfork path (boot).
	TransientTID int32

	// ParentSID is the shepherd SID of the REAL parent process (the one that
	// called clone(CLONE_VFORK), e.g. forkexectest). For non-vfork paths this
	// is 0 (boot / linux delegate itself). DoCloneExecWork passes this as the
	// child's ParentPID so that EventChildExit reaches the correct shepherd and
	// wait4 can complete. Distinct from CallerShepherd which is always the linux
	// delegate (used for page-table walks and the exec-complete event).
	ParentSID ShepherdId

	// --- Diagnostics ---
	Filename []byte // shepherd-name for logging + symbol table cache
}

// IsVforkCall reports whether this CloneExecRequest was submitted by a
// vfork-flavored clone — i.e. both a reserved child PID and the transient
// thread's TID are present. DoCloneExecWork uses this predicate to route the
// completion result to the parked parent on failure as well as success.
func (req *CloneExecRequest) IsVforkCall() bool {
	return req.ReservedPID != 0 && req.TransientTID != 0
}
