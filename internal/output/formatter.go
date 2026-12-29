package output

import (
	"strings"

	"github.com/charmbracelet/lipgloss"
	"github.com/rileyhilliard/rr/internal/ui"
	"github.com/rileyhilliard/rr/internal/util"
)

// Formatter processes command output lines for display.
type Formatter interface {
	// Name returns the formatter identifier.
	Name() string

	// ProcessLine transforms a single line of output.
	// ANSI codes should pass through unchanged.
	ProcessLine(line string) string

	// Summary generates a final summary after command completion.
	// exitCode is the command's exit code (0 for success).
	Summary(exitCode int) string
}

// TestFailure represents a single test failure with location and message.
type TestFailure struct {
	TestName string
	// File and Line are where it failed, which can be in a fixture or a helper.
	File    string
	Line    int
	Message string
	// TestFile is the file the test is in, when that isn't File.
	TestFile string
	// TestFileUnknown is set when File may be another file than the test's, and
	// the output doesn't say which one the test is in.
	TestFileUnknown bool
}

// OwnFile returns the file the test is in, or "" when that isn't known.
func (f *TestFailure) OwnFile() string {
	switch {
	case f.TestFileUnknown:
		return ""
	case f.TestFile != "":
		return f.TestFile
	}
	return f.File
}

// TestSummaryProvider is an optional interface for formatters that track test results.
// Formatters implementing this interface can provide structured test failure data
// for enhanced summary display.
type TestSummaryProvider interface {
	// GetTestFailures returns the list of test failures collected during processing.
	GetTestFailures() []TestFailure
	// GetTestCounts returns (passed, failed, skipped, errors) counts.
	GetTestCounts() (passed, failed, skipped, errors int)
}

// NoTestsReporter is an optional interface for formatters that can distinguish
// "the runner explicitly reported collecting nothing" from "we parsed no
// results". Without it, a run that executed zero tests is indistinguishable
// from one where nothing failed, which lets a broken path filter or a bad
// working directory report success.
//
// Implementations must only report true on positive evidence in the *output*
// (pytest's "no tests ran", a zero "collected" line, jest's zero totals).
// Command-string framework detection is not evidence: "pip install pytest"
// scores as pytest but says nothing about tests.
type NoTestsReporter interface {
	// RanNothing reports whether the runner ran no tests at all.
	RanNothing() bool
}

// GenericFormatter provides simple passthrough with error highlighting.
type GenericFormatter struct {
	errorStyle lipgloss.Style
}

// NewGenericFormatter creates a formatter with default error styling.
func NewGenericFormatter() *GenericFormatter {
	return &GenericFormatter{
		errorStyle: lipgloss.NewStyle().Foreground(ui.ColorError),
	}
}

// Name returns "generic".
func (f *GenericFormatter) Name() string {
	return "generic"
}

// ProcessLine highlights error lines in red.
// Detects lines starting with "error:", "Error:", "ERROR", etc.
func (f *GenericFormatter) ProcessLine(line string) string {
	if isErrorLine(line) {
		return f.errorStyle.Render(line)
	}
	return line
}

// Summary returns a simple exit status message.
func (f *GenericFormatter) Summary(exitCode int) string {
	if exitCode == 0 {
		return ""
	}

	style := lipgloss.NewStyle().Foreground(ui.ColorError)
	return style.Render("Command failed with exit code " + util.Itoa(exitCode))
}

// isErrorLine checks if a line appears to be an error message.
func isErrorLine(line string) bool {
	lower := strings.ToLower(line)
	trimmed := strings.TrimSpace(lower)

	// Check for common error prefixes
	errorPrefixes := []string{
		"error:",
		"error ",
		"fatal:",
		"fatal ",
		"panic:",
		"exception:",
		"fail:",
		"failed:",
	}

	for _, prefix := range errorPrefixes {
		if strings.HasPrefix(trimmed, prefix) {
			return true
		}
	}

	// Check for all-caps ERROR anywhere in the line
	if strings.Contains(line, "ERROR") {
		return true
	}

	// Check for FAILED at start of line (common in test output)
	if strings.HasPrefix(strings.TrimSpace(line), "FAILED") {
		return true
	}

	return false
}
