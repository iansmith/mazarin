package block

import (
	"unsafe"

	"mazzy/kmazarin/device/virtio"
	"mazzy/kmazarin/klog"
)

// Sidecar slot layout (32 bytes per slot).
const (
	sidecarSlotSize     = 32
	sidecarReqOffset    = 0  // VirtIOBlockReq header: 16 bytes
	sidecarStatusOffset = 16 // VirtIOBlockStatus: 1 byte
)

// DoBlockIOSubmit sets up descriptors and submits a block I/O request.
// Returns the head descriptor index (0xFFFF on error) and the sidecar slot that
// holds the request's header and status. The IRQ top-half releases the slot.
// Does NOT notify the device — the caller must call Eng.Notify() after
// submitting one or more requests (allows batching multiple submits with
// a single notify). The completion is handled by the IRQ top-half.
//
// dataPA is the physical address of the data buffer (a userspace DMA pool
// page). For writes the caller must already have written the data to it.
//
// dataLen is the data descriptor length. When 0, it defaults to
// d.BlockSizeBytes (single-sector I/O).
//
//go:nosplit
func (d *VirtIOBlockDevice) DoBlockIOSubmit(requestType uint32, lba uint64, dataPA uintptr, dataLen uint32) (uint16, virtio.SidecarSlot, error) {
	// Default dataLen to single-sector size when not specified
	if dataLen == 0 {
		dataLen = d.BlockSizeBytes
	}

	// Allocate sidecar slot for protocol header + status
	slot, ok := d.Sidecars.Alloc()
	if !ok {
		klog.Errf("[VirtIO Block] ERROR: No sidecar slots available\n")
		return 0xFFFF, virtio.SidecarSlot{}, ErrNoDescriptors
	}

	// Write request header into sidecar slot
	reqPtr := (*VirtIOBlockReq)(unsafe.Pointer(slot.VA + sidecarReqOffset))
	reqPtr.Type = requestType
	reqPtr.Sector = lba

	// Initialize status byte to 0xFF (sentinel)
	*(*VirtIOBlockStatus)(unsafe.Pointer(slot.VA + sidecarStatusOffset)) = 0xFF

	// Build 3-descriptor chain: req header → data buffer → status byte
	var chain virtio.DescChain
	chain.Count = 3
	chain.Descs[0] = virtio.DescSpec{
		PA: uint64(slot.PA + sidecarReqOffset), Len: 16, Flags: 0,
	}

	bufFlags := uint16(0)
	if requestType == VIRTIO_BLK_T_IN {
		bufFlags = virtio.VIRTQ_DESC_F_WRITE // Device writes for read operations
	}
	chain.Descs[1] = virtio.DescSpec{
		PA: uint64(dataPA), Len: dataLen, Flags: bufFlags,
	}
	chain.Descs[2] = virtio.DescSpec{
		PA: uint64(slot.PA + sidecarStatusOffset), Len: 1, Flags: virtio.VIRTQ_DESC_F_WRITE,
	}

	tag := d.Eng.Submit(&chain)
	if tag == virtio.InvalidIOTag {
		klog.Errf("[VirtIO Block] ERROR: Engine submit failed (no free descriptors)\n")
		d.Sidecars.Release(slot)
		return 0xFFFF, virtio.SidecarSlot{}, ErrNoDescriptors
	}

	return uint16(tag), slot, nil
}

// ErrNoDescriptors is returned when no sidecar slot or descriptor is free.
var ErrNoDescriptors = &blockError{"no available descriptors"}

type blockError struct {
	msg string
}

func (e *blockError) Error() string {
	return e.msg
}
