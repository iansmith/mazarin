//go:build !amd64

package main

// initCOM1Uart is a no-op on ARM64, which discovers its UART from the device tree.
func initCOM1Uart() {}
