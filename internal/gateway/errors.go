package gateway

// ErrorCode is the stable, machine-readable classification returned to clients.
// HTTP status mapping lives in the httpapi layer so this package stays
// transport-agnostic.
type ErrorCode string

const (
	ErrBadRequest      ErrorCode = "bad_request"
	ErrUnauthorized    ErrorCode = "unauthorized"
	ErrAuthExpired     ErrorCode = "auth_expired"
	ErrRateLimited     ErrorCode = "rate_limited"
	ErrQuotaExceeded   ErrorCode = "quota_exceeded"
	ErrTimeout         ErrorCode = "timeout"
	ErrOverloaded      ErrorCode = "overloaded"
	ErrOutputTooLarge  ErrorCode = "output_too_large"
	ErrClientCancelled ErrorCode = "client_cancelled"
	ErrToolFailed      ErrorCode = "tool_failed"
	ErrInternal        ErrorCode = "internal"
)

// RunError is a classified failure carrying a stable code and a scrubbed,
// already-capped detail string safe to surface to the client.
type RunError struct {
	Code     ErrorCode
	Detail   string
	ExitCode int
}

func (e *RunError) Error() string {
	if e.Detail == "" {
		return string(e.Code)
	}
	return string(e.Code) + ": " + e.Detail
}

// NewRunError builds a RunError. Callers are responsible for scrubbing/capping
// detail before passing it in.
func NewRunError(code ErrorCode, detail string) *RunError {
	return &RunError{Code: code, Detail: detail}
}

// AsRunError returns err as a *RunError when possible, otherwise wraps it as an
// internal error. Never returns nil for a non-nil input.
func AsRunError(err error) *RunError {
	if err == nil {
		return nil
	}
	if re, ok := err.(*RunError); ok {
		return re
	}
	return &RunError{Code: ErrInternal, Detail: err.Error()}
}
