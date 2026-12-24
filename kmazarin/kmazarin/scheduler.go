//go:build arm64 || amd64

package main

import "mazzy/kmazarin/ds"

// scheduler.go - the primitives that scheduler functions take as a parameter.
//
// A block, create or exit path that receives a *SchedulerFunc reads the clock
// and masks interrupts through it. NormalSchedulerFunc holds the real
// functions. A boot self-test can copy it and set StateCheck to run code at
// named points (clone_exec_race_selftest.go).

// SchedulerFunc holds function pointers for the primitives the scheduler needs.
type SchedulerFunc struct {
	// CurrentTime returns fakeTime if it is not 0, else the hardware counter.
	CurrentTime func(fakeTime uint64) uint64

	// DisableAndSaveDAIF disables interrupts and returns the previous state,
	// to be passed to EnableAndRestoreDAIF.
	DisableAndSaveDAIF func() uint64

	// EnableAndRestoreDAIF restores interrupt state.
	EnableAndRestoreDAIF func(savedState uint64)

	// StateCheck is called at named points in the scheduler. It is nil in
	// NormalSchedulerFunc.
	StateCheck func(checkpoint string)
}

// NormalSchedulerFunc is the SchedulerFunc of real hardware functions.
var NormalSchedulerFunc = SchedulerFunc{
	CurrentTime:          ds.CurrentTime,
	DisableAndSaveDAIF:   SaveAndDisableIRQs,
	EnableAndRestoreDAIF: RestoreIRQs,
	StateCheck:           nil, // No checks in production
}
