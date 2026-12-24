package constants

// RISC-V .mzr slot addresses. RISC-V support was removed (2026-04); nothing
// references these.
const (
	MzrSlotBase    = 0x30000000 // Start of the .mzr slot region
	MzrSlotSpacing = 0x02000000 // 32MB between slots
	MzrSlotCount   = 8          // Number of available slots (0–7)

	MzrSlot0 = MzrSlotBase + 0*MzrSlotSpacing // 0x30000000 — fs
	MzrSlot1 = MzrSlotBase + 1*MzrSlotSpacing // 0x32000000 — helloworld
	MzrSlot2 = MzrSlotBase + 2*MzrSlotSpacing // 0x34000000 — unused
	MzrSlot3 = MzrSlotBase + 3*MzrSlotSpacing // 0x36000000 — fontsvc
	MzrSlot4 = MzrSlotBase + 4*MzrSlotSpacing // 0x38000000 — keymapper
	MzrSlot5 = MzrSlotBase + 5*MzrSlotSpacing // 0x3A000000 — linux-ui
	MzrSlot6 = MzrSlotBase + 6*MzrSlotSpacing // 0x3C000000 — reserved
	MzrSlot7 = MzrSlotBase + 7*MzrSlotSpacing // 0x3E000000 — reserved
)

// MzrSlotFromAddr returns the slot number (0–7) for a given address within
// the .mzr slot region. Returns -1 if the address is outside the slot region.
func MzrSlotFromAddr(addr uint64) int {
	if addr < MzrSlotBase {
		return -1
	}
	slot := int((addr - MzrSlotBase) / MzrSlotSpacing)
	if slot >= MzrSlotCount {
		return -1
	}
	return slot
}
