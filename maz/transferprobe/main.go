// transferprobe is the CLIENT side of the MAZ-50 boot-time smoke for the
// mazarin/transfer Mode 1 (Reserve/Commit) IPC path.
//
// It waits for the transfertest shepherd to be ready, calls Reserve for a
// page-backed buffer, writes the magic payload, and Commits. The server
// (transfertest) checks the bytes and prints PASS or FAIL.
//
// transferprobe itself prints only its own success / failure path
// (Reserve / Writer / Commit errors), so a boot log without `[transferprobe]
// FAIL` plus `[transfertest] PASS Mode 1 round-trip` means the full
// Mode 1 round-trip worked.
//
// Reserve waits for the server's response without a limit of its own, so
// the exchange runs under one (maz/internal/teststage): a response that
// never comes prints `[transferprobe] FAIL Reserve+Write+Commit timed out`.
package main

import (
	"time"

	"mazzy/maz/internal/teststage"
	"mazzy/maz/internal/transferpayload"
	"mazzy/mazarin/mazhost"
	"mazzy/mazarin/sys"
	"mazzy/mazarin/transfer"
	"mazzy/mazarin/uring"
	"mazzy/shared/ipc"
)

const tag = "[transferprobe] "

// exchangeLimit is the limit of the Reserve+Write+Commit exchange: one IPC
// round trip and one page-transfer syscall. Measured under software
// emulation (TCG, five boots at once): the PASS line prints within 1 s of
// this program's start line.
const exchangeLimit = 60 * time.Second

var stages = teststage.New(tag, func(line string) { sys.UartWriteString(line) })

func init() { mazhost.PinEntry(MazarinMain, nil) }

//go:noinline
func MazarinMain() {
	stages.Say("start (client)")

	if err := sys.WaitForShepherdReady("transfertest", 5); err != nil {
		stages.Say("FAIL transfertest not ready: " + err.Error())
		sys.SetReady(true)
		select {}
	}
	serverSID, err := sys.GetShepherdByName("transfertest")
	if err != nil {
		stages.Say("FAIL GetShepherdByName: " + err.Error())
		sys.SetReady(true)
		select {}
	}
	server := transfer.ShepherdID(serverSID)

	// Wire the dispatcher to route transfer responses into transferprobe's
	// per-server respCh.
	disp := uring.NewDispatcher()
	disp.On(ipc.ProtoTransferResp, transfer.DecodeResp, transfer.RespCh(server))
	disp.Start()

	sys.SetReady(true)

	stages.Run("Reserve+Write+Commit", exchangeLimit, func(st *teststage.Stage) bool {
		h, err := transfer.Reserve(server, 0, len(transferpayload.Magic))
		if err != nil {
			st.Say("FAIL Reserve: " + err.Error())
			return false
		}
		if _, err := h.Writer().Write(transferpayload.Magic); err != nil {
			st.Say("FAIL Write: " + err.Error())
			return false
		}
		if err := h.Commit(); err != nil {
			st.Say("FAIL Commit: " + err.Error())
			return false
		}
		st.Say("PASS Reserve+Write+Commit")
		return true
	})
	select {}
}
