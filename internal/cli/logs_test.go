package cli

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/rileyhilliard/rr/internal/errors"
	"github.com/rileyhilliard/rr/internal/parallel/logs"
)

// TestRunLogsList_Wording checks `rr logs list` describes the logs as coming
// from any run, since single runs and tasks write there, not only parallel
// tasks.
func TestRunLogsList_Wording(t *testing.T) {
	writeGlobalConfig(t, "version: 1\n")

	empty := captureStdout(t, func() { require.NoError(t, runLogsList(nil, nil)) })
	assert.Contains(t, empty, "Run a command or task to generate logs.")
	assert.NotContains(t, empty, "parallel")

	home, err := os.UserHomeDir()
	require.NoError(t, err)
	require.NoError(t, os.MkdirAll(filepath.Join(home, ".rr", "logs", "run-20260101-120000"), 0o755))

	listed := captureStdout(t, func() { require.NoError(t, runLogsList(nil, nil)) })
	assert.Contains(t, listed, "Recent Run Logs")
	assert.Contains(t, listed, "run-20260101-120000")
	assert.NotContains(t, listed, "Parallel")
}

// "Deleting all logs" followed by "Done." would be wrong while a run goes on.
func TestRunLogsClean_AllSaysWhatItKept(t *testing.T) {
	writeGlobalConfig(t, "version: 1\n")
	logsCleanAll = true
	t.Cleanup(func() { logsCleanAll = false })
	running, path, err := logs.OpenRunLog(ExpandLogsDir("~/.rr/logs"), "run")
	require.NoError(t, err)
	t.Cleanup(func() { _ = running.Close() })

	out := captureStdout(t, func() { require.NoError(t, runLogsClean(logsCleanCmd, nil)) })
	assert.Contains(t, out, "Kept 1 (still running or just started).")
	assert.FileExists(t, path)

	require.NoError(t, running.Close())
	out = captureStdout(t, func() { require.NoError(t, runLogsClean(logsCleanCmd, nil)) })
	assert.NotContains(t, out, "still running")
	assert.NoFileExists(t, path)
}

// --older deletes logs, so a value rr can't make sense of deletes nothing.
func TestParseDurationWithDays(t *testing.T) {
	for in, want := range map[string]time.Duration{"7d": 7 * 24 * time.Hour, "24h": 24 * time.Hour, "30m": 30 * time.Minute} {
		got, err := parseDurationWithDays(in)
		require.NoError(t, err, in)
		assert.Equal(t, want, got, in)
	}
	for _, in := range []string{"1oopsd", "1.5d", "d", "213504d", "99999999999999999999d", "7", ""} {
		_, err := parseDurationWithDays(in)
		assert.Error(t, err, in)
	}
}

// Without a usable --older the command must not fall back to another cleanup.
func TestRunLogsClean_RefusesAnOlderItCantUse(t *testing.T) {
	writeGlobalConfig(t, "version: 1\nlogs:\n  keep_days: 1\n")
	dir := filepath.Join(ExpandLogsDir("~/.rr/logs"), "run-20200101-120000")
	require.NoError(t, os.MkdirAll(dir, 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "output.log"), nil, 0o600))
	old := time.Now().Add(-90 * 24 * time.Hour)
	require.NoError(t, os.Chtimes(dir, old, old))
	older := logsCleanCmd.Flags().Lookup("older")
	t.Cleanup(func() {
		require.NoError(t, older.Value.Set(""))
		older.Changed = false
	})

	for _, value := range []string{"", "0d", "-1d", "1oopsd"} {
		require.NoError(t, logsCleanCmd.Flags().Set("older", value))
		err := runLogsClean(logsCleanCmd, nil)
		assert.True(t, errors.IsCode(err, errors.ErrConfig), "%q: got %v", value, err)
		assert.DirExists(t, dir, value)
	}
}
