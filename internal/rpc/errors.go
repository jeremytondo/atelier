package rpc

import (
	"context"
	"errors"
	"fmt"
	"slices"
)

// ErrorCode is the readable string code an error carries in error.data.code.
// Agents branch on it rather than on the numeric JSON-RPC code.
type ErrorCode string

// The error codes every method may return.
const (
	// CodeBadRequest: the request or its params are malformed, have an
	// unknown field, miss a required one, or hold a value of the wrong type.
	CodeBadRequest ErrorCode = "bad_request"
	// CodeNotFound: the method, or something a method was asked about,
	// doesn't exist.
	CodeNotFound ErrorCode = "not_found"
	// CodeNotSupported: the method needs another transport or a missing capability.
	CodeNotSupported ErrorCode = "not_supported"
	// CodeRefused: the call was understood and is supported, but not allowed.
	CodeRefused ErrorCode = "refused"
	// CodeTimeout: the call didn't finish in time.
	CodeTimeout ErrorCode = "timeout"
	// CodeUnavailable: a dependency was unreachable or the reply was invalid.
	CodeUnavailable ErrorCode = "unavailable"
	// CodeInternal: the server failed in a way the caller can't fix.
	CodeInternal ErrorCode = "internal"
)

// Standard JSON-RPC 2.0 numeric codes, and the implementation-defined ones
// (-32000 to -32099) the string codes map to.
const (
	rpcParseError     = -32700
	rpcInvalidRequest = -32600
	rpcMethodNotFound = -32601
	rpcInvalidParams  = -32602
	rpcInternalError  = -32603
	rpcRefused        = -32001
	rpcTimeout        = -32002
	rpcUnavailable    = -32003
	rpcNotFound       = -32004
	rpcNotSupported   = -32005
)

// errorCodes describes each string code for the catalog, in the order the
// catalog lists them.
var errorCodes = []ErrorCodeDoc{
	{CodeBadRequest, rpcInvalidParams, "The request or its params are malformed, have an unknown field, miss a required one, or hold a value of the wrong type. Fix the call; data.field names the field."},
	{CodeNotFound, rpcNotFound, "The method, or the thing it was asked about, doesn't exist. An unknown method uses JSON-RPC code -32601."},
	{CodeNotSupported, rpcNotSupported, "The method requires a compatible API revision, another transport or a capability that is unavailable to this caller."},
	{CodeRefused, rpcRefused, "The call is supported but not allowed, for example from this listener."},
	{CodeTimeout, rpcTimeout, "The call timed out. Before retrying a change, check whether it took effect."},
	{CodeUnavailable, rpcUnavailable, "The server or a dependency was unreachable, or the reply was invalid. Before retrying a change, check whether it took effect."},
	{CodeInternal, rpcInternalError, "The server failed in a way the caller can't fix."},
}

// rpcCode is the numeric code an error with this string code uses unless the
// dispatcher picks a more specific one, such as -32601 for an unknown method.
func (c ErrorCode) rpcCode() int {
	for _, doc := range errorCodes {
		if doc.Code == c {
			return doc.RPCCode
		}
	}
	return rpcInternalError
}

// Error is a JSON-RPC 2.0 error object. Handlers return one, through
// NewError or Errorf, to fail with a specific code; any other error a handler
// returns becomes what AsError makes of it.
type Error struct {
	Code    int       `json:"code"`
	Message string    `json:"message"`
	Data    ErrorData `json:"data"`
}

// ErrorData carries the readable string code and, when one field is to
// blame, its dotted path within params, such as "filter.topics[1]".
type ErrorData struct {
	// CLI recovery details when the first reply or a subsequent read is lost.
	Acceptance string    `json:"acceptance,omitempty"`
	JobID      string    `json:"job_id,omitempty"`
	Target     string    `json:"target,omitempty"`
	HostID     string    `json:"host_id,omitempty"`
	StateCheck string    `json:"state_check,omitempty"`
	Code       ErrorCode `json:"code"`
	Field      string    `json:"field,omitempty"`
}

// NewError returns an error with the string code, its numeric code and the
// message.
func NewError(code ErrorCode, message string) *Error {
	return &Error{Code: code.rpcCode(), Message: message, Data: ErrorData{Code: code}}
}

// Errorf returns an error with the string code and a formatted message.
func Errorf(code ErrorCode, format string, args ...any) *Error {
	return NewError(code, fmt.Sprintf(format, args...))
}

// WithField returns a copy of the error that names the field to blame.
func (e *Error) WithField(field string) *Error {
	c := *e
	c.Data.Field = field
	return &c
}

func (e *Error) Error() string {
	return fmt.Sprintf("%s: %s", e.Data.Code, e.Message)
}

// AsError turns any error into a wire error: an *Error as is, a context
// deadline as CodeTimeout, a canceled context, which the server's shutdown
// or the caller going away causes, as CodeUnavailable, and anything else as
// CodeInternal.
func AsError(err error) *Error {
	var rpcErr *Error
	switch {
	case errors.As(err, &rpcErr):
		if rpcErr == nil {
			return NewError(CodeInternal, "the method returned a nil *rpc.Error")
		}
		return rpcErr
	case errors.Is(err, context.DeadlineExceeded):
		return NewError(CodeTimeout, err.Error())
	case errors.Is(err, context.Canceled):
		return NewError(CodeUnavailable, "the request was canceled, or the server is shutting down: "+err.Error())
	default:
		return NewError(CodeInternal, err.Error())
	}
}

// Known reports whether c is one of the string codes in the catalog.
func (c ErrorCode) Known() bool {
	return slices.ContainsFunc(errorCodes, func(d ErrorCodeDoc) bool { return d.Code == c })
}
