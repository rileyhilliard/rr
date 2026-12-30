package logs

import (
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/rileyhilliard/rr/internal/config"
	"github.com/rileyhilliard/rr/internal/parallel"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestCleanByRuns_KeepsCorrectNumber(t *testing.T) {
	baseDir := t.TempDir()

	// Create 5 log directories for the same task
	times := []time.Time{
		time.Now().Add(-5 * time.Hour),
		time.Now().Add(-4 * time.Hour),
		time.Now().Add(-3 * time.Hour),
		time.Now().Add(-2 * time.Hour),
		time.Now().Add(-1 * time.Hour),
	}

	for i, tm := range times {
		dirName := "test-task-" + tm.Format("20060102-150405")
		dir := filepath.Join(baseDir, dirName)
		require.NoError(t, os.MkdirAll(dir, 0755))
		require.NoError(t, os.WriteFile(filepath.Join(dir, "output.log"), []byte("log data"), 0644))
		// Set modification time
		require.NoError(t, os.Chtimes(dir, times[i], times[i]))
	}

	// Keep only 2 runs
	err := CleanByRuns(baseDir, 2)
	require.NoError(t, err)

	// Verify only 2 remain
	entries, err := os.ReadDir(baseDir)
	require.NoError(t, err)
	assert.Len(t, entries, 2)
}

func TestCleanByRuns_DifferentTasks(t *testing.T) {
	baseDir := t.TempDir()

	// Create directories for different tasks
	tasks := []struct {
		name    string
		modTime time.Time
	}{
		{"task-a-20240101-100000", time.Now().Add(-3 * time.Hour)},
		{"task-a-20240101-110000", time.Now().Add(-2 * time.Hour)},
		{"task-a-20240101-120000", time.Now().Add(-1 * time.Hour)},
		{"task-b-20240101-100000", time.Now().Add(-3 * time.Hour)},
		{"task-b-20240101-110000", time.Now().Add(-2 * time.Hour)},
	}

	for _, task := range tasks {
		dir := filepath.Join(baseDir, task.name)
		require.NoError(t, os.MkdirAll(dir, 0755))
		require.NoError(t, os.Chtimes(dir, task.modTime, task.modTime))
	}

	// Keep 2 runs per task
	err := CleanByRuns(baseDir, 2)
	require.NoError(t, err)

	// Count remaining directories per task
	entries, err := os.ReadDir(baseDir)
	require.NoError(t, err)

	taskACount := 0
	taskBCount := 0
	for _, e := range entries {
		if e.Name()[:6] == "task-a" {
			taskACount++
		} else if e.Name()[:6] == "task-b" {
			taskBCount++
		}
	}

	assert.Equal(t, 2, taskACount, "task-a should have 2 remaining")
	assert.Equal(t, 2, taskBCount, "task-b should have 2 remaining")
}

func TestCleanByRuns_ZeroKeep(t *testing.T) {
	baseDir := t.TempDir()

	dir := filepath.Join(baseDir, "test-20240101-100000")
	require.NoError(t, os.MkdirAll(dir, 0755))

	// Zero keep should be a no-op
	err := CleanByRuns(baseDir, 0)
	require.NoError(t, err)

	entries, err := os.ReadDir(baseDir)
	require.NoError(t, err)
	assert.Len(t, entries, 1)
}

func TestCleanByAge_DeletesOldEntries(t *testing.T) {
	baseDir := t.TempDir()

	// Create directories with different ages
	oldDir := filepath.Join(baseDir, "old-task-20240101-100000")
	newDir := filepath.Join(baseDir, "new-task-20240115-100000")

	require.NoError(t, os.MkdirAll(oldDir, 0755))
	require.NoError(t, os.MkdirAll(newDir, 0755))

	// Set modification times
	oldTime := time.Now().Add(-10 * 24 * time.Hour) // 10 days old
	newTime := time.Now().Add(-1 * time.Hour)       // 1 hour old

	require.NoError(t, os.Chtimes(oldDir, oldTime, oldTime))
	require.NoError(t, os.Chtimes(newDir, newTime, newTime))

	// Clean entries older than 7 days
	err := CleanByAge(baseDir, 7*24*time.Hour)
	require.NoError(t, err)

	// Verify old is deleted, new remains
	_, err = os.Stat(oldDir)
	assert.True(t, os.IsNotExist(err), "old directory should be deleted")

	_, err = os.Stat(newDir)
	assert.NoError(t, err, "new directory should remain")
}

func TestCleanByAge_ZeroMaxAge(t *testing.T) {
	baseDir := t.TempDir()

	dir := filepath.Join(baseDir, "test-20240101-100000")
	require.NoError(t, os.MkdirAll(dir, 0755))

	// Zero maxAge should be a no-op
	err := CleanByAge(baseDir, 0)
	require.NoError(t, err)

	entries, err := os.ReadDir(baseDir)
	require.NoError(t, err)
	assert.Len(t, entries, 1)
}

func TestCleanBySize_RespectsLimit(t *testing.T) {
	baseDir := t.TempDir()

	// Create directories with known sizes
	dirs := []struct {
		name    string
		size    int
		modTime time.Time
	}{
		{"oldest-20240101-100000", 1000, time.Now().Add(-3 * time.Hour)},
		{"middle-20240101-110000", 1000, time.Now().Add(-2 * time.Hour)},
		{"newest-20240101-120000", 1000, time.Now().Add(-1 * time.Hour)},
	}

	for _, d := range dirs {
		dir := filepath.Join(baseDir, d.name)
		require.NoError(t, os.MkdirAll(dir, 0755))
		// Create a file with the specified size
		require.NoError(t, os.WriteFile(filepath.Join(dir, "output.log"), make([]byte, d.size), 0644))
		require.NoError(t, os.Chtimes(dir, d.modTime, d.modTime))
	}

	// Set limit to 2500 bytes (should keep 2 directories)
	err := CleanBySize(baseDir, 2500)
	require.NoError(t, err)

	entries, err := os.ReadDir(baseDir)
	require.NoError(t, err)

	// Should delete oldest to get under limit
	assert.LessOrEqual(t, len(entries), 2)

	// Newest should still exist
	_, err = os.Stat(filepath.Join(baseDir, "newest-20240101-120000"))
	assert.NoError(t, err)
}

func TestCleanBySize_ZeroLimit(t *testing.T) {
	baseDir := t.TempDir()

	dir := filepath.Join(baseDir, "test-20240101-100000")
	require.NoError(t, os.MkdirAll(dir, 0755))

	// Zero limit should be a no-op
	err := CleanBySize(baseDir, 0)
	require.NoError(t, err)

	entries, err := os.ReadDir(baseDir)
	require.NoError(t, err)
	assert.Len(t, entries, 1)
}

func TestCleanBySize_UnderLimit(t *testing.T) {
	baseDir := t.TempDir()

	dir := filepath.Join(baseDir, "test-20240101-100000")
	require.NoError(t, os.MkdirAll(dir, 0755))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "output.log"), []byte("small"), 0644))

	// Limit much higher than content
	err := CleanBySize(baseDir, 1024*1024)
	require.NoError(t, err)

	entries, err := os.ReadDir(baseDir)
	require.NoError(t, err)
	assert.Len(t, entries, 1)
}

func TestCleanup_PriorityOrder(t *testing.T) {
	baseDir := t.TempDir()

	// Create test directories
	for i := 0; i < 5; i++ {
		tm := time.Now().Add(time.Duration(-i) * time.Hour)
		dir := filepath.Join(baseDir, "task-"+tm.Format("20060102-150405"))
		require.NoError(t, os.MkdirAll(dir, 0755))
		require.NoError(t, os.WriteFile(filepath.Join(dir, "output.log"), make([]byte, 100), 0644))
		require.NoError(t, os.Chtimes(dir, tm, tm))
	}

	// Cleanup with all constraints
	// Priority: size > days > runs
	cfg := config.LogsConfig{
		Dir:       baseDir,
		MaxSizeMB: 1,   // 1MB - shouldn't trigger since total is ~500 bytes
		KeepDays:  365, // 365 days - shouldn't trigger
		KeepRuns:  2,   // 2 runs - should trigger
	}

	err := Cleanup(cfg)
	require.NoError(t, err)

	entries, err := os.ReadDir(baseDir)
	require.NoError(t, err)
	assert.LessOrEqual(t, len(entries), 2)
}

func TestCleanup_EmptyDir(t *testing.T) {
	cfg := config.LogsConfig{
		Dir:      "",
		KeepRuns: 5,
	}

	// Should not error with empty dir
	err := Cleanup(cfg)
	assert.NoError(t, err)
}

func TestCleanup_NonExistentDir(t *testing.T) {
	cfg := config.LogsConfig{
		Dir:      "/nonexistent/path/to/logs",
		KeepRuns: 5,
	}

	// Should not error with nonexistent dir
	err := Cleanup(cfg)
	assert.NoError(t, err)
}

func TestCleanAll(t *testing.T) {
	baseDir := t.TempDir()

	// Create some directories
	for i := 0; i < 3; i++ {
		dir := filepath.Join(baseDir, "task-"+time.Now().Add(time.Duration(-i)*time.Hour).Format("20060102-150405"))
		require.NoError(t, os.MkdirAll(dir, 0755))
		require.NoError(t, os.WriteFile(filepath.Join(dir, "output.log"), nil, 0o600))
	}

	err := CleanAll(baseDir)
	require.NoError(t, err)

	entries, err := os.ReadDir(baseDir)
	require.NoError(t, err)
	assert.Empty(t, entries)
}

func TestListLogDirs(t *testing.T) {
	baseDir := t.TempDir()

	// Create test directories
	times := []time.Time{
		time.Now().Add(-2 * time.Hour),
		time.Now().Add(-1 * time.Hour),
		time.Now(),
	}

	for _, tm := range times {
		dir := filepath.Join(baseDir, "task-"+tm.Format("20060102-150405"))
		require.NoError(t, os.MkdirAll(dir, 0755))
		require.NoError(t, os.WriteFile(filepath.Join(dir, "output.log"), []byte("data"), 0644))
		require.NoError(t, os.Chtimes(dir, tm, tm))
	}

	dirs, err := ListLogDirs(baseDir)
	require.NoError(t, err)

	assert.Len(t, dirs, 3)
	// Should be sorted newest first
	assert.True(t, dirs[0].ModTime.After(dirs[1].ModTime))
	assert.True(t, dirs[1].ModTime.After(dirs[2].ModTime))
}

func TestExtractTaskName(t *testing.T) {
	tests := []struct {
		dirName string
		want    string
	}{
		{"test-all-20240115-143022", "test-all"},
		{"simple-20240115-143022", "simple"},
		{"multi-part-name-20240115-143022", "multi-part-name"},
		// Same-second collision suffix is ignored when grouping
		{"test-all-20240115-143022.2", "test-all"},
		{"no-timestamp", "no-timestamp"},
		{"", ""},
		// Timestamp-only input returns unchanged (no task name prefix to extract)
		{"20240115-143022", "20240115-143022"},
	}

	for _, tt := range tests {
		t.Run(tt.dirName, func(t *testing.T) {
			result := extractTaskName(tt.dirName)
			assert.Equal(t, tt.want, result)
		})
	}
}

func TestLogDirInfo(t *testing.T) {
	info := LogDirInfo{
		Path:     "/logs/test-20240115-143022",
		Name:     "test-20240115-143022",
		TaskName: "test",
		ModTime:  time.Now(),
		Size:     1024,
	}

	assert.Equal(t, "/logs/test-20240115-143022", info.Path)
	assert.Equal(t, "test-20240115-143022", info.Name)
	assert.Equal(t, "test", info.TaskName)
	assert.Equal(t, int64(1024), info.Size)
}

func TestCleanup_TildeExpansion(t *testing.T) {
	// Save original home
	originalHome := os.Getenv("HOME")
	defer os.Setenv("HOME", originalHome)

	// Set temp home
	tmpHome := t.TempDir()
	os.Setenv("HOME", tmpHome)

	logsDir := filepath.Join(tmpHome, "rr-logs")
	require.NoError(t, os.MkdirAll(logsDir, 0755))

	// Create a test log directory
	logDir := filepath.Join(logsDir, "test-20240115-143022")
	require.NoError(t, os.MkdirAll(logDir, 0755))

	cfg := config.LogsConfig{
		Dir:      "~/rr-logs",
		KeepRuns: 10,
	}

	err := Cleanup(cfg)
	assert.NoError(t, err)
}

func TestCalculateDirSize(t *testing.T) {
	dir := t.TempDir()

	// Create files of known size
	require.NoError(t, os.WriteFile(filepath.Join(dir, "file1"), make([]byte, 100), 0644))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "file2"), make([]byte, 200), 0644))

	subDir := filepath.Join(dir, "subdir")
	require.NoError(t, os.MkdirAll(subDir, 0755))
	require.NoError(t, os.WriteFile(filepath.Join(subDir, "file3"), make([]byte, 50), 0644))

	size := calculateDirSize(dir)
	assert.Equal(t, int64(350), size)
}

// ownedLogDirNames are names NewLogWriter produces, including the
// same-second collision suffix, oldest first.
var ownedLogDirNames = []string{
	"test-all-20240101-100000",
	"test-all-20240101-100000.2",
	"a-20240101-100001.13",
}

// foreignFiles are the contents of directories that only have the name of a log
// directory.
var foreignFiles = map[string]map[string]string{
	"backup-20240101-120000":  {"photo.jpg": "", "output.log": ""},
	"export-20240101-120000":  {"nested/output.log": ""},
	"rotated-20240101-120000": {"output.log.1": ""},
	"access-20240101-120000":  {"access_1.log": "", "access_2.log": ""},
	"report-20240101-120000":  {"summary.json": `{"passed": 3}`, "report_1.log": ""},
	"broken-20240101-120000":  {"summary.json": "", "report_1.log": ""},
	// A file of someone else's beside a run's own keeps the directory.
	"noted-20240101-120000": {"summary.json": rrSummary, "unit.log": "", "notes.log": ""},
}

// rrSummary is what a parallel run leaves, cut down to what cleanup reads. rr
// 0.11 named the logs without an index.
const rrSummary = `{"task_name": "all", "task_results": [{"task_name": "unit", "log_file": "unit.log"}]}`

// foreignDirNames live in a logs.dir that something else shares. None of them
// is a name NewLogWriter produces, and each one is old and large enough that
// every retention rule would pick it.
var foreignDirNames = []string{
	"photos",
	"backup-2024",
	"notes-20240101",
	"test-20240101-100000-old",
	"test-20240101-100000.bak",
	"test-20240101-100000.",
	"test-20240101-100000.2.3",
	"x20240101-100000",
	"20240101-100000",
	"-20240101-100000",
	"test-2024010-100000",
	"test-20240101-10000a",
}

// seedLogsDir creates the owned and foreign directories, all old and with
// content, plus a symlink to an outside directory named like a log dir. Each
// directory is a minute newer than the one before it.
// It returns the outside directory, which must survive every cleanup.
func seedLogsDir(t *testing.T, baseDir string) string {
	t.Helper()
	old := time.Now().Add(-90 * 24 * time.Hour)

	for i, name := range append(append([]string{}, ownedLogDirNames...), foreignDirNames...) {
		modTime := old.Add(time.Duration(i) * time.Minute)
		dir := filepath.Join(baseDir, name)
		require.NoError(t, os.MkdirAll(dir, 0o755))
		require.NoError(t, os.WriteFile(filepath.Join(dir, "output.log"), make([]byte, 1024), 0o644))
		require.NoError(t, os.Chtimes(dir, modTime, modTime))
	}

	for name, files := range foreignFiles {
		writeLogDir(t, filepath.Join(baseDir, name), files, old)
	}

	outside := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(outside, "keep.txt"), []byte("keep"), 0o644))
	require.NoError(t, os.Symlink(outside, filepath.Join(baseDir, "linked-20240101-100000")))
	return outside
}

// writeLogDir creates dir with the given files, last changed at modTime.
func writeLogDir(t *testing.T, dir string, files map[string]string, modTime time.Time) {
	t.Helper()
	require.NoError(t, os.MkdirAll(dir, 0o755))
	for name, content := range files {
		path := filepath.Join(dir, name)
		require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o755))
		require.NoError(t, os.WriteFile(path, []byte(content), 0o600))
	}
	require.NoError(t, os.Chtimes(dir, modTime, modTime))
}

// remainingNames lists what is left in baseDir, sorted by ReadDir.
func remainingNames(t *testing.T, baseDir string) []string {
	t.Helper()
	entries, err := os.ReadDir(baseDir)
	require.NoError(t, err)
	names := make([]string, 0, len(entries))
	for _, e := range entries {
		names = append(names, e.Name())
	}
	return names
}

func TestCleanup_OnlyDeletesDirsRRCreated(t *testing.T) {
	tests := []struct {
		name      string
		clean     func(baseDir string) error
		wantOwned []string
	}{
		{name: "CleanAll", clean: CleanAll},
		{name: "CleanByAge", clean: func(d string) error { return CleanByAge(d, time.Hour) }},
		{name: "CleanBySize", clean: func(d string) error { return CleanBySize(d, 1) }},
		{
			name:      "CleanByRuns keeps the newest run of each task",
			clean:     func(d string) error { return CleanByRuns(d, 1) },
			wantOwned: []string{"test-all-20240101-100000.2", "a-20240101-100001.13"},
		},
		{name: "Cleanup", clean: func(d string) error {
			return Cleanup(config.LogsConfig{Dir: d, KeepDays: 1, MaxSizeMB: 0, KeepRuns: 1})
		}},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			baseDir := t.TempDir()
			outside := seedLogsDir(t, baseDir)

			require.NoError(t, tt.clean(baseDir))

			want := append([]string{"linked-20240101-100000"}, foreignDirNames...)
			want = slices.AppendSeq(want, maps.Keys(foreignFiles))
			want = append(want, tt.wantOwned...)
			assert.ElementsMatch(t, want, remainingNames(t, baseDir))

			kept, err := os.ReadFile(filepath.Join(outside, "keep.txt"))
			require.NoError(t, err, "a symlink in logs.dir must not be followed")
			assert.Equal(t, "keep", string(kept))
		})
	}
}

func TestListLogDirs_SkipsDirsRRDidNotCreate(t *testing.T) {
	baseDir := t.TempDir()
	seedLogsDir(t, baseDir)

	dirs, err := ListLogDirs(baseDir)
	require.NoError(t, err)

	got := make(map[string]string, len(dirs))
	for _, d := range dirs {
		got[d.Name] = d.TaskName
	}
	assert.Equal(t, map[string]string{
		"test-all-20240101-100000":   "test-all",
		"test-all-20240101-100000.2": "test-all",
		"a-20240101-100001.13":       "a",
	}, got)
}

// TestCleanAll_FindsDirsNewLogWriterCreates ties the name pattern to the names
// the writer really produces, with and without the same-second suffix.
func TestCleanAll_FindsDirsNewLogWriterCreates(t *testing.T) {
	const maxRuns = 10 // two runs only miss the suffix when they straddle a second
	baseDir := t.TempDir()

	created := make(map[string]string)
	for suffixed := false; !suffixed; {
		require.Less(t, len(created), maxRuns, "no run got a same-second suffix")
		w, err := NewLogWriter(baseDir, "test-all")
		require.NoError(t, err)
		require.NoError(t, w.WriteSummary(&parallel.Result{}, "test-all"))
		require.NoError(t, w.Close())
		name := filepath.Base(w.Dir())
		created[name] = "test-all"
		suffixed = strings.Contains(name, ".")
	}

	dirs, err := ListLogDirs(baseDir)
	require.NoError(t, err)
	listed := make(map[string]string, len(dirs))
	for _, d := range dirs {
		listed[d.Name] = d.TaskName
	}
	assert.Equal(t, created, listed)

	require.NoError(t, CleanAll(baseDir))
	assert.Empty(t, remainingNames(t, baseDir))
}

// Cleanup has to recognize everything rr leaves in a log directory, a run that
// was killed included, or old logs would pile up.
func TestCleanAll_DeletesEveryKindOfRunLog(t *testing.T) {
	baseDir := t.TempDir()
	group, err := NewLogWriter(baseDir, "all")
	require.NoError(t, err)
	require.NoError(t, group.WriteTask("test/unit", 12, []byte("x")))
	require.NoError(t, group.WriteSummary(&parallel.Result{TaskResults: []parallel.TaskResult{{TaskName: "test/unit", TaskIndex: 12}}}, "all"))
	require.NoError(t, group.Close())
	require.NoError(t, os.WriteFile(filepath.Join(group.Dir(), ".DS_Store"), nil, 0o600))

	single, _, err := OpenRunLog(baseDir, "run")
	require.NoError(t, err)
	require.NoError(t, single.Close())

	old := time.Now().Add(-time.Hour)
	for name, files := range map[string]map[string]string{
		"run-20240101-120000":  {inUseFile: "", "output.log": ""},                  // killed
		"all-20240101-120000":  {inUseFile: "", "unit_0.log": "", "e2e_1.log": ""}, // killed
		"v011-20240101-120000": {"summary.json": rrSummary, "unit.log": ""},
	} {
		writeLogDir(t, filepath.Join(baseDir, name), files, old)
	}

	require.NoError(t, CleanAll(baseDir))
	assert.Empty(t, remainingNames(t, baseDir))
}

// A summary that couldn't be written, on a full disk say, doesn't leave logs
// that are never cleaned up.
func TestCleanAll_DeletesLogsWhoseSummaryFailed(t *testing.T) {
	baseDir := t.TempDir()
	w, err := NewLogWriter(baseDir, "all")
	require.NoError(t, err)
	require.NoError(t, w.WriteTask("unit", 0, []byte("x")))
	summary := filepath.Join(w.Dir(), summaryFile)
	require.NoError(t, os.Mkdir(summary, 0o755)) // in the way
	require.Error(t, w.WriteSummary(&parallel.Result{}, "all"))
	require.NoError(t, os.Remove(summary))
	started := time.Now().Add(-48 * time.Hour)
	require.NoError(t, os.Chtimes(w.Dir(), started, started))
	require.NoError(t, w.Close())

	require.NoError(t, CleanByAge(baseDir, 24*time.Hour))
	assert.DirExists(t, w.Dir(), "its age counts from the end of the run")
	require.NoError(t, CleanAll(baseDir))
	assert.Empty(t, remainingNames(t, baseDir))
}
