// Package errcode defines the stable tool error codes used by workspace-mcp.
package errcode

import (
	"errors"
	"fmt"
)

const (
	OutOfScope         = "OUT_OF_SCOPE"
	StaleRevision      = "STALE_REVISION"
	Busy               = "BUSY"
	Timeout            = "TIMEOUT"
	Unavailable        = "UNAVAILABLE"
	Conflict           = "CONFLICT"
	IncompleteSnapshot = "INCOMPLETE_SNAPSHOT"
)

// Error is a user-correctable tool error (returned as isError content, never as
// a protocol error).
type Error struct {
	Code    string `json:"code"`
	Message string `json:"message"`
	Details any    `json:"details,omitempty"`
}

func (e *Error) Error() string { return e.Code + ": " + e.Message }

func E(code, format string, args ...any) *Error {
	return &Error{Code: code, Message: fmt.Sprintf(format, args...)}
}

// As extracts an *Error from err.
func As(err error) (*Error, bool) {
	var e *Error
	if errors.As(err, &e) {
		return e, true
	}
	return nil, false
}
