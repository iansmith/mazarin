package usermode

import "testing"

func TestRange(t *testing.T) {
	for _, c := range []struct {
		addr, size uint64
		want       bool
	}{
		{0x10000, 8, true},
		{End - 8, 8, true},
		{End - 8, 9, false},
		{End, 0, false},
		{End, 1, false},
		{1 << 47, 8, false},
		{1 << 50, 8, false},
		{0xFFFF800000000000, 8, false},
		{0x10000, ^uint64(0), false},
		{0x10000, ^uint64(0) - 0xFFFF, false}, // the sum is 0
	} {
		if got := Range(c.addr, c.size); got != c.want {
			t.Errorf("Range(%#x, %#x) = %v", c.addr, c.size, got)
		}
	}
}

func TestRangeWithoutKernel(t *testing.T) {
	const lo, hi = 0x40000000, 0x80000000
	for _, c := range []struct {
		addr, size uint64
		want       bool
	}{
		{lo - 8, 8, true},
		{lo - 8, 9, false},
		{lo, 8, false},
		{0x45A95000, 32, false},
		{hi - 1, 1, false},
		{hi, 8, true},
		{0x10000, hi, false}, // all of it is inside
		{End, 1, false},
	} {
		if got := rangeWithout(c.addr, c.size, lo, hi); got != c.want {
			t.Errorf("rangeWithout(%#x, %#x) = %v", c.addr, c.size, got)
		}
	}
	if !rangeWithout(0, 8, 0, 0) || !rangeWithout(0x45A95000, 8, 0, 0) {
		t.Error("an empty kernel range refuses addresses")
	}
}

func TestPC(t *testing.T) {
	for pc, want := range map[uint64]bool{
		0: false, 0xFFFF: false, 0x10000: true, End - 1: true, End: false,
		1 << 47: false, 1 << 50: false, 0xFFFF800000000000: false,
	} {
		if PC(pc) != want {
			t.Errorf("PC(%#x) = %v", pc, !want)
		}
	}
}

// One bit at a time: which ones a program keeps.
func TestPSTATE(t *testing.T) {
	keep := map[int]bool{31: true, 30: true, 29: true, 28: true, 25: true, 24: true, 12: true, 11: true, 10: true}
	for bit := 0; bit < 64; bit++ {
		v := uint64(1) << bit
		want := uint64(0)
		if keep[bit] {
			want = v
		}
		if got := PSTATE(v); got != want {
			t.Errorf("PSTATE(bit %d) = %#x, want %#x", bit, got, want)
		}
	}
	if got := PSTATE(^uint64(0)); !IsUserPSTATE(got) || got&(0xF<<6) != 0 {
		t.Errorf("PSTATE(all) = %#x: not user mode with interrupts on", got)
	}
}

func TestIsUserPSTATE(t *testing.T) {
	for v, want := range map[uint64]bool{0: true, 0x80000000: true, 0x3C0: true, 0x4: false, 0x5: false, 0x10: false} {
		if IsUserPSTATE(v) != want {
			t.Errorf("IsUserPSTATE(%#x) = %v", v, !want)
		}
	}
}

func TestRFLAGS(t *testing.T) {
	const always = 1<<9 | 1<<1
	keep := map[int]bool{0: true, 2: true, 4: true, 6: true, 7: true, 10: true, 11: true, 18: true}
	for bit := 0; bit < 64; bit++ {
		v := uint64(1) << bit
		want := uint64(always)
		if keep[bit] {
			want |= v
		}
		if got := RFLAGS(v); got != want {
			t.Errorf("RFLAGS(bit %d) = %#x, want %#x", bit, got, want)
		}
	}
	if got := HandlerRFLAGS(0x202 | 1<<8 | 1<<10 | 1<<16 | 1); got != 0x203 {
		t.Errorf("HandlerRFLAGS = %#x", got)
	}
}

func TestCheckStack(t *testing.T) {
	const min = MinStackARM64
	for _, c := range []struct {
		sp, size uint64
		flags    uint32
		want     int64
	}{
		{0x20000, 32768, 0, 0},
		{0x20000, 32768, SSOnStack, 0},
		{0x20000, 32768, SSAutodisarm, 0},
		{0x20000, min, 0, 0},
		{0x20000, min - 1, 0, -12},
		{0x20000, 0, 0, -12},
		{0, 0, SSDisable, 0},
		{^uint64(0), ^uint64(0), SSDisable, 0},
		{0x20000, 32768, 64, -22},
		{0x20000, 32768, SSOnStack | SSDisable, -22},
		{0xFFFF800000000000, 32768, 0, -14},
		{0x20000, ^uint64(0) - 4096, 0, -14},
		{End - 32768, 32768, 0, 0},
		{End - 32767, 32768, 0, -14},
	} {
		if got := CheckStack(c.sp, c.size, c.flags, min); got != c.want {
			t.Errorf("CheckStack(%#x, %#x, %#x) = %d, want %d", c.sp, c.size, c.flags, got, c.want)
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
