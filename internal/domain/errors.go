package domain

import (
	"errors"
	"fmt"
	"net/http"
)

var (
	ErrNotFound     = errors.New("resource not found")
	ErrConflict     = errors.New("resource conflict")
	ErrInvalidInput = errors.New("invalid input")
	ErrInvalidState = errors.New("invalid state transition")
)

// APIError carries an HTTP status code and Ironic fault metadata.
type APIError struct {
	StatusCode int
	FaultCode  string
	Message    string
	Err        error
}

func (e *APIError) Error() string {
	if e.Message != "" {
		return e.Message
	}
	if e.Err != nil {
		return e.Err.Error()
	}
	return http.StatusText(e.StatusCode)
}

func (e *APIError) Unwrap() error { return e.Err }

func NotFound(format string, args ...any) *APIError {
	return &APIError{
		StatusCode: http.StatusNotFound,
		FaultCode:  "Client",
		Message:    fmt.Sprintf(format, args...),
		Err:        ErrNotFound,
	}
}

func Conflict(format string, args ...any) *APIError {
	return &APIError{
		StatusCode: http.StatusConflict,
		FaultCode:  "Client",
		Message:    fmt.Sprintf(format, args...),
		Err:        ErrConflict,
	}
}

func BadRequest(format string, args ...any) *APIError {
	return &APIError{
		StatusCode: http.StatusBadRequest,
		FaultCode:  "Client",
		Message:    fmt.Sprintf(format, args...),
		Err:        ErrInvalidInput,
	}
}

func NotAcceptable(format string, args ...any) *APIError {
	return &APIError{
		StatusCode: http.StatusNotAcceptable,
		FaultCode:  "Client",
		Message:    fmt.Sprintf(format, args...),
		Err:        ErrInvalidInput,
	}
}
