package cli

import (
	"encoding/json"
	stderrors "errors"
	"io"
	"os"
	"slices"
	"strings"
	"time"

	"github.com/rileyhilliard/rr/internal/errors"
	"github.com/rileyhilliard/rr/internal/host"
	"github.com/rileyhilliard/rr/internal/output/formatters"
	"github.com/rileyhilliard/rr/pkg/sshutil"
)

// Machine mode flag - kept for backward compatibility (now a no-op since structured is default)
var machineMode bool

// prettyMode flag - when true, use human-readable output with spinners and colors
var prettyMode bool

// suppressPhases - when true, intermediate phase events are suppressed (result events still emitted)
var suppressPhases bool

// MachineMode returns true if machine-readable output is enabled.
// With structured output as default, this is always true unless --pretty is set.
func MachineMode() bool {
	return !prettyMode
}

// PrettyMode returns true if pretty (human-readable) output is enabled
func PrettyMode() bool {
	return prettyMode
}

// PhaseEvent represents a structured event emitted during workflow execution.
type PhaseEvent struct {
	Type     string                 `json:"type"`
	Phase    string                 `json:"phase,omitempty"`
	Status   string                 `json:"status"`
	Host     string                 `json:"host,omitempty"`
	Duration float64                `json:"duration_s,omitempty"`
	ExitCode *int                   `json:"exit_code,omitempty"`
	Error    string                 `json:"error,omitempty"`
	Details  map[string]interface{} `json:"details,omitempty"`
	TS       string                 `json:"ts"`
}

// WritePhaseEvent writes a structured phase event to stderr as a JSON line.
// It's safe to call from concurrent goroutines.
// Intermediate phase events (type "phase") are suppressed when --no-phases is set.
// Result events (type "result") are always emitted.
func WritePhaseEvent(event PhaseEvent) {
	if suppressPhases && event.Type == "phase" {
		return
	}
	event.TS = time.Now().UTC().Format(time.RFC3339)
	data, err := json.Marshal(event)
	if err != nil {
		return
	}
	// One write per event, so events from concurrent parallel workers
	// can't interleave within a line.
	os.Stderr.Write(append(data, '\n'))
}

// JSONEnvelope wraps command output in a consistent structure for machine parsing.
// All --json output should use this envelope.
type JSONEnvelope struct {
	Success bool        `json:"success"`
	Data    interface{} `json:"data,omitempty"`
	Error   *JSONError  `json:"error,omitempty"`
}

// JSONError provides structured error information for machine parsing.
type JSONError struct {
	Code       string      `json:"code"`
	Message    string      `json:"message"`
	Cause      string      `json:"cause,omitempty"` // the underlying error, when it adds to Message
	Suggestion string      `json:"suggestion,omitempty"`
	Details    interface{} `json:"details,omitempty"`
}

// Error codes for machine-readable output.
// These map to specific actions an LLM/automation can take.
const (
	ErrCodeConfigNotFound    = "CONFIG_NOT_FOUND"
	ErrCodeConfigInvalid     = "CONFIG_INVALID"
	ErrCodeHostNotFound      = "HOST_NOT_FOUND"
	ErrCodeSSHTimeout        = "SSH_TIMEOUT"
	ErrCodeSSHAuthFailed     = "SSH_AUTH_FAILED"
	ErrCodeSSHHostKey        = "SSH_HOST_KEY"
	ErrCodeSSHConnectionFail = "SSH_CONNECTION_FAILED"
	ErrCodeRsyncFailed       = "RSYNC_FAILED"
	ErrCodeLockHeld          = "LOCK_HELD"
	ErrCodeLockFailed        = "LOCK_FAILED"
	ErrCodeCommandFailed     = "COMMAND_FAILED"
	ErrCodeDependencyMissing = "DEPENDENCY_MISSING"
	ErrCodeInterrupted       = "INTERRUPTED"
	ErrCodeRateLimited       = "RATE_LIMITED"
	ErrCodeUnknown           = "UNKNOWN"
)

// WriteJSONSuccess writes a successful response with data to the writer.
func WriteJSONSuccess(w io.Writer, data interface{}) error {
	env := JSONEnvelope{
		Success: true,
		Data:    data,
	}
	return writeJSONEnvelope(w, env)
}

// writeJSONReport writes the data even on failure, with the error beside it.
func writeJSONReport(w io.Writer, data any, failure error) error {
	if failure == nil {
		return WriteJSONSuccess(w, data)
	}
	return writeFailedReport(w, data, ErrorToJSON(failure))
}

// writeFailedReport returns an ExitError: the document has reported the error, so
// run must not write it again.
func writeFailedReport(w io.Writer, data any, detail *JSONError) error {
	if err := writeJSONEnvelope(w, JSONEnvelope{Data: data, Error: detail}); err != nil {
		return err
	}
	return errors.NewExitError(1)
}

// hostReportError keeps the reasons with the report when no host answered.
func hostReportError(causes []error) error {
	return errors.WrapWithCode(stderrors.Join(causes...), errors.ErrSSH,
		"Couldn't reach any host",
		"Each host's error explains why. Run 'rr doctor' for a full diagnosis.")
}

// writeHostReport is writeJSONReport for a report that failed because no host
// answered: the error is always an SSH one.
func writeHostReport(w io.Writer, data any, failure error) error {
	if failure == nil {
		return WriteJSONSuccess(w, data)
	}
	detail := ErrorToJSON(failure)
	if detail.Code != ErrCodeSSHTimeout {
		detail.Code = ErrCodeSSHConnectionFail
	}
	return writeFailedReport(w, data, detail)
}

// WriteJSONFromError converts a Go error to a JSON error response. The
// returned error is always an ExitError(1): the envelope already reported
// the failure, so callers returning it up to Execute() get a non-zero exit
// without a duplicate error message.
func WriteJSONFromError(w io.Writer, err error) error {
	jsonErr := ErrorToJSON(err)
	env := JSONEnvelope{
		Success: false,
		Error:   jsonErr,
	}
	_ = writeJSONEnvelope(w, env)
	return errors.NewExitError(1)
}

// writeJSONEnvelope writes the envelope with consistent formatting.
func writeJSONEnvelope(w io.Writer, env JSONEnvelope) error {
	enc := json.NewEncoder(w)
	enc.SetIndent("", "  ")
	return enc.Encode(env)
}

// ErrorToJSON converts a Go error to a JSONError with appropriate code mapping.
// Uses errors.As() to properly handle wrapped errors.
func ErrorToJSON(err error) *JSONError {
	if err == nil {
		return nil
	}

	// Check if it's our structured error type (handles wrapped errors)
	var rrErr *errors.Error
	if stderrors.As(err, &rrErr) {
		detail := &JSONError{
			Code:       publicCode(rrErr),
			Message:    rrErr.Message,
			Cause:      causeText(rrErr),
			Suggestion: rrErr.Suggestion,
		}
		var refusal *lookRefusal
		if stderrors.As(err, &refusal) {
			detail.Details = map[string]int{"retry_after_seconds": refusal.retrySeconds}
		}
		return detail
	}

	// Check if it's a probe error (SSH-related, handles wrapped errors)
	var probeErr *host.ProbeError
	if stderrors.As(err, &probeErr) {
		return probeErrorToJSON(probeErr)
	}

	// Generic error
	return &JSONError{
		Code:    ErrCodeUnknown,
		Message: err.Error(),
	}
}

// internalToPublicCode maps each internal error code to its machine-readable
// public code. Errors are classified where they're created, so this is a pure
// lookup: message text never affects the result.
var internalToPublicCode = map[string]string{
	errors.ErrConfig:         ErrCodeConfigInvalid,
	errors.ErrConfigNotFound: ErrCodeConfigNotFound,
	errors.ErrHostNotFound:   ErrCodeHostNotFound,
	errors.ErrDependency:     ErrCodeDependencyMissing,
	errors.ErrSSH:            ErrCodeSSHConnectionFail,
	errors.ErrSync:           ErrCodeRsyncFailed,
	errors.ErrLock:           ErrCodeLockHeld,
	errors.ErrLockFailed:     ErrCodeLockFailed,
	errors.ErrExec:           ErrCodeCommandFailed,
	errors.ErrInterrupted:    ErrCodeInterrupted,
	errors.ErrRateLimited:    ErrCodeRateLimited,
}

// mapErrorCode maps an internal error code to its public code, or UNKNOWN.
func mapErrorCode(internalCode string) string {
	if code, ok := internalToPublicCode[internalCode]; ok {
		return code
	}
	return ErrCodeUnknown
}

// publicCode returns err's public code. A failed connection gets the code of
// its reason when every address failed for the same one.
func publicCode(err *errors.Error) string {
	code := mapErrorCode(err.Code)
	if err.Code != errors.ErrSSH {
		return code
	}
	if codes := probeCodes(err.Cause); len(codes) == 1 {
		return codes[0]
	}
	return code
}

// probeCodes returns the different codes of the failed probes under err.
func probeCodes(err error) []string {
	if err == sshutil.ErrNoAnswer { //nolint:errorlint // walks the chain itself
		return []string{ErrCodeSSHTimeout}
	}
	switch e := err.(type) { //nolint:errorlint // walks the chain itself
	case *host.ProbeError:
		return []string{probeCode(e.Reason)}
	case interface{ Unwrap() []error }:
		var codes []string
		for _, one := range e.Unwrap() {
			oneCodes := probeCodes(one)
			if len(oneCodes) == 0 {
				oneCodes = []string{ErrCodeSSHConnectionFail}
			}
			for _, code := range oneCodes {
				if !slices.Contains(codes, code) {
					codes = append(codes, code)
				}
			}
		}
		return codes
	case interface{ Unwrap() error }:
		return probeCodes(e.Unwrap())
	case interface{ Timeout() bool }:
		// The monitor also returns raw dial and context timeouts.
		if e.Timeout() {
			return []string{ErrCodeSSHTimeout}
		}
	}
	return nil
}

// probeCode maps the reason a probe failed to its public code.
func probeCode(reason host.ProbeFailReason) string {
	switch reason {
	case host.ProbeFailTimeout:
		return ErrCodeSSHTimeout
	case host.ProbeFailAuth:
		return ErrCodeSSHAuthFailed
	case host.ProbeFailHostKey:
		return ErrCodeSSHHostKey
	default:
		return ErrCodeSSHConnectionFail
	}
}

// causeText returns what's at the bottom of err, on one line. It's empty when
// err's message already says it. The messages in between are left out: they
// can hold a whole command that rr ran, and err's own message is the summary.
func causeText(err *errors.Error) string {
	if err.Cause == nil {
		return ""
	}
	text := string(formatters.StripANSI([]byte(rootText(err.Cause))))
	text = strings.Join(strings.Fields(text), " ")
	if strings.Contains(err.Message, text) {
		return ""
	}
	return text
}

// rootText returns the text of the error at the bottom of err. Errors joined
// together (one per host or alias) each keep their message, to say which one
// failed how.
func rootText(err error) string {
	switch e := err.(type) { //nolint:errorlint // walks the chain itself
	case *host.ProbeError:
		return e.Error()
	case interface{ Unwrap() []error }:
		var texts []string
		for _, one := range e.Unwrap() {
			text := rootText(one)
			if s, ok := one.(*errors.Error); ok && s.Cause != nil { //nolint:errorlint // see above
				text = s.Message + ": " + text
			}
			texts = append(texts, text)
		}
		return strings.Join(texts, "; ")
	case *errors.Error:
		if e.Cause == nil {
			return e.Message
		}
		return rootText(e.Cause)
	}
	var structured *errors.Error
	if stderrors.As(err, &structured) {
		return rootText(structured)
	}
	return err.Error()
}

// probeErrorToJSON converts a probe error to JSON with specific SSH error codes.
func probeErrorToJSON(probeErr *host.ProbeError) *JSONError {
	var suggestion string

	switch probeErr.Reason {
	case host.ProbeFailTimeout:
		suggestion = "Check if host is reachable: ping the hostname"
	case host.ProbeFailAuth:
		suggestion = "Deploy SSH key: ssh-copy-id " + sshutil.SSHCommandTarget(probeErr.SSHAlias)
	case host.ProbeFailHostKey:
		// Only reached without a structured cause from the dial, so this
		// can't know the host's known_hosts settings: point at the check.
		suggestion = "See why the host key isn't trusted: ssh -v " + sshutil.SSHCommandTarget(probeErr.SSHAlias) + ". rr follows StrictHostKeyChecking and UserKnownHostsFile for the host in ~/.ssh/config"
	case host.ProbeFailDNS:
		suggestion = "Check hostname spelling and SSH config"
	case host.ProbeFailRefused, host.ProbeFailConnReset, host.ProbeFailUnreachable:
		suggestion = "Check if SSH server is running and host is reachable"
	}

	return &JSONError{
		Code:       probeCode(probeErr.Reason),
		Message:    probeErr.Error(),
		Suggestion: suggestion,
		Details: map[string]interface{}{
			"reason": probeErr.Reason.String(),
			"alias":  probeErr.SSHAlias,
		},
	}
}
