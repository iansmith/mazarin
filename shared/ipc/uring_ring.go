// Package ipc defines IPC data structures shared between kernel and userspace.
//
// This file defines the uring-based IPC ring layout. Each shepherd gets a
// kernel-allocated message ring (3 pages, 64 slots of 128 bytes each).
// Multiple producers write via SysUringSend; a single consumer reads via
// SysUringRecv. The kernel holds a per-ring spinlock for producer serialization.
package ipc

import "unsafe"

// Ring capacity and layout constants.
const (
	UringIPCSlotSize   = 128 // bytes per message slot
	UringIPCCapacity   = 64  // number of message slots
	UringIPCMask       = UringIPCCapacity - 1
	UringIPCHeaderSize = 128 // ring header padded to one slot width
	UringIPCPagesNeeded    = 3  // 12KB: header + 64 * 128-byte slots
	MaxRingsPerShepherd    = 4  // max uring rings per shepherd (ring 0 = default)

	// Named ring indices for traffic-class isolation.
	RingFSResp = 3 // fs IPC responses (dedicated ring to avoid head-of-line blocking from WM/Font on ring 0)
)

// Protocol discriminators for UringIPCMsg.Protocol.
const (
	ProtoInvalid         uint32 = 0
	ProtoWMNotify        uint32 = 1 // Window manager notification
	ProtoShepherdNotify  uint32 = 2 // Generic shepherd-to-shepherd notification
	ProtoDeath           uint32 = 3 // Shepherd death notification (kernel → shepherd)
	ProtoFSRequest       uint32 = 4 // Forwarded filesystem syscall (kernel → fs shepherd)
	ProtoFSResponse      uint32 = 5 // Filesystem syscall response (fs shepherd → caller)
	ProtoFontRequest     uint32 = 6 // Font request (shepherd → fontsvc)
	ProtoFontResponse    uint32 = 7 // Font response (fontsvc → shepherd)
	ProtoHIDNotify       uint32 = 8 // HID input event notification (kernel → WM)
	ProtoFSDelegateReq   uint32 = 9  // Delegated FS syscall request (kernel → handler)
	_                    uint32 = 10 // reserved (was ProtoFSDelegateResp — replies go through SyscallReply syscall)
	ProtoFSIPCReq        uint32 = 11 // Shepherd → fs file operation request
	ProtoFSIPCResp       uint32 = 12 // fs → shepherd file operation response
	ProtoMailReq         uint32 = 13 // mail → maildb request (GetHeaders, GetBody, BodyConfirm)
	ProtoMailResp        uint32 = 14 // maildb → mail response (HeadersResult, BodyResult)
	ProtoFTIReq          uint32 = 15 // shepherd → fti request (IndexDocument)
	ProtoFTIResp         uint32 = 16 // fti → shepherd response (IndexingCompleted, IndexError)
	ProtoIdleFlushHint   uint32 = 17 // kernel → linux shepherd: flush one write buffer (fire-and-forget)
	ProtoNetIPCReq       uint32 = 18 // client → net.elf NetIPC request (BindUDP, SendDgram, Release, Close, ...)
	ProtoNetIPCResp      uint32 = 19 // net.elf → client NetIPC response or unsolicited delivery (BindUDPResp, RecvDgram, ...)
	ProtoTransferReq     uint32 = 20 // mazarin/transfer Mode 1 request (Reserve | Commit) — MAZ-50
	ProtoTransferResp    uint32 = 21 // mazarin/transfer Mode 1 response — MAZ-50
	ProtoShareReq        uint32 = 22 // mazarin/transfer Mode 2 Share publication (sender → consumer) — MAZ-53
	ProtoShareRelease    uint32 = 23 // mazarin/transfer Mode 2 Release (consumer → sender) — MAZ-53
	ProtoChainReq        uint32 = 24 // chained-share boot test: sharetest → test-fixture-http "allocate + share back" — MAZ-53
	ProtoHttpIPCReq      uint32 = 25 // mazarin/httpclient → protocol-http: Do request — MAZ-49
	ProtoHttpIPCResp     uint32 = 26 // protocol-http → mazarin/httpclient: Do response — MAZ-49
	ProtoProcessNotify   uint32 = 27 // kernel → linux shepherd: process lifecycle event (child-exit / parent-death / exec-complete) — MAZ-71
	ProtoPageCheckReq    uint32 = 28 // page-check boot test: xfertest → test-fixture-http "check this range of your address space" — MAZ-277
	ProtoPageCheckResp   uint32 = 29 // page-check boot test: test-fixture-http → xfertest, the count of wrong bytes — MAZ-277
)

// UringIPCRingHeader is the metadata at offset 0 of the ring's first page.
// Padded to 128 bytes (one cache-line pair) to avoid false sharing with slot 0.
//
// The kernel owns the Lock field — userspace never touches it.
// Head is advanced by the consumer (SysUringRecv).
// Tail is advanced by the kernel on behalf of producers (SysUringSend).
type UringIPCRingHeader struct {
	Head     uint32   // consumer read position (advanced after consuming)
	Tail     uint32   // producer write position (advanced after writing)
	Capacity uint32   // always UringIPCCapacity (64)
	RingMask uint32   // always UringIPCMask (63)
	OwnerID  uint64   // 64-bit uring ID for this shepherd
	OwnerSID int16    // shepherd that consumes from this ring
	_pad0    [2]byte
	Lock     int32    // kernel-side producer spinlock (0=free, 1=held)
	_pad1    [96]byte // pad to 128 bytes total
}

// UringIPCMsg is a single 128-byte message slot in the ring.
// The Protocol field determines how to interpret Payload.
type UringIPCMsg struct {
	Protocol  uint32    // protocol discriminator (ProtoWMNotify, etc.)
	SenderSID int16     // shepherd that sent this message
	Flags     uint16    // reserved, must be 0
	SenderID  uint64    // sender's uring ID (for verification)
	Payload   [112]byte // protocol-specific payload
}

// DeathNotification is the payload for ProtoDeath messages.
// Sent by the kernel to all peers connected to a shepherd that has died.
type DeathNotification struct {
	DeadSID int16
}

// EncodeDeathNotification builds a ProtoDeath UringIPCMsg.
// SenderSID is set to -1 (kernel-originated).
func EncodeDeathNotification(deadSID int16) UringIPCMsg {
	var msg UringIPCMsg
	msg.Protocol = ProtoDeath
	msg.SenderSID = -1 // kernel
	*(*DeathNotification)(unsafe.Pointer(&msg.Payload[0])) = DeathNotification{DeadSID: deadSID}
	return msg
}

// DecodeDeathNotification extracts the DeathNotification from a UringIPCMsg.
func DecodeDeathNotification(msg *UringIPCMsg) DeathNotification {
	return *(*DeathNotification)(unsafe.Pointer(&msg.Payload[0]))
}

// EncodeIdleFlushHint builds a ProtoIdleFlushHint UringIPCMsg.
// Sent by the kernel to the linux shepherd just before entering WFI.
// No payload; no response expected.
func EncodeIdleFlushHint() UringIPCMsg {
	var msg UringIPCMsg
	msg.Protocol = ProtoIdleFlushHint
	msg.SenderSID = -1 // kernel
	return msg
}

// ProcessNotification is the wire payload for ProtoProcessNotify messages
// (kernel → linux shepherd, MAZ-71). It mirrors kmazarin/proc.NotificationEvent
// but is defined here so the wire ABI lives next to the protocol number and
// userspace consumers don't have to import the kernel proc package.
//
// Layout (must stay identical to proc.NotificationEvent so the kernel can
// memcpy without a per-field copy):
//
//	Type:       1 byte — see NotifyType* constants
//	_pad:       3 bytes
//	Pid:        2 bytes (int16, the subject PID)
//	ParentPid:  2 bytes (int16, parent PID for ChildExit)
//	ExitStatus: 4 bytes (int32, exit status for ChildExit)
//
// Total: 12 bytes. UringIPCMsg.Payload is 112 bytes so there is ample room.
type ProcessNotification struct {
	Type       uint8
	_pad       [3]byte
	Pid        int16
	ParentPid  int16
	ExitStatus int32
}

// NotifyType* mirror kmazarin/proc.EventType. Duplicated here (rather than
// imported) because shared/ipc is below kmazarin/proc in the dependency
// graph and userspace must not pull in the kernel package. The two
// definitions are kept in sync by convention; a mismatch would corrupt
// the wire format.
const (
	NotifyTypeInvalid       uint8 = 0
	NotifyTypeChildExit     uint8 = 1
	NotifyTypeParentDeath   uint8 = 2
	NotifyTypeExecComplete  uint8 = 3
)

// EncodeProcessNotification builds a ProtoProcessNotify UringIPCMsg.
// SenderSID is set to -1 (kernel-originated). The payload bytes are written
// directly into msg.Payload via unsafe.Pointer, matching DeathNotification.
func EncodeProcessNotification(ev ProcessNotification) UringIPCMsg {
	var msg UringIPCMsg
	msg.Protocol = ProtoProcessNotify
	msg.SenderSID = -1 // kernel
	*(*ProcessNotification)(unsafe.Pointer(&msg.Payload[0])) = ev
	return msg
}

// DecodeProcessNotification extracts the ProcessNotification payload from a
// UringIPCMsg. Used by the linux shepherd's uring dispatcher.
func DecodeProcessNotification(msg *UringIPCMsg) ProcessNotification {
	return *(*ProcessNotification)(unsafe.Pointer(&msg.Payload[0]))
}

// Compile-time size assertions.
var _ [UringIPCHeaderSize]byte = [unsafe.Sizeof(UringIPCRingHeader{})]byte{}
var _ [UringIPCSlotSize]byte = [unsafe.Sizeof(UringIPCMsg{})]byte{}

// ProcessNotification must stay <= the available payload space and must
// match kmazarin/proc.NotificationEvent byte-for-byte. The 12-byte size
// is enforced here; layout parity is asserted on the kernel side where
// both types are in scope (see kmazarin/kmazarin/uring_ipc.go).
var _ [12]byte = [unsafe.Sizeof(ProcessNotification{})]byte{}
