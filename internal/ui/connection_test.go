package ui

import (
	"bytes"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestNewConnectionDisplay(t *testing.T) {
	var buf bytes.Buffer
	cd := NewConnectionDisplay(&buf)
	assert.NotNil(t, cd)
}

func TestConnectionStatusString(t *testing.T) {
	tests := []struct {
		status ConnectionStatus
		want   string
	}{
		{StatusTrying, "trying"},
		{StatusSuccess, "connected"},
		{StatusTimeout, "timeout"},
		{StatusRefused, "refused"},
		{StatusUnreachable, "unreachable"},
		{StatusAuthFailed, "auth failed"},
		{StatusFailed, "failed"},
		{ConnectionStatus(99), "unknown"},
	}

	for _, tt := range tests {
		t.Run(tt.want, func(t *testing.T) {
			assert.Equal(t, tt.want, tt.status.String())
		})
	}
}

func TestConnectionDisplayAddAttemptTimeout(t *testing.T) {
	var buf bytes.Buffer
	cd := NewConnectionDisplay(&buf)

	// Don't start spinner for this test to avoid async output
	cd.AddAttempt("mini-local", StatusTimeout, 2*time.Second, "")

	output := buf.String()
	assert.Contains(t, output, SymbolPending)
	assert.Contains(t, output, "mini-local")
	assert.Contains(t, output, "timeout")
}

func TestConnectionDisplayAddAttemptSuccess(t *testing.T) {
	var buf bytes.Buffer
	cd := NewConnectionDisplay(&buf)

	cd.AddAttempt("mini", StatusSuccess, 300*time.Millisecond, "")

	output := buf.String()
	assert.Contains(t, output, SymbolComplete)
	assert.Contains(t, output, "mini")
	assert.Contains(t, output, "0.3s")
}

func TestConnectionDisplayAddAttemptRefused(t *testing.T) {
	var buf bytes.Buffer
	cd := NewConnectionDisplay(&buf)

	cd.AddAttempt("gpu-box", StatusRefused, 0, "")

	output := buf.String()
	assert.Contains(t, output, SymbolPending)
	assert.Contains(t, output, "gpu-box")
	assert.Contains(t, output, "refused")
}

func TestConnectionDisplayAddAttemptUnreachable(t *testing.T) {
	var buf bytes.Buffer
	cd := NewConnectionDisplay(&buf)

	cd.AddAttempt("remote-server", StatusUnreachable, 0, "")

	output := buf.String()
	assert.Contains(t, output, SymbolPending)
	assert.Contains(t, output, "remote-server")
	assert.Contains(t, output, "unreachable")
}

func TestConnectionDisplayAddAttemptAuthFailed(t *testing.T) {
	var buf bytes.Buffer
	cd := NewConnectionDisplay(&buf)

	cd.AddAttempt("secure-host", StatusAuthFailed, 0, "")

	output := buf.String()
	assert.Contains(t, output, SymbolPending)
	assert.Contains(t, output, "secure-host")
	assert.Contains(t, output, "auth failed")
}

func TestConnectionDisplayAddAttemptFailed(t *testing.T) {
	var buf bytes.Buffer
	cd := NewConnectionDisplay(&buf)

	cd.AddAttempt("broken-host", StatusFailed, 0, "custom error")

	output := buf.String()
	assert.Contains(t, output, SymbolPending)
	assert.Contains(t, output, "broken-host")
	assert.Contains(t, output, "custom error")
}

func TestConnectionDisplayQuietMode(t *testing.T) {
	var buf bytes.Buffer
	cd := NewConnectionDisplay(&buf)
	cd.SetQuiet(true)

	// Add attempts in quiet mode - they should NOT appear in output
	cd.AddAttempt("mini-local", StatusTimeout, 2*time.Second, "")
	cd.AddAttempt("mini", StatusSuccess, 300*time.Millisecond, "")

	// In quiet mode, nothing should be written during AddAttempt
	assert.Empty(t, buf.String())

	// But attempts should still be tracked
	attempts := cd.Attempts()
	require.Len(t, attempts, 2)
}

func TestConnectionDisplayAttempts(t *testing.T) {
	var buf bytes.Buffer
	cd := NewConnectionDisplay(&buf)

	cd.AddAttempt("host1", StatusTimeout, 2*time.Second, "")
	cd.AddAttempt("host2", StatusRefused, 0, "")
	cd.AddAttempt("host3", StatusSuccess, 500*time.Millisecond, "")

	attempts := cd.Attempts()
	require.Len(t, attempts, 3)

	assert.Equal(t, "host1", attempts[0].Alias)
	assert.Equal(t, StatusTimeout, attempts[0].Status)

	assert.Equal(t, "host2", attempts[1].Alias)
	assert.Equal(t, StatusRefused, attempts[1].Status)

	assert.Equal(t, "host3", attempts[2].Alias)
	assert.Equal(t, StatusSuccess, attempts[2].Status)
}

// Visual output tests - these verify the expected output format

func TestConnectionDisplayOutputFormat_SingleSuccess(t *testing.T) {
	var buf bytes.Buffer
	cd := NewConnectionDisplay(&buf)

	cd.AddAttempt("mini", StatusSuccess, 300*time.Millisecond, "")

	output := buf.String()

	// Expected format:   ● mini                                                  0.3s
	assert.Contains(t, output, SymbolComplete)
	assert.Contains(t, output, "mini")
	assert.Contains(t, output, "0.3s")
	assert.True(t, strings.HasPrefix(output, "  "), "should be indented")
}

func TestConnectionDisplayOutputFormat_FallbackChain(t *testing.T) {
	var buf bytes.Buffer
	cd := NewConnectionDisplay(&buf)

	// Simulate a fallback chain where first host times out
	cd.AddAttempt("mini-local", StatusTimeout, 2*time.Second, "")
	cd.AddAttempt("mini-tailscale", StatusSuccess, 300*time.Millisecond, "")

	output := buf.String()
	lines := strings.Split(strings.TrimSpace(output), "\n")

	require.Len(t, lines, 2, "expected 2 lines of output")

	// First line: timeout
	assert.Contains(t, lines[0], SymbolPending)
	assert.Contains(t, lines[0], "mini-local")
	assert.Contains(t, lines[0], "timeout")

	// Second line: success
	assert.Contains(t, lines[1], SymbolComplete)
	assert.Contains(t, lines[1], "mini-tailscale")
	assert.Contains(t, lines[1], "0.3s")
}

func TestConnectionDisplayOutputFormat_AllFailed(t *testing.T) {
	var buf bytes.Buffer
	cd := NewConnectionDisplay(&buf)

	cd.AddAttempt("host1", StatusTimeout, 5*time.Second, "")
	cd.AddAttempt("host2", StatusRefused, 0, "")
	cd.AddAttempt("host3", StatusUnreachable, 0, "")

	output := buf.String()
	lines := strings.Split(strings.TrimSpace(output), "\n")

	require.Len(t, lines, 3, "expected 3 lines of output")

	// All should have pending symbol (failure indicator for sub-items)
	for _, line := range lines {
		assert.Contains(t, line, SymbolPending)
		// Lines are indented but may have ANSI escape codes before the spaces
		// So just check that the symbol and content are present
		assert.Contains(t, line, "host")
	}
}

// Test that attempts are properly copied to prevent mutation
func TestConnectionDisplayAttemptsCopy(t *testing.T) {
	var buf bytes.Buffer
	cd := NewConnectionDisplay(&buf)
	cd.SetQuiet(true)

	cd.AddAttempt("host1", StatusSuccess, 100*time.Millisecond, "")

	attempts1 := cd.Attempts()
	attempts2 := cd.Attempts()

	// Modify one copy
	attempts1[0].Alias = "modified"

	// Other copy should be unchanged
	assert.NotEqual(t, attempts1[0].Alias, attempts2[0].Alias)
}

func TestConnectionDisplaySuccessLocal(t *testing.T) {
	var buf bytes.Buffer
	cd := NewConnectionDisplay(&buf)
	cd.SetQuiet(true)

	cd.SuccessLocal("all remote hosts locked")

	assert.Contains(t, buf.String(), "Running locally (all remote hosts locked)")
	assert.NotContains(t, buf.String(), "unreachable")
}
