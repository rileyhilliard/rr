package parallel

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// historyDir points HOME at a temp dir and returns where histories go in it.
func historyDir(t *testing.T) string {
	t.Helper()
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	return filepath.Join(home, ".rr", "history")
}

func passed(name string, took time.Duration) TaskResult {
	return passedOn("a", name, took)
}

func passedOn(host, name string, took time.Duration) TaskResult {
	return TaskResult{TaskName: name, Host: host, Duration: took}
}

func TestHistory_RecordedDurationsAreEstimatesForTheNextRun(t *testing.T) {
	dir := historyDir(t)
	first := LoadHistory("app")
	assert.Zero(t, first.Estimate("unit"), "never recorded")

	first.Record([]TaskResult{passed("unit", 1500*time.Millisecond), passed("lint", 10*time.Second)})
	assert.Equal(t, 1500*time.Millisecond, first.Estimate("unit"))

	next := LoadHistory("app")
	assert.Equal(t, 1500*time.Millisecond, next.Estimate("unit"))
	assert.Equal(t, 10*time.Second, next.Estimate("lint"))
	assert.Zero(t, LoadHistory("other").Estimate("unit"), "projects don't share estimates")

	saved, err := os.ReadFile(filepath.Join(dir, "app.json"))
	require.NoError(t, err)
	assert.JSONEq(t, `{
		"task_seconds": {"unit": 1.5, "lint": 10},
		"host_seconds": {"unit": {"a": {"seconds": 1.5, "samples": 1}}, "lint": {"a": {"seconds": 10, "samples": 1}}}
	}`, string(saved))
	entries, err := os.ReadDir(dir)
	require.NoError(t, err)
	assert.Len(t, entries, 1, "no temp file is left behind")
}

func TestHistory_AveragesANewDurationWithTheOldOne(t *testing.T) {
	historyDir(t)
	LoadHistory("app").Record([]TaskResult{passed("unit", 10*time.Second)})
	LoadHistory("app").Record([]TaskResult{passed("unit", 20*time.Second)})
	assert.Equal(t, 15*time.Second, LoadHistory("app").Estimate("unit"))
}

func TestHistory_RecordsOnlyPassedTasks(t *testing.T) {
	dir := historyDir(t)
	failures := []TaskResult{
		{TaskName: "unit", Duration: time.Second, ExitCode: 1},
		{TaskName: "lint", Duration: time.Second, Error: errors.New("connection lost")},
		{TaskName: "shared", Duration: time.Second, LockLost: true},
	}
	LoadHistory("app").Record(failures)
	assert.NoDirExists(t, dir, "nothing to save")

	LoadHistory("app").Record(append(failures, passed("vet", time.Second)))
	history := LoadHistory("app")
	assert.Equal(t, time.Second, history.Estimate("vet"))
	assert.Zero(t, history.Estimate("unit"))
	assert.Zero(t, history.Estimate("lint"))
	assert.Zero(t, history.Estimate("shared"), "another run may have slowed it down")
}

func TestHistory_KeepsAnEstimatePerHost(t *testing.T) {
	historyDir(t)
	LoadHistory("app").Record([]TaskResult{passedOn("a", "unit", 40*time.Second)})
	LoadHistory("app").Record([]TaskResult{passedOn("b", "unit", 120*time.Second)})
	LoadHistory("app").Record([]TaskResult{passedOn("a", "unit", 50*time.Second)})

	history := LoadHistory("app")
	assert.Equal(t, map[string]HostEstimate{
		"a": {Duration: 45 * time.Second, Samples: 2},
		"b": {Duration: 120 * time.Second, Samples: 1},
	}, history.HostEstimates("unit"))
	assert.Equal(t, 65*time.Second, history.Estimate("unit"), "over all hosts")
}

func TestHistory_ReadsAFileWithoutHosts(t *testing.T) {
	dir := historyDir(t)
	require.NoError(t, os.MkdirAll(dir, 0o750))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "app.json"), []byte(`{"task_seconds": {"unit": 20}}`), 0o600))

	history := LoadHistory("app")
	assert.Equal(t, 20*time.Second, history.Estimate("unit"))
	assert.Empty(t, history.HostEstimates("unit"))

	history.Record([]TaskResult{passedOn("a", "unit", 10*time.Second)})
	assert.Equal(t, 15*time.Second, history.Estimate("unit"))
	assert.Equal(t, map[string]HostEstimate{"a": {Duration: 10 * time.Second, Samples: 1}}, history.HostEstimates("unit"))
}

// Two runs of one project can overlap: the one that finishes last keeps what
// the other recorded in the meantime.
func TestHistory_KeepsWhatAnOverlappingRunSaved(t *testing.T) {
	historyDir(t)
	slow, quick := LoadHistory("app"), LoadHistory("app")
	quick.Record([]TaskResult{passed("lint", time.Second)})
	slow.Record([]TaskResult{passed("unit", time.Minute)})

	history := LoadHistory("app")
	assert.Equal(t, time.Second, history.Estimate("lint"))
	assert.Equal(t, time.Minute, history.Estimate("unit"))
}

func TestHistory_UnusableFileMeansNoEstimates(t *testing.T) {
	for name, content := range map[string]string{
		"empty":       "",
		"truncated":   `{"task_seconds": {"unit": 1`,
		"wrong shape": `{"task_seconds": ["unit"]}`,
		"null":        `null`,
	} {
		t.Run(name, func(t *testing.T) {
			dir := historyDir(t)
			require.NoError(t, os.MkdirAll(dir, 0o750))
			require.NoError(t, os.WriteFile(filepath.Join(dir, "app.json"), []byte(content), 0o600))

			history := LoadHistory("app")
			assert.Zero(t, history.Estimate("unit"))
			history.Record([]TaskResult{passed("unit", time.Second)})
			assert.Equal(t, time.Second, LoadHistory("app").Estimate("unit"), "the next run replaces it")
		})
	}
}

func TestHistory_UnwritableDirIsNotFatal(t *testing.T) {
	dir := historyDir(t)
	require.NoError(t, os.MkdirAll(filepath.Dir(dir), 0o750))
	require.NoError(t, os.WriteFile(dir, []byte("a file where the directory goes"), 0o600))

	history := LoadHistory("app")
	history.Record([]TaskResult{passed("unit", time.Second)})
	assert.Zero(t, LoadHistory("app").Estimate("unit"))
}

func TestHistory_ProjectNameIsMadeSafeAsAFileName(t *testing.T) {
	for project, wantFile := range map[string]string{
		"web app":      "web-app.json",
		"../../escape": "..-..-escape.json",
		"café:1":       "caf-1.json",
		"my_app-2.0":   "my_app-2.0.json",
	} {
		t.Run(project, func(t *testing.T) {
			dir := historyDir(t)
			LoadHistory(project).Record([]TaskResult{passed("unit", time.Second)})
			assert.FileExists(t, filepath.Join(dir, wantFile))
			assert.Equal(t, time.Second, LoadHistory(project).Estimate("unit"))
		})
	}
}
