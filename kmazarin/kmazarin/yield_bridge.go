package main

// kmazarinYieldImpl tail-calls YieldToReadyThread (yield_bridge_{arch}.s).
// Nothing calls it: the runtime overlays yield with SVC / INT $0x80.
//
//go:nosplit
func kmazarinYieldImpl()
