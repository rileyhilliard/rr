package errors

import (
	"errors"
	"fmt"
	"strings"
)

// Error codes for categorizing errors
const (
	ErrConfig = "CONFIG"
	ErrSSH    = "SSH"
	ErrSync   = "SYNC"
	ErrLock   = "LOCK" // another run holds the lock, and the wait for it ran out (see ErrLockFailed)
	ErrExec   = "EXEC"

	// ErrConfigNotFound means no config file exists where one was expected
	// (as opposed to ErrConfig, which covers a config that exists but is invalid).
	ErrConfigNotFound = "CONFIG_NOT_FOUND"
	// ErrHostNotFound means a host name doesn't match any configured host.
	ErrHostNotFound = "HOST_NOT_FOUND"
	// ErrDependency means a required tool is missing locally or on the remote.
	ErrDependency = "DEPENDENCY"
	// ErrLockFailed means the host couldn't create, write or remove the lock,
	// as when lock.dir isn't writable. Waiting doesn't help, unlike with
	// ErrLock. A lock command that never ran, because the connection dropped,
	// is ErrSSH.
	ErrLockFailed = "LOCK_FAILED"
	// ErrInterrupted means the user stopped rr (Ctrl+C, SIGTERM) while it
	// waited for a lock or pulled files.
	ErrInterrupted = "INTERRUPTED"
	// ErrRateLimited means rr refused to ask a host again, because commands on
	// this machine have asked it too often in the last minute.
	ErrRateLimited = "RATE_LIMITED"
)

// Error represents a structured error with code, message, suggestion, and optional cause.
// Follows the ARCHITECTURE.md error message design:
//
//	✗ <What failed>
//
//	  <Why it failed - technical details>
//
//	  <How to fix it - actionable steps>
type Error struct {
	Code       string
	Message    string
	Suggestion string
	Cause      error
}

// New creates a new structured error with the given code, message, and suggestion.
func New(code, message, suggestion string) *Error {
	return &Error{
		Code:       code,
		Message:    message,
		Suggestion: suggestion,
	}
}

// Wrap wraps an existing error with a message, defaulting to ErrSSH code.
func Wrap(err error, message string) *Error {
	return &Error{
		Code:    ErrSSH,
		Message: message,
		Cause:   err,
	}
}

// WrapWithCode wraps an existing error with a specific code, message, and suggestion.
func WrapWithCode(err error, code, message, suggestion string) *Error {
	return &Error{
		Code:       code,
		Message:    message,
		Suggestion: suggestion,
		Cause:      err,
	}
}

// NewNotImplemented creates an error for commands that aren't implemented yet.
func NewNotImplemented(command string) *Error {
	return &Error{
		Code:       ErrExec,
		Message:    fmt.Sprintf("'%s' command not implemented yet", command),
		Suggestion: "This feature is coming soon",
	}
}

// Error implements the error interface with formatted output following ARCHITECTURE.md design.
func (e *Error) Error() string {
	var b strings.Builder

	// First line: failure symbol + main message
	b.WriteString(fmt.Sprintf("✗ %s\n", e.Message))

	// Include cause if present (why it failed)
	if e.Cause != nil {
		b.WriteString(fmt.Sprintf("\n  %s\n", e.Cause.Error()))
	}

	// Include suggestion if present (how to fix)
	if e.Suggestion != "" {
		b.WriteString(fmt.Sprintf("\n  %s\n", e.Suggestion))
	}

	return b.String()
}

// Unwrap returns the underlying cause for use with errors.Is/errors.As.
func (e *Error) Unwrap() error {
	return e.Cause
}

// IsCode checks if an error is a structured Error with the given code.
func IsCode(err error, code string) bool {
	if err == nil {
		return false
	}
	var rrErr *Error
	if errors.As(err, &rrErr) {
		return rrErr.Code == code
	}
	return false
}

// ExitError represents a non-zero exit code from a remote command.
// This allows commands to propagate exit codes without calling os.Exit directly,
// ensuring proper cleanup via defer statements.
type ExitError struct {
	Code int
}

// NewExitError creates a new ExitError with the given exit code.
func NewExitError(code int) *ExitError {
	return &ExitError{Code: code}
}

// Error implements the error interface.
func (e *ExitError) Error() string {
	return fmt.Sprintf("exit code %d", e.Code)
}

// GetExitCode extracts the exit code from an error if it's an ExitError.
// Returns 0 and false if the error is not an ExitError.
func GetExitCode(err error) (int, bool) {
	var exitErr *ExitError
	if errors.As(err, &exitErr) {
		return exitErr.Code, true
	}
	return 0, false
}
