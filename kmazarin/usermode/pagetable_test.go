package usermode

import "testing"

func TestPageTableEntries(t *testing.T) {
	const (
		pa  = 0x12345000
		rw  = 1 << 1
		nx  = 1 << 63
		af  = 1 << 10
		ro  = 1 << 7 // ARM64 AP[2]
		ng  = 1 << 11
		pxn = 1 << 53
	)
	for _, c := range []struct {
		name  string
		is    func(uint64) bool
		entry uint64
		want  bool
	}{
		{"X86UserTable: user table", X86UserTable, pa | x86Present | rw | x86User, true},
		{"X86UserTable: empty", X86UserTable, 0, false},
		{"X86UserTable: not present", X86UserTable, pa | rw | x86User, false},
		{"X86UserTable: kernel table", X86UserTable, pa | x86Present | rw, false},
		{"X86UserTable: kernel large page", X86UserTable, pa | x86Present | rw | x86PS, false},
		{"X86UserTable: user large page", X86UserTable, pa | x86Present | rw | x86User | x86PS, false},

		{"X86UserPage: read-write", X86UserPage, pa | x86Present | rw | x86User | nx, true},
		{"X86UserPage: read-only", X86UserPage, pa | x86Present | x86User, true},
		{"X86UserPage: with the PAT bit", X86UserPage, pa | x86Present | x86User | x86PS, true},
		{"X86UserPage: not present", X86UserPage, pa | x86User, false},
		{"X86UserPage: kernel page", X86UserPage, pa | x86Present | rw | nx, false},

		{"ARM64UserTable: table", ARM64UserTable, pa | arm64Valid | arm64Table, true},
		{"ARM64UserTable: empty", ARM64UserTable, 0, false},
		{"ARM64UserTable: not valid", ARM64UserTable, pa | arm64Table, false},
		{"ARM64UserTable: block", ARM64UserTable, pa | arm64Valid | af | arm64EL0, false},

		{"ARM64UserPage: read-write", ARM64UserPage, pa | arm64Valid | arm64Table | af | ng | arm64EL0, true},
		{"ARM64UserPage: read-only", ARM64UserPage, pa | arm64Valid | arm64Table | af | ng | arm64EL0 | ro | pxn, true},
		{"ARM64UserPage: not valid", ARM64UserPage, pa | arm64Table | arm64EL0, false},
		{"ARM64UserPage: reserved form", ARM64UserPage, pa | arm64Valid | arm64EL0, false},
		{"ARM64UserPage: kernel page", ARM64UserPage, pa | arm64Valid | arm64Table | af, false},
		{"ARM64UserPage: kernel read-only page", ARM64UserPage, pa | arm64Valid | arm64Table | af | ro, false},
	} {
		if got := c.is(c.entry); got != c.want {
			t.Errorf("%s: %#x gives %v", c.name, c.entry, got)
		}
	}
}

func TestWithin(t *testing.T) {
	const lo, hi = 0x40000000, 0x80000000
	for addr, want := range map[uint64]bool{
		0: false, lo - 1: false, lo: true, 0x45A95000: true, hi - 1: true, hi: false,
		0xFFFFFFFF45800000: false,
	} {
		if within(addr, lo, hi) != want {
			t.Errorf("within(%#x) = %v", addr, !want)
		}
		if within(addr, 0, 0) {
			t.Errorf("%#x is within an empty range", addr)
		}
	}
}
