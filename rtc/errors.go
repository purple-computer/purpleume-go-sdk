package rtc

import (
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"time"

	"github.com/coder/websocket"
)

// ErrorCode says what went wrong. Codes the server adds later are passed
// through unchanged.
type ErrorCode string

// Error codes.
const (
	CodeInvalidToken     ErrorCode = "invalid_token"      // the token is not a connection token
	CodeInvalidRequest   ErrorCode = "invalid_request"    // an argument is not valid
	CodeUnauthorized     ErrorCode = "unauthorized"       // the token was rejected or has expired
	CodeForbidden        ErrorCode = "forbidden"          // the token or the server does not allow it
	CodeAccountSuspended ErrorCode = "account_suspended"  // the purpleUMe account is suspended
	CodeLimitExceeded    ErrorCode = "limit_exceeded"     // see Error.Limit
	CodeRateLimited      ErrorCode = "rate_limited"       // see Error.RetryAfter
	CodeRegionAtCapacity ErrorCode = "region_at_capacity" // no room for more participants now
	CodeNotConnected     ErrorCode = "not_connected"      // the room is not connected, or the track is gone
	CodeNotFound         ErrorCode = "not_found"          // nobody a message was addressed to is in the room
	CodeConnectionFailed ErrorCode = "connection_failed"  // the server could not be reached, or the connection broke
	CodeTimeout          ErrorCode = "timeout"            // no reply in time
	CodeInternal         ErrorCode = "internal"           // a fault on the server or in this package
)

// Error is the error type of this package. Use errors.As to get at it.
// Errors of a context (context.Canceled, context.DeadlineExceeded) are
// returned as they are.
type Error struct {
	Code    ErrorCode
	Message string
	// Reason refines Code where the server gives one
	// (docs: signaling protocol, section 5.3). When the server removed this
	// participant it is the reason it gave (kicked, banned, moderation,
	// room_closed, replaced, account_suspended, free_allowance_exhausted).
	Reason string
	// Limit names the limit that was hit, with CodeLimitExceeded.
	Limit string
	// RetryAfter is how long the server asks to wait, or zero.
	RetryAfter time.Duration
	Err        error
}

func (e *Error) Error() string {
	s := "purpleume/rtc: " + string(e.Code) + ": " + e.Message
	if e.Err != nil {
		s += ": " + e.Err.Error()
	}
	return s
}

// Unwrap returns the cause, if there is one.
func (e *Error) Unwrap() error { return e.Err }

func errf(code ErrorCode, format string, args ...any) *Error {
	return &Error{Code: code, Message: fmt.Sprintf(format, args...)}
}

func wrapErr(code ErrorCode, message string, err error) *Error {
	var e *Error
	if errors.As(err, &e) {
		return e
	}
	return &Error{Code: code, Message: message, Err: err}
}

var codeShape = regexp.MustCompile(`^[a-z][a-z0-9_]{0,63}$`)

// publicCode folds the codes that exist only on the wire into public ones.
func publicCode(wire string) ErrorCode {
	switch wire {
	case "token_expired", "region_mismatch":
		return CodeUnauthorized
	case "banned":
		return CodeForbidden
	case "not_found":
		return CodeNotConnected
	case "negotiation_failed":
		return CodeConnectionFailed
	}
	if !codeShape.MatchString(wire) {
		return CodeInternal
	}
	return ErrorCode(wire)
}

func wireErr(w *wireMessage) *Error {
	e := &Error{Code: publicCode(w.Code), Message: w.Message, Reason: w.Reason, Limit: w.Limit}
	if w.RetryAfter > 0 {
		e.RetryAfter = time.Duration(w.RetryAfter * float64(time.Second))
	}
	if e.Message == "" {
		e.Message = "server error " + w.Code
	}
	return e
}

// closeCode of a connection that ended without one.
const closeAbnormal = 1006

// closeInfo is how a WebSocket ended.
type closeInfo struct {
	code int
	// fatal is the error message that preceded the close, kicked the
	// announcement of a removal; nil without one.
	fatal, kicked *wireMessage
	err           error
}

func closeInfoOf(err error) closeInfo {
	code := int(websocket.CloseStatus(err))
	if code <= 0 {
		code = closeAbnormal
	}
	return closeInfo{code: code, err: err}
}

// settle stands in for a close frame that did not arrive: a fatal error says
// what the close code would have been. Without it the connection would be
// taken as merely lost and resumed.
func (c *closeInfo) settle() {
	if c.code == closeAbnormal && c.fatal != nil {
		c.code = closeCodeForWire(c.fatal.Code)
	}
}

// closeCodeForWire is the close code that follows a fatal error.
func closeCodeForWire(code string) int {
	switch code {
	case "invalid_request":
		return 4400
	case "unauthorized", "token_expired", "region_mismatch":
		return 4401
	// Only fatal errors come here; a fatal forbidden is a refused join.
	case "forbidden", "account_suspended", "banned", "limit_exceeded":
		return 4403
	case "rate_limited":
		return 4429
	case "region_at_capacity":
		return 4503
	}
	return 1011
}

func (c closeInfo) retryAfter() time.Duration {
	if c.fatal != nil {
		return wireErr(c.fatal).RetryAfter
	}
	return 0
}

// error is the public error for a connection that ended with c.
func (c closeInfo) error(message string) *Error {
	if c.fatal != nil {
		return wireErr(c.fatal)
	}
	code := CodeConnectionFailed
	switch c.code {
	case 4400:
		code = CodeInvalidRequest
	case 4401:
		code = CodeUnauthorized
	case 4000, 4001, 4003, 4403:
		code = CodeForbidden
	case 4429:
		code = CodeRateLimited
	case 4503:
		code = CodeRegionAtCapacity
	}
	reason := ""
	if c.kicked != nil {
		reason = c.kicked.Reason
		if c.kicked.Message != "" {
			message = c.kicked.Message
		}
	}
	return &Error{Code: code, Message: fmt.Sprintf("%s (close code %d)", message, c.code), Reason: reason}
}

// dialFailure is a WebSocket to rawURL that did not open. The message names
// the host and the usual cause: where plain HTTPS passes, a proxy or a firewall
// can still stop WebSocket connections. The cause stays wrapped in the error.
func dialFailure(rawURL string, resp *http.Response, err error) (closeInfo, *Error) {
	if resp != nil && resp.StatusCode == http.StatusTooManyRequests {
		e := errf(CodeRateLimited, "too many connections from this address")
		if s, perr := strconv.Atoi(resp.Header.Get("Retry-After")); perr == nil && s > 0 {
			e.RetryAfter = time.Duration(s) * time.Second
		}
		return closeInfo{code: 4429}, e
	}
	message := "the server could not be reached"
	if u, perr := url.Parse(rawURL); perr == nil && u.Host != "" {
		message += ": no WebSocket connection to " + u.Host
	}
	message += ". A proxy or a firewall may be blocking it"
	return closeInfo{code: closeAbnormal, err: err}, wrapErr(CodeConnectionFailed, message, err)
}
