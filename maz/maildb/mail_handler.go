package main

import (
	"fmt"
	"sync"
	"time"
	"unsafe"

	badger "github.com/dgraph-io/badger/v4"

	"mazzy/mazarin/mem"
	"mazzy/mazarin/sys"
	"mazzy/mazarin/uring"
	"mazzy/shared/ipc"
	"mazzy/shared/mailproto"
)

// mailHandler dispatches v2 mail protocol requests from the mail shepherd.
type mailHandler struct {
	mu sync.Mutex
	db *badger.DB
	ms *MessageStore
	cs *collectionStore
}

func newMailHandler(db *badger.DB) *mailHandler {
	return &mailHandler{db: db}
}

// setStores enables the v2 handlers once the badger DB and data structures
// are ready (called after mbox import completes).
func (mh *mailHandler) setStores(db *badger.DB, ms *MessageStore, cs *collectionStore) {
	mh.mu.Lock()
	mh.db = db
	mh.ms = ms
	mh.cs = cs
	mh.mu.Unlock()
}

// handleMailReq is called by the uring dispatcher for each ProtoMailReq message.
func (mh *mailHandler) handleMailReq(v any, senderSID int16) {
	mh.mu.Lock()
	db := mh.db
	ms := mh.ms
	cs := mh.cs
	mh.mu.Unlock()

	if db == nil {
		mlogErrorf("[maildb] mail request %T dropped: db not ready", v)
		return
	}

	switch req := v.(type) {
	case mailproto.CreateCollectionReq:
		mh.handleCreateCollection(&req, int(senderSID), cs)
	case mailproto.KeyHeadersReq:
		mh.handleKeyHeaders(&req, int(senderSID), ms, cs)
	case mailproto.BodyReq:
		mh.handleBody(&req, int(senderSID), ms, cs)
	default:
		mlogErrorf("[maildb] unknown mail request type: %T", v)
	}
}

// handleCreateCollection creates a new HOT collection and returns its id + size.
func (mh *mailHandler) handleCreateCollection(req *mailproto.CreateCollectionReq, senderSID int, cs *collectionStore) {
	coll, err := cs.createCollection(req.FilterType, req.SortOrder, req.FilterArg, int16(senderSID))
	if err != nil {
		mlogErrorf("[maildb] createCollection: %v", err)
		sendMail(senderSID, mailproto.EncodeRespCreateCollection, mailproto.RespCreateCollection{RequestId: req.RequestId, ErrCode: mailproto.ErrFilterInvalid})
		return
	}
	sendMail(senderSID, mailproto.EncodeRespCreateCollection, mailproto.RespCreateCollection{
		RequestId: req.RequestId,
		CollId:    coll.id,
		Size:      uint32(coll.totalSize),
		ErrCode:   mailproto.ErrNone,
	})
	mlogInfo("[maildb] createCollection: collId=%d filter=%d size=%d", coll.id, req.FilterType, coll.totalSize)
}

// handleKeyHeaders loads a window of KeyHeaderEntry records and transfers the
// pages to the requesting shepherd.
func (mh *mailHandler) handleKeyHeaders(req *mailproto.KeyHeadersReq, senderSID int, ms *MessageStore, cs *collectionStore) {
	coll, err := cs.lookupCollection(req.CollId)
	if err != nil {
		sendMail(senderSID, mailproto.EncodeRespKeyHeaders, mailproto.RespKeyHeaders{RequestId: req.RequestId, ErrCode: mailproto.ErrCollectionExpired})
		return
	}

	if err := cs.loadWindow(coll, req.From, req.To); err != nil {
		mlogErrorf("[maildb] loadWindow: %v", err)
		sendMail(senderSID, mailproto.EncodeRespKeyHeaders, mailproto.RespKeyHeaders{RequestId: req.RequestId, ErrCode: mailproto.ErrBadgerError})
		return
	}

	// Count available entries in range.
	count := 0
	for i := req.From; i <= req.To; i++ {
		if msgId := coll.entries[i]; msgId != "" {
			count++
		}
	}

	if count == 0 {
		sendMail(senderSID, mailproto.EncodeRespKeyHeaders, mailproto.RespKeyHeaders{RequestId: req.RequestId, ErrCode: mailproto.ErrNone})
		return
	}

	numBytes := count * mailproto.KeyHeaderEntrySize
	numPages := (numBytes + 4095) / 4096
	idx := 0
	targetVA, err := transferPages(senderSID, numPages, func(pages []byte) {
		for i := req.From; i <= req.To; i++ {
			msgId := coll.entries[i]
			if msgId == "" {
				continue
			}
			headers, hErr := ms.LoadHeaders(msgId)
			if hErr != nil {
				continue
			}
			date := ""
			if !headers.Timestamp.IsZero() {
				date = headers.Timestamp.UTC().Format(time.RFC3339)
			}
			entry := mailproto.PackKeyHeaderEntry(i, 0, headers.Sender, headers.Subject, date)
			*(*mailproto.KeyHeaderEntry)(unsafe.Pointer(&pages[idx*mailproto.KeyHeaderEntrySize])) = entry
			idx++
		}
	})
	if err != nil {
		mlogErrorf("[maildb] KeyHeaders %v", err)
		sendMail(senderSID, mailproto.EncodeRespKeyHeaders, mailproto.RespKeyHeaders{RequestId: req.RequestId, ErrCode: mailproto.ErrBadgerError})
		return
	}

	sendMail(senderSID, mailproto.EncodeRespKeyHeaders, mailproto.RespKeyHeaders{
		RequestId: req.RequestId,
		TargetVA:  uint64(targetVA),
		NumBytes:  uint32(idx * mailproto.KeyHeaderEntrySize),
		Count:     uint32(idx),
		ErrCode:   mailproto.ErrNone,
	})
}

// handleBody loads the raw body bytes for a message and transfers them as pages.
func (mh *mailHandler) handleBody(req *mailproto.BodyReq, senderSID int, ms *MessageStore, cs *collectionStore) {
	coll, err := cs.lookupCollection(req.CollId)
	if err != nil {
		sendMail(senderSID, mailproto.EncodeRespBody, mailproto.RespBody{RequestId: req.RequestId, ErrCode: mailproto.ErrCollectionExpired})
		return
	}

	msgId, ok := coll.entries[req.MsgNum]
	if !ok || msgId == "" {
		if loadErr := cs.loadWindow(coll, req.MsgNum, req.MsgNum); loadErr != nil {
			sendMail(senderSID, mailproto.EncodeRespBody, mailproto.RespBody{RequestId: req.RequestId, ErrCode: mailproto.ErrInvalidMsgNumber})
			return
		}
		msgId = coll.entries[req.MsgNum]
		if msgId == "" {
			sendMail(senderSID, mailproto.EncodeRespBody, mailproto.RespBody{RequestId: req.RequestId, ErrCode: mailproto.ErrInvalidMsgNumber})
			return
		}
	}

	bodyBytes, bErr := ms.LoadBodyVariant(msgId, req.Variant)
	if bErr != nil {
		// Variant not present (e.g. plain-text message, html requested) is
		// expected and not worth logging — just return ErrMessageNotFound so
		// the client can render an empty body / placeholder.
		sendMail(senderSID, mailproto.EncodeRespBody, mailproto.RespBody{
			RequestId: req.RequestId,
			Variant:   req.Variant,
			ErrCode:   mailproto.ErrMessageNotFound,
		})
		return
	}

	if len(bodyBytes) == 0 {
		sendMail(senderSID, mailproto.EncodeRespBody, mailproto.RespBody{
			RequestId: req.RequestId,
			Variant:   req.Variant,
			ErrCode:   mailproto.ErrMessageNotFound,
		})
		return
	}

	numPages := (len(bodyBytes) + 4095) / 4096
	targetVA, err := transferPages(senderSID, numPages, func(pages []byte) { copy(pages, bodyBytes) })
	if err != nil {
		sendMail(senderSID, mailproto.EncodeRespBody, mailproto.RespBody{RequestId: req.RequestId, ErrCode: mailproto.ErrBadgerError})
		return
	}

	sendMail(senderSID, mailproto.EncodeRespBody, mailproto.RespBody{
		RequestId: req.RequestId,
		TargetVA:  uint64(targetVA),
		NumBytes:  uint32(len(bodyBytes)),
		Variant:   req.Variant,
		ErrCode:   mailproto.ErrNone,
	})
}

// transferPages has fill write numPages fresh shared pages, then moves them
// to targetSID and returns their address there. The error names the step
// that failed.
func transferPages(targetSID, numPages int, fill func([]byte)) (uintptr, error) {
	pages, err := mem.AllocPagesSlice(numPages, mem.PageShared)
	if err != nil {
		return 0, fmt.Errorf("AllocPages(%d): %v", numPages, err)
	}
	fill(pages)

	pagePtr := unsafe.Pointer(&pages[0])
	targetVA, err := sys.TransferAndUnmap(targetSID, uintptr(pagePtr), numPages)
	if err != nil {
		_ = mem.FreePages(pagePtr, numPages)
		return 0, fmt.Errorf("TransferAndUnmap: %v", err)
	}
	return targetVA, nil
}

// sendMail encodes m and sends it to targetSID, logging a failed send.
func sendMail[T any](targetSID int, encode func(*T) ipc.UringIPCMsg, m T) {
	msg := encode(&m)
	if err := uring.Send(targetSID, &msg); err != nil {
		mlogErrorf("[maildb] send to SID %d failed: %v", targetSID, err)
	}
}
