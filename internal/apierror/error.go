package apierror

import (
	"errors"
	"net/http"
)

const (
	CodeEmailConflict         = "email_conflict"
	CodeForbidden             = "forbidden"
	CodeInternal              = "internal_error"
	CodeInvalidCredentials    = "invalid_credentials"
	CodeInvalidRequest        = "invalid_request"
	CodeMethodNotAllowed      = "method_not_allowed"
	CodeNotReady              = "service_not_ready"
	CodeRouteNotFound         = "route_not_found"
	CodeTokenNotFound         = "api_token_not_found"
	CodeTokenOwnerUnavailable = "token_owner_unavailable"
	CodeUnauthorized          = "unauthorized"
)

// Error carries an HTTP status and a stable public error contract.
type Error struct {
	Status  int
	Code    string
	Message string
	cause   error
}

func New(status int, code, message string) *Error {
	return &Error{Status: status, Code: code, Message: message}
}

func Wrap(cause error, status int, code, message string) *Error {
	return &Error{Status: status, Code: code, Message: message, cause: cause}
}

func (e *Error) Error() string {
	if e.cause != nil {
		return e.Message + ": " + e.cause.Error()
	}
	return e.Message
}

func (e *Error) Unwrap() error {
	return e.cause
}

// Public returns safe response fields and hides unknown internal errors.
func Public(err error) (status int, code, message string) {
	var apiErr *Error
	if errors.As(err, &apiErr) {
		return apiErr.Status, apiErr.Code, apiErr.Message
	}
	return http.StatusInternalServerError, CodeInternal, "internal server error"
}
