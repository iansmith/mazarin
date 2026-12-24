// Package mailproto defines the v2 uring IPC protocol between the mail
// shepherd and the maildb shepherd.
//
// The protocol is built around HOT collections: named, ordered result sets
// that maildb pushes unsolicited CollectionAdd notifications into as the live
// message set grows. Every message reference is (collectionId, msgNumber).
// Data-returning requests (KeyHeaders, Body) transfer page ownership to the
// caller via TransferPages.
//
// Protocol IDs: ProtoMailReq=13 (mail→maildb), ProtoMailResp=14 (maildb→mail).
// All messages: [0:4] MsgType uint32, [4:112] message body (≤108 bytes).
// Every request and response struct starts with RequestId [16]byte (raw UUID).
// Unsolicited notification structs carry RequestId as the last field.
package mailproto

import (
	"mazzy/shared/ipc"
	"unsafe"
)

// --- Error codes ---

const (
	ErrNone              uint32 = 0
	ErrCollectionExpired uint32 = 1 // collId not in live set; client must CreateCollection again
	ErrInvalidMsgNumber  uint32 = 2 // msgNum out of range for collection
	ErrMessageNotFound   uint32 = 3 // messageId not in badger
	ErrBadgerError       uint32 = 4 // internal DB error
	ErrFilterInvalid     uint32 = 5 // unknown filter type or malformed FilterArg
)

// --- Filter types ---

const (
	FilterAll     uint32 = 0 // all messages; FilterArg unused
	FilterFrom    uint32 = 2 // sender contains substring; FilterArg = query bytes; via fti
	FilterSubject uint32 = 3 // subject contains substring; FilterArg = query bytes; via fti
)

// --- Body variants ---

const (
	BodyVariantText uint32 = 0 // decoded text/plain part
	BodyVariantHTML uint32 = 1 // decoded text/html part
)

// --- Sort order ---

const (
	SortDesc uint32 = 0 // newest-first (default inbox); badger Reverse:true iterator
	SortAsc  uint32 = 1 // oldest-first; forward badger iterator
)

// --- Request MsgType constants (mail → maildb) ---

const (
	MsgTypeKeyHeaders       uint32 = 11
	MsgTypeBody             uint32 = 14
	MsgTypeCreateCollection uint32 = 17
)

// --- Response MsgType constants (maildb → mail) ---

const (
	MsgTypeRespKeyHeaders       uint32 = 51
	MsgTypeRespBody             uint32 = 54
	MsgTypeRespCreateCollection uint32 = 57
)

// --- Unsolicited notification MsgType constants (maildb → mail) ---

const (
	MsgTypeCollectionAdd uint32 = 60
)

// --- Request structs (mail → maildb) ---
// All start with RequestId [16]byte, then fields.

// KeyHeadersReq requests key headers (Sender/Subject/Date) for a range
// of message numbers within a collection.
// Layout: RequestId[16] + CollId(4) + From(4) + To(4) = 28 bytes. Total: 32.
type KeyHeadersReq struct {
	RequestId [16]byte
	CollId    uint32
	From      uint32
	To        uint32
}

// BodyReq requests one decoded body variant for one message.
// Variant selects between text/plain (BodyVariantText) and text/html
// (BodyVariantHTML); maildb has already MIME-parsed and decoded both at
// import time, so the response carries pre-decoded UTF-8 bytes.
// Layout: RequestId[16] + CollId(4) + MsgNum(4) + Variant(4) = 28 bytes. Total: 32.
type BodyReq struct {
	RequestId [16]byte
	CollId    uint32
	MsgNum    uint32
	Variant   uint32
}

// CreateCollectionReq creates a new named, ordered result set.
// FilterAll+SortDesc is the standard inbox view.
// Layout: RequestId[16] + FilterType(4) + SortOrder(4) + FilterArg[64] = 88 bytes. Total: 92.
type CreateCollectionReq struct {
	RequestId  [16]byte
	FilterType uint32
	SortOrder  uint32
	FilterArg  [64]byte
}

// --- Response structs (maildb → mail) ---
// All echo the RequestId of the originating request.

// RespKeyHeaders is the reply to KeyHeadersReq.
// TargetVA is the VA in the mail shepherd's address space (TransferPages result).
// Layout: RequestId[16] + TargetVA(8) + NumBytes(4) + Count(4) + ErrCode(4) = 36 bytes. Total: 40.
type RespKeyHeaders struct {
	RequestId [16]byte
	TargetVA  uint64
	NumBytes  uint32
	Count     uint32
	ErrCode   uint32
	_pad      uint32
}

// RespBody is the reply to BodyReq. Variant echoes the request so the
// client can route the response when several BodyReqs are in flight.
// Layout: RequestId[16] + TargetVA(8) + NumBytes(4) + Variant(4) + ErrCode(4) = 36 bytes. Total: 40.
type RespBody struct {
	RequestId [16]byte
	TargetVA  uint64
	NumBytes  uint32
	Variant   uint32
	ErrCode   uint32
}

// RespCreateCollection is the reply to CreateCollectionReq.
// Layout: RequestId[16] + CollId(4) + Size(4) + ErrCode(4) = 28 bytes. Total: 32.
type RespCreateCollection struct {
	RequestId [16]byte
	CollId    uint32
	Size      uint32
	ErrCode   uint32
	_pad      uint32
}

// --- Unsolicited notification structs (maildb → mail) ---
// RequestId is the last field. maildb leaves it zero: every change comes from
// mail import, not from a client request.

// CollectionAdd notifies that a new message arrived in a collection.
// Client should issue KeyHeaders(CollId, MsgNum, MsgNum) to fetch header data.
// Layout: CollId(4) + MsgNum(4) + NewSize(4) + RequestId[16] = 28 bytes. Total: 32.
type CollectionAdd struct {
	CollId    uint32
	MsgNum    uint32
	NewSize   uint32
	_pad      uint32
	RequestId [16]byte
}

// --- Page layout structs ---

// KeyHeaderEntry is the fixed-size page record for a key header result.
// Pages from RespKeyHeaders contain a packed array of KeyHeaderEntry.
// sizeof = 240 bytes; 50 entries = 12,000 bytes ≈ 3 pages.
//
// maildb sends Flags as 0.
type KeyHeaderEntry struct {
	Sender  [64]byte  // null-terminated UTF-8
	Subject [128]byte // null-terminated UTF-8
	Date    [32]byte  // RFC3339, null-terminated
	MsgNum  uint32
	Flags   uint32
	_pad    [8]byte
}

// KeyHeaderEntrySize is the byte size of a KeyHeaderEntry.
const KeyHeaderEntrySize = 240

// --- Encode functions (requests) ---

func EncodeKeyHeaders(r *KeyHeadersReq) ipc.UringIPCMsg {
	var msg ipc.UringIPCMsg
	msg.Protocol = ipc.ProtoMailReq
	*(*uint32)(unsafe.Pointer(&msg.Payload[0])) = MsgTypeKeyHeaders
	*(*KeyHeadersReq)(unsafe.Pointer(&msg.Payload[4])) = *r
	return msg
}

func EncodeBody(r *BodyReq) ipc.UringIPCMsg {
	var msg ipc.UringIPCMsg
	msg.Protocol = ipc.ProtoMailReq
	*(*uint32)(unsafe.Pointer(&msg.Payload[0])) = MsgTypeBody
	*(*BodyReq)(unsafe.Pointer(&msg.Payload[4])) = *r
	return msg
}

func EncodeCreateCollection(r *CreateCollectionReq) ipc.UringIPCMsg {
	var msg ipc.UringIPCMsg
	msg.Protocol = ipc.ProtoMailReq
	*(*uint32)(unsafe.Pointer(&msg.Payload[0])) = MsgTypeCreateCollection
	*(*CreateCollectionReq)(unsafe.Pointer(&msg.Payload[4])) = *r
	return msg
}

// --- Encode functions (responses) ---

func EncodeRespKeyHeaders(r *RespKeyHeaders) ipc.UringIPCMsg {
	var msg ipc.UringIPCMsg
	msg.Protocol = ipc.ProtoMailResp
	*(*uint32)(unsafe.Pointer(&msg.Payload[0])) = MsgTypeRespKeyHeaders
	*(*RespKeyHeaders)(unsafe.Pointer(&msg.Payload[4])) = *r
	return msg
}

func EncodeRespBody(r *RespBody) ipc.UringIPCMsg {
	var msg ipc.UringIPCMsg
	msg.Protocol = ipc.ProtoMailResp
	*(*uint32)(unsafe.Pointer(&msg.Payload[0])) = MsgTypeRespBody
	*(*RespBody)(unsafe.Pointer(&msg.Payload[4])) = *r
	return msg
}

func EncodeRespCreateCollection(r *RespCreateCollection) ipc.UringIPCMsg {
	var msg ipc.UringIPCMsg
	msg.Protocol = ipc.ProtoMailResp
	*(*uint32)(unsafe.Pointer(&msg.Payload[0])) = MsgTypeRespCreateCollection
	*(*RespCreateCollection)(unsafe.Pointer(&msg.Payload[4])) = *r
	return msg
}

// --- Encode functions (notifications) ---

func EncodeCollectionAdd(n *CollectionAdd) ipc.UringIPCMsg {
	var msg ipc.UringIPCMsg
	msg.Protocol = ipc.ProtoMailResp
	*(*uint32)(unsafe.Pointer(&msg.Payload[0])) = MsgTypeCollectionAdd
	*(*CollectionAdd)(unsafe.Pointer(&msg.Payload[4])) = *n
	return msg
}

// --- Decode functions ---

// DecodeMailReq decodes a ProtoMailReq message into the appropriate struct.
// Returns nil for unknown MsgType values.
func DecodeMailReq(msg *ipc.UringIPCMsg) any {
	msgType := *(*uint32)(unsafe.Pointer(&msg.Payload[0]))
	switch msgType {
	case MsgTypeKeyHeaders:
		return *(*KeyHeadersReq)(unsafe.Pointer(&msg.Payload[4]))
	case MsgTypeBody:
		return *(*BodyReq)(unsafe.Pointer(&msg.Payload[4]))
	case MsgTypeCreateCollection:
		return *(*CreateCollectionReq)(unsafe.Pointer(&msg.Payload[4]))
	default:
		return nil
	}
}

// DecodeMailResp decodes a ProtoMailResp message (response or notification).
// Returns nil for unknown MsgType values.
func DecodeMailResp(msg *ipc.UringIPCMsg) any {
	msgType := *(*uint32)(unsafe.Pointer(&msg.Payload[0]))
	switch msgType {
	case MsgTypeRespKeyHeaders:
		return *(*RespKeyHeaders)(unsafe.Pointer(&msg.Payload[4]))
	case MsgTypeRespBody:
		return *(*RespBody)(unsafe.Pointer(&msg.Payload[4]))
	case MsgTypeRespCreateCollection:
		return *(*RespCreateCollection)(unsafe.Pointer(&msg.Payload[4]))
	case MsgTypeCollectionAdd:
		return *(*CollectionAdd)(unsafe.Pointer(&msg.Payload[4]))
	default:
		return nil
	}
}

// --- Helper functions ---

// PackCreateCollection builds a CreateCollectionReq.
// filterArg is the search query for FilterFrom/FilterSubject; ignored for FilterAll/FilterUnread.
func PackCreateCollection(reqId [16]byte, filterType, sortOrder uint32, filterArg string) CreateCollectionReq {
	var r CreateCollectionReq
	r.RequestId = reqId
	r.FilterType = filterType
	r.SortOrder = sortOrder
	copy(r.FilterArg[:], filterArg)
	return r
}

// UnpackFilterArg extracts the filter query string from a CreateCollectionReq.
func UnpackFilterArg(r *CreateCollectionReq) string {
	n := 0
	for n < len(r.FilterArg) && r.FilterArg[n] != 0 {
		n++
	}
	return string(r.FilterArg[:n])
}

// PackKeyHeaderEntry fills a KeyHeaderEntry from string fields.
// Fields are truncated to fit their fixed-size arrays.
func PackKeyHeaderEntry(msgNum uint32, flags uint32, sender, subject, date string) KeyHeaderEntry {
	var e KeyHeaderEntry
	e.MsgNum = msgNum
	e.Flags = flags
	copy(e.Sender[:], sender)
	copy(e.Subject[:], subject)
	copy(e.Date[:], date)
	return e
}

// UnpackKeyHeaderEntry extracts null-terminated strings from a KeyHeaderEntry.
func UnpackKeyHeaderEntry(e *KeyHeaderEntry) (sender, subject, date string) {
	sender = nullTermString(e.Sender[:])
	subject = nullTermString(e.Subject[:])
	date = nullTermString(e.Date[:])
	return
}

func nullTermString(b []byte) string {
	for i, c := range b {
		if c == 0 {
			return string(b[:i])
		}
	}
	return string(b)
}
