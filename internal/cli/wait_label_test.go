//go:build !windows

package cli

import (
	"strings"
	"testing"
	"testing/synctest"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/rileyhilliard/rr/internal/config"
	"github.com/rileyhilliard/rr/internal/errors"
	"github.com/rileyhilliard/rr/internal/ui"
)

// withStdoutWidth makes stdout a terminal with this many columns for rr's waits,
// or none when it's 0.
func withStdoutWidth(t *testing.T, columns int) {
	t.Helper()
	prev := stdoutWidth
	stdoutWidth = func() int { return columns }
	t.Cleanup(func() { stdoutWidth = prev })
}

// outputLines are the lines of stdout that say something about a wait, as they
// end up on a terminal.
func outputLines(stdout string) []string {
	var lines []string
	for _, line := range strings.Split(stdout, "\n") {
		line = strings.TrimSpace(line[strings.LastIndexAny(line, "\r")+1:])
		line = strings.TrimPrefix(line, "\x1b[K")
		if strings.Contains(line, "aiting up to") {
			lines = append(lines, line)
		}
	}
	return lines
}

// A run that waits for its only host gives the reason where there's room: in the
// spinner, which prints its label when it's done, or on a line before it.
func TestRun_WaitFitsTheTerminal(t *testing.T) {
	const reason = "Waiting up to 300ms for the lock on dev: 'rr test (other run)' held by "
	const short = ui.SymbolFail + " Waiting up to 300ms for dev "
	tests := []struct {
		name    string
		columns int
		want    []string // how each line about the wait starts
	}{
		{"no terminal", 0, []string{ui.SymbolFail + " " + reason}},
		{"a wide one", 400, []string{ui.SymbolFail + " " + reason}},
		{"a narrow one", 80, []string{reason, short}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			withPrettyOutput(t)
			withStdoutWidth(t, tt.columns)
			projectDir, lockCfg := writeMachineLockConfigs(t, "[dev]")
			t.Chdir(projectDir)
			holdMachineLock(t, lockCfg)

			var err error
			stdout, _ := runCaptured(t, func() { _, err = Run(RunOptions{Command: "true"}) })

			require.True(t, errors.IsCode(err, errors.ErrLock), "got %v", err)
			lines := outputLines(stdout)
			require.Len(t, lines, len(tt.want), stdout)
			for i, want := range tt.want {
				assert.True(t, strings.HasPrefix(lines[i], want), "%q starts with %q", lines[i], want)
			}
		})
	}
}

// The same for several hosts, which the run asks again and again. That doesn't
// repeat the reason.
func TestRoundRobinWait_WaitFitsTheTerminal(t *testing.T) {
	a, b, me := comer{dir: "/rr/a", slots: 2}, comer{dir: "/rr/b", slots: 2}, comer{dir: "/rr/me", slots: 2}
	const reason = "Waiting up to 20s for a free slot on one, which has all 2 in use: 'run in /rr/a' held by "
	tests := []struct {
		name    string
		columns int
		want    []string
	}{
		{"no terminal", 0, []string{ui.SymbolFail + " " + reason}},
		{"a narrow one", 80, []string{reason, ui.SymbolFail + " Waiting up to 20s for one of 2 hosts "}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				withPrettyOutput(t)
				withStdoutWidth(t, tt.columns)
				p := newHostPool(t, "one", "two")
				p.occupy("one", a, b)
				p.occupy("two", a, b)

				var err error
				stdout, _ := runCaptured(t, func() {
					_, err = p.run(p.workflow(me, config.LocalFallbackNever), me, "one", "two")
				})

				require.True(t, errors.IsCode(err, errors.ErrLock), "got %v", err)
				lines := outputLines(stdout)
				require.Len(t, lines, len(tt.want), stdout)
				for i, want := range tt.want {
					assert.True(t, strings.HasPrefix(lines[i], want), "%q starts with %q", lines[i], want)
				}
			})
		})
	}
}

// The label goes up to the last column that the spinner can clear, and a reason
// that gets shorter goes back into it.
func TestWaitLabel_Show(t *testing.T) {
	withStdoutWidth(t, 80)
	fits, tooLong := strings.Repeat("é", 51), strings.Repeat("é", 52)
	spinner := ui.NewSpinner("")
	label := &waitLabel{}
	show := func(reason string) (printed, shown string) {
		printed = captureStdout(t, func() { label.show(spinner, reason, "short") })
		return printed, spinner.Label()
	}

	printed, shown := show(fits)
	assert.Empty(t, printed)
	assert.Equal(t, fits, shown)

	printed, shown = show(tooLong)
	assert.Equal(t, 1, strings.Count(printed, tooLong))
	assert.Equal(t, "short", shown)

	printed, shown = show(tooLong + "er")
	assert.Empty(t, printed, "the first one is still there")
	assert.Equal(t, "short", shown)

	_, shown = show(fits)
	assert.Equal(t, fits, shown)
}
