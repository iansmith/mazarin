//go:build amd64

package main

import (
	"sync/atomic"

	"mazzy/kmazarin/klog"
)

// MAZ-139 — D2 canary on the per-exception-frame save-state (amd64).
//
// common_exception_entry stamps each level's per-frame slot with
// SP^excFrameCanaryMagic; exception_return verifies it. excCanaryCheckCount
// counts intact verifications; excCanaryAlarmCount counts mismatches.
// checks>0 AND alarms==0 ⇒ the per-frame fix is live and no level reached
// another's slot. alarms>0 ⇒ a nested level reached an outer slot — the fix is
// not live or has regressed (guards the [[feedback_runtime_overlay_verify]]
// "stock runtime shipped" failure mode). Silence proves nothing.
//
// The asm bumps both with LOCK INCQ, so no update is lost across CPUs.
// Referenced from exceptions_amd64.s as ·excCanary*(SB).
var (
	excCanaryCheckCount uint64 // exception_return canary verifications found intact
	excCanaryAlarmCount uint64 // canary mismatches (per-frame slot reached by another level) — should be 0
)

// dumpCanaryStats reports the canary counters if there was an alarm. Called from
// the shepherd-exit diagnostic dump (klog-safe, non-nosplit context).
func dumpCanaryStats() {
	alarms := atomic.LoadUint64(&excCanaryAlarmCount)
	if alarms == 0 {
		return
	}
	klog.Criticalf("xmm-nest", "[xmm-nest] D2 canary: checks=%d alarms=%d\n",
		atomic.LoadUint64(&excCanaryCheckCount), alarms)
}
