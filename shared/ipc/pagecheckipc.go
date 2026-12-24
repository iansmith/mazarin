// pagecheckipc.go — payloads for ProtoPageCheckReq and ProtoPageCheckResp
// (MAZ-277 page-check boot test).
//
// xfertest hands a page to test-fixture-http (TransferDMAClump) or shares one
// with it (ShareNetPageWithClient), then sends a ProtoPageCheckReq naming the
// address the kernel returned for the fixture's side. The fixture reads the
// range in its own address space, counts the bytes that differ from Want,
// optionally overwrites the range with Fill, and answers with a
// ProtoPageCheckResp. So the check of the target's mapping is made by the
// target, not by a kernel call that reads another process's memory.
//
// The fixture answers to msg.SenderSID.
package ipc

import "unsafe"

// PageCheckFill, in PageCheckReqPayload.Flags, asks the fixture to write Fill
// over the whole range after it has counted the wrong bytes.
const PageCheckFill uint8 = 1

// PageCheckReqPayload is the payload for ProtoPageCheckReq messages.
//
// Layout (24 bytes):
//
//	[0:4]   ReqID  — sender-assigned token, echoed in the response.
//	[4:8]   Length — bytes to check, starting at VA.
//	[8:16]  VA     — start of the range in the fixture's address space.
//	[16]    Want   — the byte every position must hold.
//	[17]    Fill   — the byte to write afterwards, when Flags has PageCheckFill.
//	[18]    Flags  — PageCheckFill or 0.
//	[19:24] _pad
type PageCheckReqPayload struct {
	ReqID  uint32
	Length uint32
	VA     uint64
	Want   uint8
	Fill   uint8
	Flags  uint8
	_pad   [5]byte
}

// PageCheckRespPayload is the payload for ProtoPageCheckResp messages.
//
// Layout (16 bytes):
//
//	[0:4]   ReqID    — the token of the request.
//	[4:8]   Wrong    — how many bytes of the range differed from Want.
//	[8:12]  FirstBad — offset of the first such byte; 0 when Wrong is 0.
//	[12:16] _pad
type PageCheckRespPayload struct {
	ReqID    uint32
	Wrong    uint32
	FirstBad uint32
	_pad     [4]byte
}

// Compile-time size assertions.
var _ [unsafe.Sizeof(UringIPCMsg{}.Payload) - unsafe.Sizeof(PageCheckReqPayload{})]byte
var _ [unsafe.Sizeof(UringIPCMsg{}.Payload) - unsafe.Sizeof(PageCheckRespPayload{})]byte

// EncodePageCheckReq builds a ProtoPageCheckReq UringIPCMsg.
func EncodePageCheckReq(p *PageCheckReqPayload, senderSID int16) UringIPCMsg {
	var msg UringIPCMsg
	msg.Protocol = ProtoPageCheckReq
	msg.SenderSID = senderSID
	*(*PageCheckReqPayload)(unsafe.Pointer(&msg.Payload[0])) = *p
	return msg
}

// DecodePageCheckReq extracts the request from a UringIPCMsg.
func DecodePageCheckReq(msg *UringIPCMsg) *PageCheckReqPayload {
	return (*PageCheckReqPayload)(unsafe.Pointer(&msg.Payload[0]))
}

// EncodePageCheckResp builds a ProtoPageCheckResp UringIPCMsg.
func EncodePageCheckResp(p *PageCheckRespPayload, senderSID int16) UringIPCMsg {
	var msg UringIPCMsg
	msg.Protocol = ProtoPageCheckResp
	msg.SenderSID = senderSID
	*(*PageCheckRespPayload)(unsafe.Pointer(&msg.Payload[0])) = *p
	return msg
}

// DecodePageCheckResp extracts the response from a UringIPCMsg.
func DecodePageCheckResp(msg *UringIPCMsg) *PageCheckRespPayload {
	return (*PageCheckRespPayload)(unsafe.Pointer(&msg.Payload[0]))
}

// CheckPattern counts the bytes of b that are not want. first is the offset
// of the first of them, 0 when there is none. It is the fixture's side of the
// request, kept here so that both sides and the host test share one meaning
// of Wrong and FirstBad.
func CheckPattern(b []byte, want byte) (wrong, first uint32) {
	for i, v := range b {
		if v != want {
			if wrong == 0 {
				first = uint32(i)
			}
			wrong++
		}
	}
	return wrong, first
}
