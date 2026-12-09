package gemini

import (
	"errors"
	"net/http"
	"testing"

	"github.com/gorilla/websocket"
)

func TestErrorClassification(t *testing.T) {
	// HTTP 429 -> quota, non-transient
	qErr := classifyDialError(&http.Response{StatusCode: http.StatusTooManyRequests}, errors.New("bad handshake"))
	if !IsQuotaError(qErr) || IsTransient(qErr) {
		t.Fatalf("HTTP 429 should be quota and non-transient: %v", qErr)
	}

	// HTTP 401 -> auth, non-transient
	aErr := classifyDialError(&http.Response{StatusCode: http.StatusUnauthorized}, errors.New("bad handshake"))
	if IsTransient(aErr) || IsQuotaError(aErr) {
		t.Fatalf("HTTP 401 should be non-transient auth error: %v", aErr)
	}

	// WS 1008 on resume -> session conflict
	cErr := classifyWSError("wait setupComplete", &websocket.CloseError{Code: websocket.ClosePolicyViolation, Text: "session not found"}, true)
	if !IsSessionConflict(cErr) {
		t.Fatalf("WS 1008 on resume should be session conflict: %v", cErr)
	}

	// WS 1008 with quota text -> quota, non-transient
	wqErr := classifyWSError("wait setupComplete", &websocket.CloseError{Code: websocket.ClosePolicyViolation, Text: "exceeded quota"}, false)
	if !IsQuotaError(wqErr) || IsTransient(wqErr) {
		t.Fatalf("WS 1008 quota should be quota & non-transient: %v", wqErr)
	}

	// WS 1006 abnormal closure -> transient
	tErr := classifyWSError("read", &websocket.CloseError{Code: websocket.CloseAbnormalClosure}, false)
	if !IsTransient(tErr) {
		t.Fatalf("WS 1006 should be transient: %v", tErr)
	}

	// WS 1007 mid-stream read -> transient (reconnectable); during setup -> non-transient
	r1007 := classifyWSError("read", &websocket.CloseError{Code: websocket.CloseInvalidFramePayloadData, Text: "invalid payload"}, false)
	if !IsTransient(r1007) {
		t.Fatalf("WS 1007 on active read should be transient: %v", r1007)
	}
	s1007 := classifyWSError("wait setupComplete", &websocket.CloseError{Code: websocket.CloseInvalidFramePayloadData, Text: "invalid setup"}, false)
	if IsTransient(s1007) {
		t.Fatalf("WS 1007 on setup should be non-transient: %v", s1007)
	}
}
