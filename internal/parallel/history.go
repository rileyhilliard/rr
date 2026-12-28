package parallel

import (
	"encoding/json"
	stderrors "errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"time"

	"github.com/rileyhilliard/rr/internal/config"
	"github.com/rileyhilliard/rr/internal/logger"
)

// This file remembers how long each task took, so the next run can start the
// long ones first. The history is only a hint: when it can't be read or
// written, runs go on without it and a debug log (RR_DEBUG) says why.

var historyLog = logger.NewEnvLogger("[history]")

// History holds a project's recorded task durations. Use it from one
// goroutine.
type History struct {
	path      string // empty when there's nowhere to keep it
	durations map[string]time.Duration
}

// historyFile is the history's format on disk.
type historyFile struct {
	TaskSeconds map[string]float64 `json:"task_seconds"`
}

// LoadHistory reads the durations recorded for project in ~/.rr/history. A
// missing or unreadable file gives a history with no estimates.
func LoadHistory(project string) *History {
	path, err := historyPath(project)
	if err != nil {
		historyLog.Debug("no history for %q: %v", project, err)
		return &History{durations: make(map[string]time.Duration)}
	}
	return &History{path: path, durations: loadDurations(path)}
}

// Estimate returns how long the named task is expected to take, 0 when it has
// never passed.
func (h *History) Estimate(taskName string) time.Duration {
	return h.durations[taskName]
}

// Record averages the durations of the tasks that passed into the history and
// saves it. Failed tasks are left out: they can stop early or hang.
func (h *History) Record(results []TaskResult) {
	if h.path == "" {
		return
	}
	// Another run of this project may have saved since this one loaded, so
	// add to what's on disk now.
	latest := loadDurations(h.path)
	recorded := false
	for i := range results {
		result := &results[i]
		if !result.Success() || result.Duration <= 0 {
			continue
		}
		latest[result.TaskName] = averaged(latest[result.TaskName], result.Duration)
		recorded = true
	}
	if !recorded {
		return
	}
	h.durations = latest
	if err := saveDurations(h.path, latest); err != nil {
		historyLog.Debug("couldn't save task durations: %v", err)
	}
}

// averaged weighs the new duration as much as all earlier ones together, so an
// estimate follows a suite that grows or shrinks within a few runs.
func averaged(earlier, latest time.Duration) time.Duration {
	if earlier <= 0 {
		return latest
	}
	return (earlier + latest) / 2
}

var unsafeFileNameChars = regexp.MustCompile(`[^A-Za-z0-9._-]+`)

func historyPath(project string) (string, error) {
	globalConfig, err := config.GlobalConfigPath()
	if err != nil {
		return "", err
	}
	fileName := unsafeFileNameChars.ReplaceAllString(project, "-") + ".json"
	return filepath.Join(filepath.Dir(globalConfig), "history", fileName), nil
}

// loadDurations reads the history file, giving an empty map when there's no
// usable one.
func loadDurations(path string) map[string]time.Duration {
	durations := make(map[string]time.Duration)
	data, err := os.ReadFile(path) // #nosec G304 -- path is built by historyPath
	if err != nil {
		if !stderrors.Is(err, fs.ErrNotExist) {
			historyLog.Debug("ignoring task durations: %v", err)
		}
		return durations
	}
	var file historyFile
	if err := json.Unmarshal(data, &file); err != nil {
		historyLog.Debug("ignoring task durations in %s: %v", path, err)
		return durations
	}
	for name, seconds := range file.TaskSeconds {
		durations[name] = time.Duration(seconds * float64(time.Second))
	}
	return durations
}

// saveDurations writes the history to a temp file and renames it into place,
// so a run reading it at the same time never sees half of it.
func saveDurations(path string, durations map[string]time.Duration) error {
	file := historyFile{TaskSeconds: make(map[string]float64, len(durations))}
	for name, duration := range durations {
		file.TaskSeconds[name] = duration.Seconds()
	}
	data, err := json.MarshalIndent(file, "", "  ")
	if err != nil {
		return fmt.Errorf("encode %s: %w", path, err)
	}

	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o750); err != nil {
		return fmt.Errorf("create the history directory: %w", err)
	}
	temp, err := os.CreateTemp(dir, filepath.Base(path)+".tmp-*")
	if err != nil {
		return fmt.Errorf("create a temp file for %s: %w", path, err)
	}
	defer os.Remove(temp.Name()) // fails once the rename has moved it, which is fine

	_, writeErr := temp.Write(data)
	if err := stderrors.Join(writeErr, temp.Close()); err != nil {
		return fmt.Errorf("write %s: %w", temp.Name(), err)
	}
	if err := os.Rename(temp.Name(), path); err != nil {
		return fmt.Errorf("replace %s: %w", path, err)
	}
	return nil
}
