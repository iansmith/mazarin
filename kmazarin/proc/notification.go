// Kernel → linux-shepherd notification protocol (MAZ-71).
//
// Defines the events the kernel pushes to the linux shepherd when process-
// lifecycle state changes. The kernel publishes each event straight to the
// shepherd's uring ring (kmazarin/kmazarin/uring_ipc.go).
//
// Three event types in v1:
//
//   EventChildExit    — a child process has exited; the parent's wait4 can wake.
//                       Payload: Pid = child PID, ParentPid = parent PID,
//                                ExitStatus = exit status.
//
//   EventParentDeath  — a parent process has died; orphans should re-parent
//                       (and future Pdeathsig handling will fire here).
//                       Payload: Pid = the dying parent PID,
//                                ParentPid = unused, ExitStatus = unused.
//
//   EventExecComplete — a process has completed execve and is now running
//                       a new binary image.
//                       Payload: Pid = the exec'd process PID,
//                                ParentPid = unused, ExitStatus = unused.

package proc

// EventType identifies the kind of kernel→shepherd notification.
type EventType uint8

const (
	// EventChildExit is raised when a child process exits.
	EventChildExit EventType = 1

	// EventParentDeath is raised when a process's parent dies and the
	// process is orphaned.
	EventParentDeath EventType = 2

	// EventExecComplete is raised when a process completes execve and
	// the new image is running.
	EventExecComplete EventType = 3
)

// NotificationEvent is a kernel→linux-shepherd lifecycle event.
//
// Payload semantics depend on Type — see the EventType constants.
//
// Pid/ParentPid are int16 to match the wire ABI (shared/ipc/uring_ring.go
// ProcessNotification). MAZ-73 widens ShepherdId to int32 in Go, but the
// PID range [MinPID, MaxPID] still fits in int16; callers
// narrow at the boundary. Size-match with the wire struct is enforced
// by the assertion in kmazarin/kmazarin/uring_ipc.go.
type NotificationEvent struct {
	Type       EventType
	_pad       [3]byte // alignment padding so Pid is 4-byte aligned
	Pid        int16
	ParentPid  int16
	ExitStatus int32
}
