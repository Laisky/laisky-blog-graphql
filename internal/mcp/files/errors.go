package files

import (
	"context"
	"fmt"

	errors "github.com/Laisky/errors/v2"
)

// ErrorCode identifies a machine-stable file error code.
type ErrorCode string

const (
	ErrCodeNotFound         ErrorCode = "NOT_FOUND"
	ErrCodeAlreadyExists    ErrorCode = "ALREADY_EXISTS"
	ErrCodeIsDirectory      ErrorCode = "IS_DIRECTORY"
	ErrCodeNotDirectory     ErrorCode = "NOT_DIRECTORY"
	ErrCodeInvalidArgument  ErrorCode = "INVALID_ARGUMENT"
	ErrCodeInvalidPath      ErrorCode = "INVALID_PATH"
	ErrCodeInvalidOffset    ErrorCode = "INVALID_OFFSET"
	ErrCodeInvalidQuery     ErrorCode = "INVALID_QUERY"
	ErrCodeNotEmpty         ErrorCode = "NOT_EMPTY"
	ErrCodePermissionDenied ErrorCode = "PERMISSION_DENIED"
	ErrCodePayloadTooLarge  ErrorCode = "PAYLOAD_TOO_LARGE"
	ErrCodeQuotaExceeded    ErrorCode = "QUOTA_EXCEEDED"
	ErrCodeRateLimited      ErrorCode = "RATE_LIMITED"
	ErrCodeResourceBusy     ErrorCode = "RESOURCE_BUSY"
	ErrCodeRequestCanceled  ErrorCode = "REQUEST_CANCELED"
	ErrCodeRequestTimeout   ErrorCode = "REQUEST_TIMEOUT"
	ErrCodeSearchBackend    ErrorCode = "SEARCH_BACKEND_ERROR"
)

// Error captures a typed file error with retryability metadata.
type Error struct {
	Code      ErrorCode
	Message   string
	Retryable bool
	cause     error
}

// Error returns the error message.
func (e *Error) Error() string {
	if e == nil {
		return "file error: <nil>"
	}
	if e.Message == "" {
		return fmt.Sprintf("file error: %s", e.Code)
	}
	return e.Message
}

// Unwrap preserves the underlying context sentinel for local callers.
func (e *Error) Unwrap() error { return e.cause }

func callerAdmissionError(err error) *Error {
	code, message := ErrCodeRequestCanceled, "request canceled before file mutation"
	if errors.Is(err, context.DeadlineExceeded) {
		code, message = ErrCodeRequestTimeout, "request deadline exceeded before file mutation"
	}
	return &Error{Code: code, Message: message, cause: err}
}

// IsExpectedError identifies an ordinary rejection by typed code, not by error
// text or by an unqualified context error from a downstream dependency.
func IsExpectedError(err error) bool {
	wire, ok := AsError(err)
	if !ok {
		return false
	}
	switch wire.Code {
	case ErrCodeNotFound, ErrCodeAlreadyExists, ErrCodeIsDirectory, ErrCodeNotDirectory,
		ErrCodeInvalidArgument, ErrCodeInvalidPath, ErrCodeInvalidOffset, ErrCodeInvalidQuery,
		ErrCodeNotEmpty, ErrCodePermissionDenied, ErrCodePayloadTooLarge, ErrCodeQuotaExceeded,
		ErrCodeRateLimited, ErrCodeResourceBusy, ErrCodeVersionConflict, ErrCodePreconditionRequired,
		ErrCodeRevisionExhausted, ErrCodeInvalidContent, ErrCodeRequestCanceled, ErrCodeRequestTimeout:
		return true
	default:
		return false
	}
}

// NewError constructs a typed file error.
func NewError(code ErrorCode, message string, retryable bool) *Error {
	return &Error{Code: code, Message: message, Retryable: retryable}
}

// AsError extracts a typed file error from the error chain.
func AsError(err error) (*Error, bool) {
	if err == nil {
		return nil, false
	}
	var failure *mutationFailureError
	if errors.As(err, &failure) {
		return NewError(ErrCodeSearchBackend, "internal error", false), true
	}
	var typed *Error
	if errors.As(err, &typed) {
		return typed, true
	}
	return nil, false
}

// IsCode reports whether the error chain contains the given code.
func IsCode(err error, code ErrorCode) bool {
	if err == nil {
		return false
	}
	if typed, ok := AsError(err); ok {
		return typed.Code == code
	}
	return false
}
