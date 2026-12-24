package ipc

import (
	"testing"
	"unsafe"
)

func TestPageCheckReq_EncodeDecodeRoundtrip(t *testing.T) {
	want := PageCheckReqPayload{
		ReqID:  7,
		Length: 4096,
		VA:     0x7f12_3456_7000,
		Want:   0xAB,
		Fill:   0xCD,
		Flags:  PageCheckFill,
	}
	msg := EncodePageCheckReq(&want, 17)
	if msg.Protocol != ProtoPageCheckReq {
		t.Fatalf("Protocol: want %d got %d", ProtoPageCheckReq, msg.Protocol)
	}
	if msg.SenderSID != 17 {
		t.Fatalf("SenderSID: want 17 got %d", msg.SenderSID)
	}
	if got := DecodePageCheckReq(&msg); *got != want {
		t.Fatalf("roundtrip: want %+v got %+v", want, *got)
	}
}

func TestPageCheckResp_EncodeDecodeRoundtrip(t *testing.T) {
	want := PageCheckRespPayload{ReqID: 7, Wrong: 4096, FirstBad: 4095}
	msg := EncodePageCheckResp(&want, 23)
	if msg.Protocol != ProtoPageCheckResp {
		t.Fatalf("Protocol: want %d got %d", ProtoPageCheckResp, msg.Protocol)
	}
	if msg.SenderSID != 23 {
		t.Fatalf("SenderSID: want 23 got %d", msg.SenderSID)
	}
	if got := DecodePageCheckResp(&msg); *got != want {
		t.Fatalf("roundtrip: want %+v got %+v", want, *got)
	}
}

// The two programs are built apart, so the wire layout is fixed here.
func TestPageCheck_WireLayout(t *testing.T) {
	var req PageCheckReqPayload
	if got := unsafe.Sizeof(req); got != 24 {
		t.Errorf("sizeof(PageCheckReqPayload) = %d, want 24", got)
	}
	if got := unsafe.Offsetof(req.VA); got != 8 {
		t.Errorf("offsetof(VA) = %d, want 8", got)
	}
	if got := unsafe.Offsetof(req.Flags); got != 18 {
		t.Errorf("offsetof(Flags) = %d, want 18", got)
	}
	var resp PageCheckRespPayload
	if got := unsafe.Sizeof(resp); got != 16 {
		t.Errorf("sizeof(PageCheckRespPayload) = %d, want 16", got)
	}
	if ProtoPageCheckReq == ProtoPageCheckResp {
		t.Errorf("request and response share protocol number %d", ProtoPageCheckReq)
	}
}

func TestCheckPattern(t *testing.T) {
	page := make([]byte, 4096)
	for i := range page {
		page[i] = 0xAB
	}
	if wrong, first := CheckPattern(page, 0xAB); wrong != 0 || first != 0 {
		t.Errorf("clean page: wrong=%d first=%d, want 0 0", wrong, first)
	}
	// A page of the right pattern with one byte off at the very end: a check
	// of the first byte only would pass it.
	page[4095] = 0
	if wrong, first := CheckPattern(page, 0xAB); wrong != 1 || first != 4095 {
		t.Errorf("last byte wrong: wrong=%d first=%d, want 1 4095", wrong, first)
	}
	page[10], page[20] = 1, 2
	if wrong, first := CheckPattern(page, 0xAB); wrong != 3 || first != 10 {
		t.Errorf("three bytes wrong: wrong=%d first=%d, want 3 10", wrong, first)
	}
	// A different frame altogether (the kernel mapped the wrong page).
	if wrong, first := CheckPattern(make([]byte, 4096), 0xAB); wrong != 4096 || first != 0 {
		t.Errorf("zero page: wrong=%d first=%d, want 4096 0", wrong, first)
	}
	if wrong, first := CheckPattern(nil, 0xAB); wrong != 0 || first != 0 {
		t.Errorf("empty range: wrong=%d first=%d, want 0 0", wrong, first)
	}
}
