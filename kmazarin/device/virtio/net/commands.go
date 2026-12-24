package net

// Net feature bits — low feature page (bits 0-31), Handshake's `low` argument.
const (
	VIRTIO_NET_F_MAC    = 1 << 5  // Device has a valid MAC in config
	VIRTIO_NET_F_STATUS = 1 << 16 // Device reports link status in config
)

// Device-config field offsets (bytes from PCIDevice.DeviceConfigBase, spec
// §5.1.4).
const (
	netCfgMACOffset               = 0 // MAC[6]
	netCfgMaxVirtqueuePairsOffset = 8 // uint16
)
