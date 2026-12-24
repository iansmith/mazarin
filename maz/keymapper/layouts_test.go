package main

import (
	"fmt"
	"hash/fnv"
	"testing"
)

// layoutHash folds every answer of the named layout into one number: each key
// code up to 511 and the last one, each setting of the low eight modifier bits,
// press and release, with Caps Lock off and on. After each answer it asks for
// Q, which shows whether Caps Lock changed.
func layoutHash(name string) uint64 {
	codes := []uint16{0xffff}
	for c := uint16(0); c < 512; c++ {
		codes = append(codes, c)
	}
	h := fnv.New64a()
	for _, code := range codes {
		for mods := uint64(0); mods < 256; mods++ {
			for _, pressed := range []bool{false, true} {
				for _, caps := range []bool{false, true} {
					m := NewKeyMapper(name)
					if caps {
						m.Map(58, true, 0)
					}
					r, action := m.Map(code, pressed, mods)
					after, _ := m.Map(16, true, 0)
					fmt.Fprintf(h, "%d %q %d\n", r, action, after)
				}
			}
		}
	}
	return h.Sum64()
}

func TestLayoutAnswers(t *testing.T) {
	for name, want := range map[string]uint64{"us": 0xa774d67c3628aa5, "dvorak-qwerty": 0x4247b6ac6e3b93e5} {
		if got := layoutHash(name); got != want {
			t.Errorf("layout %s: hash %#x, want %#x", name, got, want)
		}
	}
}
