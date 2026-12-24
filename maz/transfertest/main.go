// transfertest is the SERVER side of the MAZ-50 boot-time smoke for the
// mazarin/transfer Mode 1 (Reserve/Commit) IPC path.
//
// It registers a transfer.Server on its uring dispatcher and waits for a
// Reserve from transferprobe (the client side). On the matching Commit it
// checks the magic bytes, prints PASS/FAIL, and releases the Slab.
//
// PASS condition: the server-side Slab.Bytes() begins with the magic
// payload that transferprobe wrote. Any failure prints [transfertest] FAIL
// ... to the UART, and `go tool boot-grade` fails the boot on that line.
//
// The wait for the first Reserve has a limit (firstReserveLimit): if
// transferprobe never Reserves, this server prints
// `[transfertest] FAIL Mode 1 round-trip timed out` instead of nothing. The
// wait for the Commit is bounded by transfer's own DefaultCommitTimeout.
// After the first round trip the server keeps serving for as long as the
// system runs; that loop has no limit and prints only when a Slab arrives.
package main

import (
	"bytes"
	"time"

	"mazzy/maz/internal/teststage"
	"mazzy/maz/internal/transferpayload"
	"mazzy/mazarin/mazhost"
	"mazzy/mazarin/sys"
	"mazzy/mazarin/transfer"
	"mazzy/mazarin/uring"
)

const tag = "[transfertest] "

// firstReserveLimit is how long the server waits for transferprobe's
// Reserve and Commit. transferprobe is launched right after this program and
// Reserves as soon as it sees it ready. Measured under software emulation
// (TCG, five boots at once): the PASS line prints within 1 s of
// transferprobe's.
const firstReserveLimit = 90 * time.Second

var stages = teststage.New(tag, func(line string) { sys.UartWriteString(line) })

func init() { mazhost.PinEntry(MazarinMain, nil) }

//go:noinline
func MazarinMain() {
	stages.Say("start (server)")

	srv := transfer.NewServer(4)
	disp := uring.NewDispatcher()
	srv.RegisterDispatch(disp)
	disp.Start()

	sys.SetReady(true)

	// The round trip the boot is graded on. The dispatcher feeds newly
	// Reserved Slabs into srv.NewSlabs; Wait blocks until the matching Commit
	// arrives.
	stages.Run("Mode 1 round-trip", firstReserveLimit, func(st *teststage.Stage) bool {
		select {
		case slab := <-srv.NewSlabs():
			return checkSlab(st.Say, slab)
		case <-st.GivenUp():
			return false // a late Slab is for the loop below
		}
	})

	// One Slab is expected. Any further one is checked the same way.
	for slab := range srv.NewSlabs() {
		checkSlab(stages.Say, slab)
	}
}

// checkSlab waits for the Commit of a Reserved Slab, checks its content,
// prints the PASS or FAIL line through say and releases the Slab.
func checkSlab(say func(string), slab *transfer.Slab) bool {
	defer slab.Release()
	if err := slab.Wait(); err != nil {
		say("FAIL Wait: " + err.Error())
		return false
	}
	got := slab.Bytes()
	if got == nil || !bytes.HasPrefix(got, transferpayload.Magic) {
		say("FAIL content mismatch")
		return false
	}
	say("PASS Mode 1 round-trip")
	return true
}
