// boot-grade grades the serial log of one boot.
//
// Usage:
//
//	go tool boot-grade <markers-file> <serial-log>
package main

import (
	"io"
)

type result struct {
	markers   int
	missing   []string
	failLines []string
}

func (r result) ok() bool { return false }

func (r result) report(w io.Writer, logPath, markersPath string) {}

func grade(log []byte, markers []string) result { return result{} }

func hasWordFAIL(line string) bool { return false }

func parseMarkers(data []byte) ([]string, error) { return nil, nil }

func main() {}
