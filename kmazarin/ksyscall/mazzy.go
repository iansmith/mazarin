package ksyscall

import (
	"mazzy/kmazarin/klog"
	"mazzy/kmazarin/kmem"
	"mazzy/kmazarin/kmem/mapfail"
	"mazzy/kmazarin/proc"
	"mazzy/kmazarin/serial"
	"sync/atomic"
)

// mazzySyscallTable holds Mazzy-specific syscall handlers.
// Indexed by (syscallNum - mazzy.MazzySyscallBase).
var mazzySyscallTable = [74]SyscallHandler{
	0: SyscallGetTime,         // GetTime = 0x1000
	1: SyscallSubscribeDeaths, // SubscribeDeaths = 0x1001
	2: SyscallFreePages,       // FreePages = 0x1002
	3: SyscallAllocPages,      // AllocPages = 0x1003
	4: SyscallMazzyExit,       // Exit = 0x1004
	5: nil,                    // Reap = 0x1005 (not yet implemented)
	6: SyscallDebugPrint,      // DebugPrint = 0x1006
	7: SyscallGetFramebuffer,  // GetFramebuffer = 0x1007
	// slot 8 freed (was SyscallWaitKernelAsync)
	9:  SyscallUringSetup,        // UringSetup = 0x1009
	10: SyscallWaitSoftIRQ,       // WaitSoftIRQ = 0x100A
	11: SyscallRegisterSoftIRQ,   // RegisterSoftIRQ = 0x100B
	12: SyscallQueryInputDevices, // QueryInputDevices = 0x100C
	13: SyscallFlushFramebuffer,  // FlushFramebuffer = 0x100D
	// slot 14 freed (was SyscallSetTimerDeadline)
	// slot 15 freed (was SyscallSetScanoutOffset)
	16: SyscallTransferPages, // TransferPages = 0x1010
	// slot 17 freed (was SyscallMapSharedPage = 0x1011 — owners push pages with SharePagesWithTarget)
	// slot 18 freed (was SyscallLoadMaz = 0x1012 — retired with mazdl/Phase 5)
	19: SyscallUringConnect,           // UringConnect = 0x1013
	20: SyscallUringSend,              // UringSend = 0x1014
	21: SyscallUringRecv,              // UringRecv = 0x1015
	22: SyscallUringRelease,           // UringRelease = 0x1016
	23: SyscallRegisterSyscallHandler, // RegisterSyscallHandler = 0x1017
	// slot 24 freed (was SyscallDelegatedRecv = 0x1018, handlers now use SysUringRecv)
	25: SyscallReply,     // SyscallReply = 0x1019
	26: SyscallUartWrite, // UartWrite = 0x101A
	// slot 27 freed (was SyscallUartWriteDirect)
	28: SyscallShepherdInfo, // ShepherdInfo = 0x101C
	29: SyscallSetReady,     // SetReady = 0x101D
	// slot 30 freed (was SyscallLoadFile — retired 2026-05-09, all file I/O now via fsclient IPC)
	// slot 31 freed (was SyscallRunMaz — retired with mazdl/Phase 5)
	32: SyscallRunShepherd, // RunShepherd = 0x1020
	33: SyscallAttrCreate,  // AttrCreate = 0x1021
	34: SyscallAttrWrite,   // AttrWrite = 0x1022
	// slot 35 freed (was SyscallAttrWriteURI = 0x1023 — attributes are written by slot)
	36: SyscallAttrAddDep,           // AttrAddDep = 0x1024
	37: SyscallAttrUpdateDeps,       // AttrUpdateDeps = 0x1025
	38: SyscallAttrRegisterQuery,    // AttrRegisterQuery = 0x1026
	39: SyscallAttrWriteResult,      // AttrWriteResult = 0x1027
	40: SyscallAttrWriteString,      // AttrWriteString = 0x1028
	41: SyscallAttrSetEager,         // AttrSetEager = 0x1029
	42: SyscallAttrWaitDirty,        // AttrWaitDirty = 0x102A
	43: SyscallAttrIncrementI64,     // AttrIncrementI64 = 0x102B
	44: SyscallRequestWindowManager, // RequestWindowManager = 0x102C
	45: SyscallAttrWriteCollI64,     // AttrWriteCollI64 = 0x102D
	// slot 46 freed (was WaitInputEvent — rachel gets input through io_uring)
	47: SyscallSharePages, // SharePages = 0x102F
	// slots 48-49 freed (were MailboxSend/MailboxRecv — all IPC uses uring now)
	50: SyscallRegisterCursor, // RegisterCursor = 0x1032
	51: SyscallSetCursor,      // SetCursor = 0x1033
	52: SyscallGetReady,       // GetReady = 0x1034
	// slots 53-54 freed (were RegisterDMAPool/UnregisterDMAPool)
	// slot 55 freed (was SyscallBlockSubmit = 0x1037 — block I/O is submitted through io_uring)
	// slot 56 freed (was SyscallReadFilePages — retired 2026-05-09, all file I/O now via fsclient IPC)
	// slot 57 freed (was SyscallRegisterCompletionRing)
	58: SyscallIOUringSetup,           // IOUringSetup = 0x103A
	59: SyscallIOUringEnter,           // IOUringEnter = 0x103B
	60: SyscallSharePagesWithTarget,   // SharePagesWithTarget = 0x103C
	61: SyscallAttrSwap,               // AttrSwap = 0x103D
	62: SyscallAttrDelete,             // AttrDelete = 0x103E
	63: SyscallDeathAck,               // DeathAck = 0x103F
	64: SyscallGetOwnExports,          // GetOwnExports = 0x1040
	65: SyscallReleaseDelegatePage,    // ReleaseDelegatePage = 0x1041 (pipe-buffered Write cleanup)
	66: SyscallRegisterStdioWriteRing, // RegisterStdioWriteRing = 0x1042 (split stdio onto its own ring)
	// slot 67 freed (was SyscallNetReadRxLatencyUs = 0x1043 — a MAZ-28 latency probe)
	68: SyscallTransferDMAClump,       // TransferDMAClump = 0x1044 (MAZ-29 client→net.elf page handoff)
	69: SyscallShareNetPageWithClient, // ShareNetPageWithClient = 0x1045 (MAZ-29 net.elf→client per-stream send ring)
	70: SyscallUnshareFromTarget,      // UnshareFromTarget = 0x1046 (MAZ-53 Mode 2 Release: revoke a previously-shared mapping)
	71: SyscallCloneExec,              // CloneExec = 0x1047 (MAZ-120: combined clone+execve from a staged ELF + params region)
	72: SyscallReapVforkTransient,     // ReapVforkTransient = 0x1048 (MAZ-63: reap transient after successful vfork execve)
	73: SyscallGetVforkReservedPID,    // GetVforkReservedPID = 0x1049 (MAZ-63: query reserved child PID for a vfork transient TID)
}

// EpochStatusDumpFn, if non-nil, is invoked when userspace sends a
// DebugPrint with marker == DebugMarkerStatusDump (0xDB7). Wired by
// kmazarin's main init to RequestEpochStatusDump so a .maz program
// can ask "what is the kernel doing right now?" on demand.
var EpochStatusDumpFn func()

// DebugMarkerStatusDump is the SyscallDebugPrint marker that triggers
// an immediate [status] dump. Userspace sends it via
// mazarin/sys.DumpKernelStatus.
const DebugMarkerStatusDump = 0xDB7

// DebugMarkerSetMapFailNext arms the MapPageInProcess failure injection
// (kmem/mapfail) for the calling shepherd: v1 != 0 makes its next call fail,
// v1 == 0 disarms. Used by xfertest to exercise the TransferDMAClump rollback
// path. Userspace wrapper: mazarin/sys.SetMapFailInjection.
const DebugMarkerSetMapFailNext = 0xDB8

// DebugMarkerSetMapFailAfter arms the same injection to fail the calling
// shepherd's v1-th next call instead of the next one. v1 is read as an int32;
// a value <= 0 disarms. There is one injection, so this replaces what
// DebugMarkerSetMapFailNext armed, and the reverse. Used by xfertest to
// exercise SyscallTransferPages mid-clump rollback (MAZ-37). Userspace
// wrapper: mazarin/sys.SetMapFailAfter.
const DebugMarkerSetMapFailAfter = 0xDB9

// DebugMarkerGetPTEFlags reads the caller's L3 PTE flags for a userspace VA
// and returns ELF permission bits (ELF_PF_R/W/X) via the syscall's int64
// return value. v1 = VA (page-aligned or anywhere within the page). Returns
// 0 with no error if the page is unmapped; for a valid mapping returns the
// flags with ELF_PF_R always set. Test-only — used by xfertest to verify
// the TransferPages / TransferDMAClump rollback preserves caller PTE flags
// (MAZ-39). Userspace wrapper: mazarin/sys.GetPTEFlags.
const DebugMarkerGetPTEFlags = 0xDBA

// DebugMarkerConsoleFlood emits v1 (clamped to 64) filler lines through
// klog.Errf from this syscall handler's context — exercising the
// EXISTING klog-from-handler path under sustained load. Test-only, like
// the 0xDB8-0xDBA knobs above; returns the number of lines emitted. See
// xfertest's testConsoleBackpressure for the full MAZ-193 rationale.
// Userspace wrapper: mazarin/sys.ConsoleFloodTest.
const DebugMarkerConsoleFlood = 0xDBB

// DebugMarkerRingPushParks returns the kernel's cumulative
// pushStringFull ring-full park count (see RingPushParkCountFn) via the
// syscall's int64 return value. Test-only companion to
// DebugMarkerConsoleFlood: xfertest asserts the flood actually drove
// the park path, rather than inferring it from output volume.
// Userspace wrapper: mazarin/sys.RingPushParkCount.
const DebugMarkerRingPushParks = 0xDBC

// RingPushParkCountFn, if non-nil, returns the kernel console's
// cumulative ring-full park count. Wired by kmazarin main at boot
// (same pattern as EpochStatusDumpFn).
var RingPushParkCountFn func() uint64

// DebugMarkerHandlerCtxDrops returns the cumulative count of
// pushStringFull ring-full drops taken in handler context (the MAZ-193
// refuse-to-park branch) via the syscall's int64 return value.
// Test-only: this is the "exercised" signal xfertest's
// console-backpressure stage asserts on. Userspace wrapper:
// mazarin/sys.HandlerCtxDropCount.
const DebugMarkerHandlerCtxDrops = 0xDBD

// HandlerCtxDropsFn, if non-nil, returns the kernel console's cumulative
// handler-context drop count. Wired by kmazarin main at boot.
var HandlerCtxDropsFn func() uint64

// DebugMarkerParkedWakes returns, via the syscall's int64 return value, how
// many wakes of the calling shepherd's threads arrived before the thread's
// context was saved and were applied after the save (the publish-to-save
// race of MAZ-204; see applyParkedWake). Test-only: xfertest's [schedtest]
// and [bwstress] stages print how much it rose while they ran.
// Userspace wrapper: mazarin/sys.ParkedWakeCount.
const DebugMarkerParkedWakes = 0xDBE

// consoleFloodTest is the DebugMarkerConsoleFlood implementation. Split
// out of the nosplit SyscallDebugPrint dispatcher because klog.Errf
// formats and allocates — same reason other klog-using syscall handlers
// are ordinary splittable functions.
//
//go:noinline
func consoleFloodTest(n uint64) int64 {
	// Only flood once klog routes through the soft IRQ ring (SetLinuxReady
	// is the last step of EnableSoftIRQConsole, so it implies the ring is
	// wired). Before that, Errf falls back to polled UART writes — from
	// this handler that is seconds of IRQ-masked stall, and the stage
	// would fail with hdrops==0 anyway. Returning 0 makes xfertest FAIL
	// fast with "flood short-circuited" instead.
	if !klog.IsLinuxReady() {
		return 0
	}
	if n > 64 {
		n = 64
	}
	for i := uint64(0); i < n; i++ {
		klog.Errf("[confl] %d console-backpressure filler ------------------------------------------------------------\n", i)
	}
	return int64(n)
}

// SyscallDebugPrint prints debug arguments from userspace.
// arg0 = marker/id, arg1-arg5 = values to print
// Special case: if v1-v5 are all 0 and marker < 256, print marker as a character
//
//go:nosplit
func SyscallDebugPrint(marker, v1, v2, v3, v4, v5 uint64) int64 {
	// Special case: single character output — always go to serial for debugging.
	if v1 == 0 && v2 == 0 && v3 == 0 && v4 == 0 && v5 == 0 && marker < 256 {
		serial.PollWrite(byte(marker))
		return 0
	}
	if marker == DebugMarkerStatusDump && EpochStatusDumpFn != nil {
		EpochStatusDumpFn()
		return 0
	}
	if marker == DebugMarkerSetMapFailNext || marker == DebugMarkerSetMapFailAfter {
		// The injection is scoped to the shepherd that arms it. A kernel
		// thread has no shepherd and arms nothing.
		caller := proc.CurrentShepherd()
		if caller == nil {
			return -1 // EPERM
		}
		n := int32(uint32(v1)) // the int32 the wrapper packed in
		if marker == DebugMarkerSetMapFailNext {
			n = 0
			if v1 != 0 {
				n = 1
			}
		}
		mapfail.Arm(int16(caller.PID), n)
		return 0
	}
	if marker == DebugMarkerConsoleFlood {
		return consoleFloodTest(v1)
	}
	if marker == DebugMarkerRingPushParks {
		if RingPushParkCountFn == nil {
			return 0
		}
		return int64(RingPushParkCountFn())
	}
	if marker == DebugMarkerHandlerCtxDrops {
		if HandlerCtxDropsFn == nil {
			return 0
		}
		return int64(HandlerCtxDropsFn())
	}
	if marker == DebugMarkerParkedWakes {
		caller := proc.CurrentShepherd()
		if caller == nil {
			return 0
		}
		return int64(atomic.LoadUint64(&caller.ParkedWakesApplied))
	}
	if marker == DebugMarkerGetPTEFlags {
		// v1 = userspace VA. Walk the active page table (the caller's,
		// since we're in a syscall) and return its ELF permission flags.
		// l0PA=0 makes GetUserPTEFlags fall back to readCurrentL0PA().
		flags, _ := kmem.GetUserPTEFlags(uintptr(v1), 0)
		return int64(flags)
	}
	// Full debug print — disabled during investigation
	_ = marker
	_ = v1
	_ = v2
	_ = v3
	_ = v4
	_ = v5
	return 0
}
