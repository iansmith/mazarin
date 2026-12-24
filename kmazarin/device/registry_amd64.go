package device

import (
	"mazzy/kmazarin/arch/amd64/apic"
	"mazzy/kmazarin/rtc"
)

// ArchSpecificDrivers contains x86_64-specific device drivers.
//
// These drivers use x86-specific hardware:
// - Local APIC for per-CPU interrupt delivery and timer
// - I/O APIC for external interrupt routing
// - CMOS RTC for wall-clock time (I/O ports 0x70-0x71)
//
// Drivers are matched against the small DTB diplomat builds on x86_64. It has
// memory and x86,cmos-rtc nodes only, so nothing matches APICDriver.
var ArchSpecificDrivers = []Discoverable{
	&apic.APICDriver{},
	&rtc.CMOSRTCDriver{},
}
