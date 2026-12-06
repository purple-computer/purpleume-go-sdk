package purpleume

import (
	"fmt"
	"time"
)

// Error codes of the API (api/openapi.yaml, ErrorCode). The list can grow:
// APIError.Code keeps a code this version does not know exactly as the
// server sent it, so switch on the constants and fall back to
// APIError.Status in the default branch.
const (
	CodeInvalidRequest        = "invalid_request"
	CodeUnauthorized          = "unauthorized"
	CodeForbidden             = "forbidden"
	CodeAccountSuspended      = "account_suspended"
	CodeNotFound              = "not_found"
	CodeRateLimited           = "rate_limited"
	CodeLimitExceeded         = "limit_exceeded"
	CodeRegionUnknown         = "region_unknown"
	CodeRegionAtCapacity      = "region_at_capacity"
	CodeModerationUnavailable = "moderation_unavailable_in_region"
	CodePlanResolutionLimit   = "plan_resolution_limit"
	CodePaymentMethodRequired = "payment_method_required"
	CodeWebhookDisabled       = "webhook_disabled"
	CodeInternal              = "internal"
	CodeUnavailable           = "unavailable"
	// CodeUnknown is used when an error response carries no error envelope
	// (for example a proxy's HTML error page) and the status maps to no code.
	CodeUnknown = "unknown"
	// CodeInvalidResponse is used when the SDK cannot read a response: a 2xx
	// whose body is not the JSON the API documents, or a body larger than
	// 16 MiB. APIError.Status is the response's status. Like CodeUnknown, it
	// is not one of ErrorCodes.
	CodeInvalidResponse = "invalid_response"
)

// ErrorCodes returns every documented REST error code, in the order of the
// API document. CodeUnknown is not one of them.
func ErrorCodes() []string {
	return []string{
		CodeInvalidRequest, CodeUnauthorized, CodeForbidden, CodeAccountSuspended,
		CodeNotFound, CodeRateLimited, CodeLimitExceeded, CodeRegionUnknown,
		CodeRegionAtCapacity, CodeModerationUnavailable, CodePlanResolutionLimit, CodePaymentMethodRequired,
		CodeWebhookDisabled, CodeInternal, CodeUnavailable,
	}
}

// IsKnownErrorCode reports whether code is one of ErrorCodes.
func IsKnownErrorCode(code string) bool {
	for _, c := range ErrorCodes() {
		if c == code {
			return true
		}
	}
	return false
}

// APIError is an error response of the REST API. Use errors.As to get it.
type APIError struct {
	// Code is stable and machine-readable: one of the Code constants, or a
	// newer code passed through unchanged (see IsKnownErrorCode).
	Code string
	// Message is for humans and may change.
	Message string
	// Status is the HTTP status.
	Status int
	// RequestID identifies the request in purpleUMe's logs; quote it to support.
	RequestID string
	// RetryAfter is how long the server asked to wait (429, sometimes 503). Zero if not given.
	RetryAfter time.Duration

	cause error // why the response could not be read (CodeInvalidResponse)
}

// Unwrap returns why the response could not be read (for example the
// *json.SyntaxError behind CodeInvalidResponse), or nil.
func (e *APIError) Unwrap() error { return e.cause }

func (e *APIError) Error() string {
	s := fmt.Sprintf("purpleume: %s (HTTP %d): %s", e.Code, e.Status, e.Message)
	if e.RequestID != "" {
		s += " [request " + e.RequestID + "]"
	}
	return s
}

// ValidationError is an input the SDK rejected before doing anything.
type ValidationError struct {
	Field   string
	Message string
}

func (e *ValidationError) Error() string { return "purpleume: invalid " + e.Field + ": " + e.Message }

func invalid(field, msg string) error { return &ValidationError{Field: field, Message: msg} }
