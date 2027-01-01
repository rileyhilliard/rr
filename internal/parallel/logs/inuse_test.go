package logs

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/rileyhilliard/rr/internal/config"
)

// makeOld sets dir's modification time to days ago.
func makeOld(t *testing.T, dir string) {
	t.Helper()
	old := time.Now().Add(-48 * time.Hour)
	require.NoError(t, os.Chtimes(dir, old, old))
}

// A run's result points to its log, and its test summary is read from it, so
// no cleanup may take the log before the run ends (#372). An rr that was killed
// doesn't protect its log.
func TestCleanup_KeepsTheLogOfARunStillGoing(t *testing.T) {
	cleanups := map[string]func(baseDir string) error{
		"CleanAll":    CleanAll,
		"CleanByAge":  func(d string) error { return CleanByAge(d, time.Hour) },
		"CleanBySize": func(d string) error { return CleanBySize(d, 1) },
		"CleanByRuns": func(d string) error { return CleanByRuns(d, 1) },
		"Cleanup": func(d string) error {
			return Cleanup(config.LogsConfig{Dir: d, KeepDays: 1, KeepRuns: 1})
		},
	}
	for name, clean := range cleanups {
		t.Run(name, func(t *testing.T) {
			baseDir := t.TempDir()
			running, path, err := OpenRunLog(baseDir, "run")
			require.NoError(t, err)
			t.Cleanup(func() { _ = running.Close() })
			_, err = running.Write([]byte("1 failed\n"))
			require.NoError(t, err)
			killed, err := NewLogWriter(baseDir, "run")
			require.NoError(t, err)
			require.NoError(t, killed.WriteTask("a", 0, []byte("some output")))
			require.NoError(t, killed.inUse.Close()) // as the system does
			for _, dir := range []string{filepath.Dir(path), killed.Dir()} {
				makeOld(t, dir)
			}
			newer, err := NewLogWriter(baseDir, "run")
			require.NoError(t, err)
			require.NoError(t, newer.Close())

			require.NoError(t, clean(baseDir))

			log, err := os.ReadFile(path)
			require.NoError(t, err)
			assert.Equal(t, "1 failed\n", string(log))
			assert.NoDirExists(t, killed.Dir())
		})
	}
}

// A run that started first and ended last is the newest one.
func TestCleanByRuns_GoesByTheEndOfTheRun(t *testing.T) {
	baseDir := t.TempDir()
	long, err := NewLogWriter(baseDir, "run")
	require.NoError(t, err)
	short, err := NewLogWriter(baseDir, "run")
	require.NoError(t, err)
	require.NoError(t, short.Close())
	for _, w := range []*LogWriter{long, short} {
		makeOld(t, w.Dir())
	}
	require.NoError(t, long.Close())

	require.NoError(t, CleanByRuns(baseDir, 1))

	assert.Equal(t, []string{filepath.Base(long.Dir())}, remainingNames(t, baseDir))
	assert.Empty(t, remainingNames(t, long.Dir()), "nothing of ours stays in the directory")
}

// When more than keep_runs runs end together, each result still names a log that
// exists. Those runs count toward the limit, and the size limit still applies.
func TestCleanup_KeepRunsSparesARunThatJustEnded(t *testing.T) {
	baseDir := t.TempDir()
	ended := func(name string, ago time.Duration) string {
		dir := filepath.Join(baseDir, name)
		writeLogDir(t, dir, map[string]string{"output.log": "ok\n"}, time.Now().Add(-ago))
		return name
	}
	recent := []string{
		ended("run-20240101-100000", 59*time.Minute),
		ended("run-20240101-100000.2", time.Minute),
		ended("run-20240101-100000.3", 0),
	}
	ended("run-20240101-090000", 61*time.Minute)
	other := ended("test-20240101-080000", 3*time.Hour)

	require.NoError(t, Cleanup(config.LogsConfig{Dir: baseDir, KeepRuns: 2}))
	assert.ElementsMatch(t, append(recent, other), remainingNames(t, baseDir))

	require.NoError(t, CleanBySize(baseDir, 3))
	assert.Equal(t, []string{"run-20240101-100000.3"}, remainingNames(t, baseDir))
}

// Another rr can look at a directory before the run that made it has locked it.
func TestCleanAll_KeepsADirectoryWithoutALogYet(t *testing.T) {
	baseDir := t.TempDir()
	made := filepath.Join(baseDir, "run-20260101-000000")
	require.NoError(t, os.Mkdir(made, 0o700))

	require.NoError(t, CleanAll(baseDir))
	assert.DirExists(t, made)

	makeOld(t, made)
	require.NoError(t, CleanAll(baseDir))
	assert.NoDirExists(t, made)
}

// Deleting the finished logs wouldn't make a big running one any smaller.
func TestCleanBySize_ARunningLogDoesntCostTheFinishedOnes(t *testing.T) {
	baseDir := t.TempDir()
	running, err := NewLogWriter(baseDir, "run")
	require.NoError(t, err)
	t.Cleanup(func() { _ = running.Close() })
	require.NoError(t, running.WriteTask("big", 0, make([]byte, 2000)))
	finished, err := NewLogWriter(baseDir, "run")
	require.NoError(t, err)
	require.NoError(t, finished.WriteTask("small", 0, make([]byte, 100)))
	require.NoError(t, finished.Close())

	require.NoError(t, CleanBySize(baseDir, 1000))

	assert.DirExists(t, running.Dir())
	assert.DirExists(t, finished.Dir())
}

// The policy judged the run by when it started writing, not by when it ended.
func TestDeleteUnchanged_KeepsARunThatEndedMeanwhile(t *testing.T) {
	baseDir := t.TempDir()
	w, err := NewLogWriter(baseDir, "run")
	require.NoError(t, err)
	require.NoError(t, w.WriteTask("a", 0, nil))
	makeOld(t, w.Dir())
	listed, err := listLogDirs(baseDir)
	require.NoError(t, err)
	require.Len(t, listed, 1)
	require.NoError(t, w.Close())

	deleted, err := deleteUnchanged(listed[0])
	require.NoError(t, err)
	assert.False(t, deleted)
	assert.DirExists(t, w.Dir())
}

func TestKeepTrying(t *testing.T) {
	failure := errors.New("no locks available")
	calls := 0
	keepTrying(func() (bool, error) {
		calls++
		if calls == 1 {
			return false, failure
		}
		return true, nil
	})
	assert.Equal(t, 2, calls, "one failure isn't the end")

	calls = 0
	keepTrying(func() (bool, error) { calls++; return false, failure })
	assert.Equal(t, inUseMaxErrors, calls, "a file system without locks doesn't hold the run up")
}
