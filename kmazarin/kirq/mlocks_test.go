package kirq

import (
	"testing"
	"unsafe"
)

// Fake g and m memory. Package variables, so their addresses do not move.
var (
	fakeG [8]uintptr
	fakeM [8]uintptr
)

func TestMLocksPtr(t *testing.T) {
	const gmOff, mLocksOff = 3 * unsafe.Sizeof(uintptr(0)), 5 * unsafe.Sizeof(uintptr(0))
	g := uintptr(unsafe.Pointer(&fakeG))
	m := uintptr(unsafe.Pointer(&fakeM))
	want := (*int32)(unsafe.Pointer(&fakeM[5]))

	savedGM, savedML := PreemptGMOffset, PreemptMLocksOffset
	defer func() { PreemptGMOffset, PreemptMLocksOffset = savedGM, savedML }()

	cases := []struct {
		name          string
		g             uintptr
		gmOff, mlOff  uintptr
		word0, atGMOf uintptr // fakeG[0] and fakeG[3]
		want          *int32
	}{
		{"both offsets set", g, gmOff, mLocksOff, m, m, want},
		{"g is 0", 0, gmOff, mLocksOff, m, m, nil},
		{"m is 0", g, gmOff, mLocksOff, m, 0, nil},
		// Word 0 holds a non-zero value, so a walk with a zero offset
		// yields a non-nil pointer instead of stopping at m == 0.
		{"g.m offset not set", g, 0, mLocksOff, m, m, nil},
		{"m.locks offset not set", g, gmOff, 0, m, m, nil},
		{"neither offset set", g, 0, 0, m, m, nil},
	}
	for _, c := range cases {
		fakeG[0], fakeG[3] = c.word0, c.atGMOf
		PreemptGMOffset, PreemptMLocksOffset = c.gmOff, c.mlOff
		if got := MLocksPtr(c.g); got != c.want {
			t.Errorf("%s: MLocksPtr = %p, want %p", c.name, got, c.want)
		}
	}
}
