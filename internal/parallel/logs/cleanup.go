package logs

import (
	"encoding/json"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"time"

	"github.com/rileyhilliard/rr/internal/config"
	"github.com/rileyhilliard/rr/internal/errors"
)

// logDirNamePattern matches the directory names NewLogWriter creates:
// <task>-YYYYMMDD-HHMMSS, plus ".N" when a run in the same second already
// took the name. Other tools name backups and exports like that too, so a match
// isn't enough to delete one (see holdsRunLogs). The first group is the task
// name.
var logDirNamePattern = regexp.MustCompile(`(?s)^(.+)-\d{8}-\d{6}(?:\.\d+)?$`)

// logFilePattern matches the logs rr writes: output.log for a single run and
// <task>_N.log for each subtask of a parallel one.
var logFilePattern = regexp.MustCompile(`(?s)^(?:output|.+_\d+)\.log$`)

// logDir represents a log directory with metadata for cleanup decisions.
type logDir struct {
	path    string
	modTime time.Time
	size    int64
}

// Cleanup removes old log directories based on retention policy.
//
// Log cleanup policy precedence (all constraints are applied in order):
//  1. MaxSizeMB - Enforced first to prevent disk exhaustion. Deletes oldest
//     directories until total size is under limit.
//  2. KeepDays - Applied second for time-based retention. Deletes any directory
//     older than the specified number of days.
//  3. KeepRuns - Applied last for count-based retention per task. Keeps only
//     the N most recent runs for each unique task name, and any that ended
//     within recentRun.
//
// This ordering ensures disk space is always respected (safety), then age-based
// cleanup removes stale data, and finally run count limits prevent accumulation.
// The directory of a run that's still going stays, whatever the policy says.
// Returns nil if no cleanup is needed or cfg has no retention settings.
func Cleanup(cfg config.LogsConfig) error {
	baseDir := cfg.Dir
	if baseDir == "" {
		return nil
	}

	// Expand ~ in baseDir
	if len(baseDir) > 0 && baseDir[0] == '~' {
		home, err := os.UserHomeDir()
		if err != nil {
			return errors.WrapWithCode(err, errors.ErrConfig,
				"Can't determine home directory",
				"Check your environment configuration.")
		}
		baseDir = filepath.Join(home, baseDir[1:])
	}

	// Check if directory exists
	if _, err := os.Stat(baseDir); os.IsNotExist(err) {
		return nil // Nothing to clean up
	}

	// Priority 1: MaxSizeMB
	if cfg.MaxSizeMB > 0 {
		if err := CleanBySize(baseDir, int64(cfg.MaxSizeMB)*1024*1024); err != nil {
			return err
		}
	}

	// Priority 2: KeepDays
	if cfg.KeepDays > 0 {
		maxAge := time.Duration(cfg.KeepDays) * 24 * time.Hour
		if err := CleanByAge(baseDir, maxAge); err != nil {
			return err
		}
	}

	// Priority 3: KeepRuns
	if cfg.KeepRuns > 0 {
		if err := CleanByRuns(baseDir, cfg.KeepRuns); err != nil {
			return err
		}
	}

	return nil
}

// recentRun is how long the number of runs doesn't cost a finished run its log.
// Its result names the log, and when many runs of one task end together, whoever
// reads the result may not have got to it yet.
const recentRun = time.Hour

// CleanByRuns keeps only the last N runs per parallel task.
// Groups log directories by task name prefix and keeps the most recent N, and
// those of runs that ended within recentRun.
func CleanByRuns(baseDir string, keep int) error {
	if keep <= 0 {
		return nil
	}

	dirs, err := listLogDirs(baseDir)
	if err != nil {
		return err
	}

	// Group by task name (everything before the last timestamp)
	taskGroups := make(map[string][]logDir)
	for _, d := range dirs {
		taskName := extractTaskName(filepath.Base(d.path))
		taskGroups[taskName] = append(taskGroups[taskName], d)
	}

	// For each task, keep only the last N runs
	for _, group := range taskGroups {
		// Sort by modification time (newest first)
		sort.Slice(group, func(i, j int) bool {
			return group[i].modTime.After(group[j].modTime)
		})

		// Delete older runs
		if len(group) > keep {
			for _, d := range group[keep:] {
				if time.Since(d.modTime) < recentRun {
					continue
				}
				if _, err := deleteUnchanged(d); err != nil {
					return err
				}
			}
		}
	}

	return nil
}

// CleanByAge deletes logs older than maxAge.
func CleanByAge(baseDir string, maxAge time.Duration) error {
	if maxAge <= 0 {
		return nil
	}

	dirs, err := listLogDirs(baseDir)
	if err != nil {
		return err
	}

	cutoff := time.Now().Add(-maxAge)

	for _, d := range dirs {
		if d.modTime.Before(cutoff) {
			if _, err := deleteUnchanged(d); err != nil {
				return err
			}
		}
	}

	return nil
}

// CleanBySize deletes the oldest logs until the finished ones are under the limit.
func CleanBySize(baseDir string, maxBytes int64) error {
	if maxBytes <= 0 {
		return nil
	}

	dirs, err := listLogDirs(baseDir)
	if err != nil {
		return err
	}

	// A running log can't be deleted, so it doesn't count: a big one would cost
	// every finished log.
	dirs = slices.DeleteFunc(dirs, func(d logDir) bool { return isInUse(d.path) })

	// Calculate total size
	var totalSize int64
	for _, d := range dirs {
		totalSize += d.size
	}

	// If under limit, nothing to do
	if totalSize <= maxBytes {
		return nil
	}

	// Sort by modification time (oldest first for deletion)
	sort.Slice(dirs, func(i, j int) bool {
		return dirs[i].modTime.Before(dirs[j].modTime)
	})

	// Delete oldest until under limit
	for _, d := range dirs {
		if totalSize <= maxBytes {
			break
		}

		deleted, err := deleteUnchanged(d)
		if err != nil {
			return err
		}
		if deleted {
			totalSize -= d.size
		}
	}

	return nil
}

// deleteUnchanged deletes d, unless its run ended after d was listed. The policy
// picked d by a time that's no longer right then.
func deleteUnchanged(d logDir) (deleted bool, err error) {
	if isInUse(d.path) {
		return false, nil
	}
	// After the check: a run that ends changes the time before it lets go.
	info, err := os.Stat(d.path)
	if err != nil || !info.ModTime().Equal(d.modTime) {
		return false, nil //nolint:nilerr // another cleanup deleted it
	}
	return true, deleteLogDir(d.path)
}

// deleteLogDir deletes a log directory, unless its run is still going. The
// result of that run points to the log, and its test summary is read from it.
func deleteLogDir(path string) error {
	if isInUse(path) {
		return nil
	}
	if err := os.RemoveAll(path); err != nil {
		return errors.WrapWithCode(err, errors.ErrExec,
			"Can't delete log directory "+path,
			"Check your permissions.")
	}
	return nil
}

// CleanAll removes all log directories, except those of runs still going.
func CleanAll(baseDir string) error {
	// Expand ~ in baseDir
	if len(baseDir) > 0 && baseDir[0] == '~' {
		home, err := os.UserHomeDir()
		if err != nil {
			return errors.WrapWithCode(err, errors.ErrConfig,
				"Can't determine home directory",
				"Check your environment configuration.")
		}
		baseDir = filepath.Join(home, baseDir[1:])
	}

	dirs, err := listLogDirs(baseDir)
	if err != nil {
		return err
	}

	for _, d := range dirs {
		if err := deleteLogDir(d.path); err != nil {
			return err
		}
	}

	return nil
}

// listLogDirs returns the log directories rr created in baseDir, with
// metadata. Other entries, and symlinks even when they are named like a log
// directory, are never returned, so nothing built on this list can delete them.
func listLogDirs(baseDir string) ([]logDir, error) {
	entries, err := os.ReadDir(baseDir)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, errors.WrapWithCode(err, errors.ErrExec,
			"Can't read log directory "+baseDir,
			"Check your permissions.")
	}

	var dirs []logDir
	for _, entry := range entries {
		// DirEntry.IsDir is false for a symlink, so a link to a directory is skipped.
		if !entry.IsDir() || !logDirNamePattern.MatchString(entry.Name()) {
			continue
		}

		path := filepath.Join(baseDir, entry.Name())
		if !holdsRunLogs(path) {
			continue
		}
		info, err := entry.Info()
		if err != nil {
			continue // Skip entries we can't stat
		}

		// Calculate directory size
		size := calculateDirSize(path)

		dirs = append(dirs, logDir{
			path:    path,
			modTime: info.ModTime(),
			size:    size,
		})
	}

	return dirs, nil
}

// holdsRunLogs reports whether dir holds what a run leaves behind, and nothing
// else:
//   - the in-use file of a run that's still going or was killed, and its logs
//   - or only output.log, from a single run
//   - or a parallel run's summary.json and the logs it lists
//
// An empty directory passes: a run that failed early leaves one, and nothing is
// lost with it. Finder's .DS_Store doesn't count. A directory rr can't read is
// someone else's.
func holdsRunLogs(dir string) bool {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return false
	}
	var names []string
	for _, e := range entries {
		if !e.Type().IsRegular() {
			return false
		}
		if e.Name() != ".DS_Store" {
			names = append(names, e.Name())
		}
	}

	known := []string{runLogFile}
	switch {
	case slices.Contains(names, inUseFile):
		return !slices.ContainsFunc(names, func(name string) bool {
			return name != inUseFile && name != summaryFile && !logFilePattern.MatchString(name)
		})
	case slices.Contains(names, summaryFile):
		logFiles, ok := readSummaryLogs(filepath.Join(dir, summaryFile))
		if !ok {
			return false
		}
		known = logFiles
	}
	return !slices.ContainsFunc(names, func(name string) bool {
		return name != summaryFile && !slices.Contains(known, name)
	})
}

// readSummaryLogs returns the logs the summary at path lists. ok is false when rr
// didn't write it. The names are read rather than matched, because rr 0.11 wrote
// <task>.log.
func readSummaryLogs(path string) (logFiles []string, ok bool) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, false
	}
	var summary SummaryJSON
	if json.Unmarshal(data, &summary) != nil || summary.TaskName == "" || summary.TaskResults == nil {
		return nil, false
	}
	for i := range summary.TaskResults {
		logFiles = append(logFiles, summary.TaskResults[i].LogFile)
	}
	return logFiles, true
}

// calculateDirSize returns the total size of all files in a directory.
func calculateDirSize(path string) int64 {
	var size int64
	_ = filepath.Walk(path, func(_ string, info os.FileInfo, err error) error {
		if err != nil || info.IsDir() {
			return nil
		}
		size += info.Size()
		return nil
	})
	return size
}

// extractTaskName extracts the task name from a log directory name.
// Format: <taskname>-<timestamp> (e.g., "test-all-20240115-143022"), with an
// optional ".N" suffix after the seconds. Returns dirName unchanged when it
// isn't a log directory name.
func extractTaskName(dirName string) string {
	match := logDirNamePattern.FindStringSubmatch(dirName)
	if match == nil {
		return dirName
	}
	return match[1]
}

// ListLogDirs returns log directories for display purposes.
// Returns directories sorted by modification time (newest first).
func ListLogDirs(baseDir string) ([]LogDirInfo, error) {
	// Expand ~ in baseDir
	if len(baseDir) > 0 && baseDir[0] == '~' {
		home, err := os.UserHomeDir()
		if err != nil {
			return nil, errors.WrapWithCode(err, errors.ErrConfig,
				"Can't determine home directory",
				"Check your environment configuration.")
		}
		baseDir = filepath.Join(home, baseDir[1:])
	}

	dirs, err := listLogDirs(baseDir)
	if err != nil {
		return nil, err
	}

	// Sort newest first
	sort.Slice(dirs, func(i, j int) bool {
		return dirs[i].modTime.After(dirs[j].modTime)
	})

	result := make([]LogDirInfo, len(dirs))
	for i, d := range dirs {
		result[i] = LogDirInfo{
			Path:     d.path,
			Name:     filepath.Base(d.path),
			TaskName: extractTaskName(filepath.Base(d.path)),
			ModTime:  d.modTime,
			Size:     d.size,
		}
	}

	return result, nil
}

// LogDirInfo contains information about a log directory for display.
type LogDirInfo struct {
	Path     string
	Name     string
	TaskName string
	ModTime  time.Time
	Size     int64
}
