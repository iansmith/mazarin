package main

import "testing"

// The run targets call `go-sleep {{.TIMEOUT}}s` and then ask
// `go-sleep -forever {{.TIMEOUT}}s` whether that was a wait-forever, so both
// must agree on every spelling of zero.
func TestWaitsForever(t *testing.T) {
	for _, s := range []string{"0s", "00s", "0.0s", "0", "0.0", "s", "", "0ms", "-0s"} {
		forever, err := waitsForever(s)
		if err != nil || !forever {
			t.Errorf("waitsForever(%q) = %v, %v; want true, nil", s, forever, err)
		}
	}
	for _, s := range []string{"5s", "45s", "0.3", "100ms", "0.5s", "1"} {
		forever, err := waitsForever(s)
		if err != nil || forever {
			t.Errorf("waitsForever(%q) = %v, %v; want false, nil", s, forever, err)
		}
	}
	for _, s := range []string{"abc", "5ss", "0ss"} {
		if _, err := waitsForever(s); err == nil {
			t.Errorf("waitsForever(%q): no error", s)
		}
	}
}
