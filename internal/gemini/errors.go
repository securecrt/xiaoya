package gemini

import (
	"errors"
	"fmt"
	"net/http"
	"strings"

	"github.com/gorilla/websocket"
)

// ErrorKind categorizes Gemini Live transport and protocol failures so callers
// can decide whether to retry, drop a resume handle, or downgrade options
// without matching raw error strings.
type ErrorKind int

const (
	ErrKindUnknown ErrorKind = iota
	ErrKindConfig
	ErrKindAuth
	ErrKindQuota
	ErrKindSessionConflict
	ErrKindInvalidRequest
	ErrKindTransient
	// ErrKindVoiceUnavailable means the server rejected the session
	// setup because the requested voice is not offered for the
	// requested model (older Live models only accept the classic
	// voices; extended-catalog voices need newer models). It is a
	// recoverable config mismatch: retrying setup with a classic
	// voice succeeds.
	ErrKindVoiceUnavailable
)

// Error is a structured Gemini Live client error.
type Error struct {
	Kind       ErrorKind
	HTTPStatus int
	CloseCode  int
	Op         string
	Message    string
	Err        error
}

func (e *Error) Error() string {
	var b strings.Builder
	if e.Op != "" {
		b.WriteString(e.Op)
	}
	if e.HTTPStatus != 0 {
		if b.Len() > 0 {
			b.WriteString(" ")
		}
		fmt.Fprintf(&b, "(HTTP %d)", e.HTTPStatus)
	}
	if e.Message != "" {
		if b.Len() > 0 {
			b.WriteString(": ")
		}
		b.WriteString(e.Message)
	}
	if e.Err != nil {
		if b.Len() > 0 {
			b.WriteString(": ")
		}
		b.WriteString(e.Err.Error())
	}
	return b.String()
}

func (e *Error) Unwrap() error { return e.Err }

func errorKind(err error) ErrorKind {
	var ge *Error
	if errors.As(err, &ge) {
		return ge.Kind
	}
	return ErrKindUnknown
}

// KindOf returns the ErrorKind of err, or ErrKindUnknown when err is
// not a structured Gemini error.
func KindOf(err error) ErrorKind { return errorKind(err) }

// IsSessionConflict reports whether err indicates a stale/conflicting session
// resumption handle that should be cleared before reconnecting fresh.
func IsSessionConflict(err error) bool {
	return errorKind(err) == ErrKindSessionConflict
}

// IsQuotaError reports whether err indicates quota/rate-limit rejection.
func IsQuotaError(err error) bool {
	return errorKind(err) == ErrKindQuota
}

// IsAuthError reports whether err indicates an API-key/auth rejection.
func IsAuthError(err error) bool {
	return errorKind(err) == ErrKindAuth
}

// IsVoiceUnavailable reports whether err indicates the requested
// voice is not available for the requested model, so setup should be
// retried with a classic fallback voice.
func IsVoiceUnavailable(err error) bool {
	return errorKind(err) == ErrKindVoiceUnavailable
}

// IsTransient reports whether err is a transient network/server drop worth
// auto-reconnecting. Configuration, auth, quota, and invalid-request errors
// are non-transient.
func IsTransient(err error) bool {
	switch errorKind(err) {
	case ErrKindConfig, ErrKindAuth, ErrKindQuota, ErrKindInvalidRequest, ErrKindVoiceUnavailable:
		return false
	default:
		return true
	}
}

func classifyDialError(resp *http.Response, err error) error {
	ge := &Error{
		Op:   "websocket dial failed",
		Kind: ErrKindTransient,
		Err:  err,
	}
	if resp != nil {
		ge.HTTPStatus = resp.StatusCode
		switch resp.StatusCode {
		case http.StatusUnauthorized, http.StatusForbidden:
			ge.Kind = ErrKindAuth
		case http.StatusTooManyRequests:
			ge.Kind = ErrKindQuota
		case http.StatusBadRequest:
			ge.Kind = ErrKindInvalidRequest
		}
	}
	return ge
}

// isVoiceUnavailableText matches the server's setup rejection for a
// voice the model does not offer. lower must already be lowercased.
func isVoiceUnavailableText(lower string) bool {
	return strings.Contains(lower, "voice") && strings.Contains(lower, "not available")
}

func classifyWSError(op string, err error, resuming bool) error {
	ge := &Error{
		Op:   op,
		Kind: ErrKindTransient,
		Err:  err,
	}
	var ce *websocket.CloseError
	if errors.As(err, &ce) {
		ge.CloseCode = ce.Code
		lower := strings.ToLower(ce.Text)
		switch ce.Code {
		case websocket.ClosePolicyViolation: // 1008
			switch {
			case strings.Contains(lower, "quota") || strings.Contains(lower, "resource_exhausted"):
				ge.Kind = ErrKindQuota
			case resuming || strings.Contains(lower, "already connected") || strings.Contains(lower, "session"):
				ge.Kind = ErrKindSessionConflict
			case strings.Contains(lower, "api key") || strings.Contains(lower, "unauthenticated") || strings.Contains(lower, "permission"):
				ge.Kind = ErrKindAuth
			default:
				ge.Kind = ErrKindSessionConflict
			}
		case websocket.CloseInvalidFramePayloadData: // 1007
			// Native-audio Live sessions occasionally emit transient 1007
			// mid-stream (e.g. CONTENT_TYPE_AUDIO quirk); allow reconnect on
			// active reads while treating handshake/setup 1007 as non-transient.
			if op != "read" {
				if isVoiceUnavailableText(lower) {
					// e.g. "Requested voice api_name
					// 'zh-cn-techagent-1' is not available for model
					// models/gemini-2.5-flash-native-audio-latest" —
					// the voice/model pair is incompatible, but a
					// classic voice will work.
					ge.Kind = ErrKindVoiceUnavailable
				} else {
					ge.Kind = ErrKindInvalidRequest
				}
			}
		case websocket.CloseInternalServerErr: // 1011
			if strings.Contains(lower, "quota") || strings.Contains(lower, "resource_exhausted") {
				ge.Kind = ErrKindQuota
			}
		}
	}
	return ge
}
