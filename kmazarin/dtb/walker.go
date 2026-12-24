
package dtb

import "unsafe"

// DTBProperty represents a single property in a node
type DTBProperty struct {
	nameOff uint32 // Offset in strings block
	value   [256]byte
	valueLen uint32
}

// DTBNode represents a node during DTB traversal
type DTBNode struct {
	header      *DTBHeader
	name        [64]byte
	nameLen     int
	properties  [16]DTBProperty
	propCount   int
	structOff   uint32
	stringsOff  uint32
}

// NodeCallback is called for each node discovered during DTB walk
type NodeCallback func(node *DTBNode)

// Walk walks the DTB structure block and calls the callback for each node
//
//go:nosplit
func Walk(dtbAddr uintptr, callback NodeCallback) bool {
	header := NewDTBHeader(dtbAddr)

	// Validate DTB magic
	if !header.Validate() {
		return false
	}

	structOff := header.GetStructOffset()
	stringsOff := header.GetStringsOffset()

	// Walk the structure block
	walkStructBlock(header, structOff, stringsOff, callback)

	return true
}

// walkStructBlock walks the structure block tokens
//
//go:nosplit
func walkStructBlock(header *DTBHeader, structOff, stringsOff uint32, callback NodeCallback) {
	offset := structOff
	baseAddr := header.GetBaseAddr()

	for {
		token := header.readU32BE(offset)
		offset += 4

		switch token {
		case FDT_BEGIN_NODE:
			// Create node on stack (no heap allocation)
			var node DTBNode
			node.header = header
			node.structOff = structOff
			node.stringsOff = stringsOff
			node.propCount = 0

			// Read node name into fixed buffer
			node.nameLen = header.ReadStringBuf(offset, node.name[:])

			// Calculate offset after name (include null terminator)
			nameLen := uint32(node.nameLen) + 1
			offset = align4(offset + nameLen)

			// Collect properties for this node
			offset = collectProperties(header, offset, stringsOff, &node)

			// Call callback with complete node
			callback(&node)

		case FDT_END_NODE:
			// Just move to next node
			continue

		case FDT_PROP:
			// Properties are handled by collectProperties
			// This shouldn't be reached in normal flow
			propLen := header.readU32BE(offset)
			offset += 8 // Skip len and nameoff
			offset = align4(offset + propLen)

		case FDT_NOP:
			// Skip padding
			continue

		case FDT_END:
			// End of structure block
			return

		default:
			// Unknown token, skip
			_ = baseAddr // Suppress unused warning
			continue
		}
	}
}

// collectProperties collects all properties for a node
// Returns offset after the last property (pointing to END_NODE or child BEGIN_NODE)
//
//go:nosplit
func collectProperties(header *DTBHeader, offset, stringsOff uint32, node *DTBNode) uint32 {
	for node.propCount < len(node.properties) {
		token := header.readU32BE(offset)

		if token != FDT_PROP {
			// Not a property, return to caller
			return offset
		}

		offset += 4

		// Read property header
		propLen := header.readU32BE(offset)
		nameOff := header.readU32BE(offset + 4)
		offset += 8

		// Store property in fixed array
		prop := &node.properties[node.propCount]
		prop.nameOff = nameOff
		prop.valueLen = propLen

		// Copy property value (truncate if too large)
		baseAddr := header.GetBaseAddr()
		valueAddr := baseAddr + uintptr(offset)
		copyLen := propLen
		if copyLen > uint32(len(prop.value)) {
			copyLen = uint32(len(prop.value))
		}
		for i := uint32(0); i < copyLen; i++ {
			prop.value[i] = *(*byte)(unsafe.Pointer(valueAddr + uintptr(i)))
		}

		node.propCount++

		// Move to next property
		offset = align4(offset + propLen)
	}

	return offset
}

// findProperty finds a property by name
//
//go:nosplit
func (n *DTBNode) findProperty(name string) *DTBProperty {
	for i := 0; i < n.propCount; i++ {
		prop := &n.properties[i]
		if n.header.StringEquals(n.stringsOff+prop.nameOff, name) {
			return prop
		}
	}
	return nil
}

// GetNameBuf copies the node name into provided buffer
// Returns the length
//
//go:nosplit
func (n *DTBNode) GetNameBuf(buf []byte) int {
	copyLen := n.nameLen
	if copyLen > len(buf) {
		copyLen = len(buf)
	}
	for i := 0; i < copyLen; i++ {
		buf[i] = n.name[i]
	}
	return copyLen
}
