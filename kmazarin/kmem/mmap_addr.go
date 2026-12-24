package kmem

// The userspace mmap bump allocator hands out VAs in
// [UserMmapStart, UserMmapEnd). ARM64 and amd64 use the same values.
//
// UserMmapStart MUST NOT overlap Go's heap arena hints (which start at
// 0xC000000000). Go's runtime uses MAP_FIXED to claim arena chunks; if the
// bump allocator hands out VAs in that range, Go's MAP_FIXED will overwrite
// file-backed mmap PTEs with anonymous pages, causing data corruption (e.g.
// badger memtable reads garbage instead of zeros). Go's MAP_FIXED calls go
// through the MAP_FIXED path in SyscallMmap (not the bump allocator), so they
// still work at 0xC000000000.
const (
	UserMmapStart = 0x200000000000
	UserMmapEnd   = 0x0000700000000000 // 112TB - plenty of VA space
)
