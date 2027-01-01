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

// This file remembers how long each task took, on each host and overall, so
// the next run can start the long ones first and leave each to a host that's
// quick at it. The history is only a hint: when it can't be read or
// written, runs go on without it and a debug log (RR_DEBUG) says why.

var historyLog = logger.NewEnvLogger("[history]")

// History holds a project's recorded task durations. Use it from one
// goroutine.
type History struct {
	path      string // empty when there's nowhere to keep it
	durations durations
}

// durations is what the history file holds.
type durations struct {
	overall map[string]time.Duration           // by task
	onHost  map[string]map[string]HostEstimate // by task, then host
}

func newDurations() durations {
	return durations{overall: make(map[string]time.Duration), onHost: make(map[string]map[string]HostEstimate)}
}

// add averages in a result of a task that passed.
func (d durations) add(result *TaskResult) {
	name := result.TaskName
	d.overall[name] = averaged(d.overall[name], result.Duration)
	if d.onHost[name] == nil {
		d.onHost[name] = make(map[string]HostEstimate)
	}
	earlier := d.onHost[name][result.Host]
	d.onHost[name][result.Host] = HostEstimate{
		Duration: averaged(earlier.Duration, result.Duration),
		Samples:  earlier.Samples + 1,
	}
}

// historyFile is the history's format on disk. Files from older versions
// have no HostSeconds.
type historyFile struct {
	TaskSeconds map[string]float64                `json:"task_seconds"`
	HostSeconds map[string]map[string]hostSeconds `json:"host_seconds,omitempty"`
}

type hostSeconds struct {
	Seconds float64 `json:"seconds"`
	Samples int     `json:"samples"`
}

// LoadHistory reads the durations recorded for project in ~/.rr/history. A
// missing or unreadable file gives a history with no estimates.
func LoadHistory(project string) *History {
	path, err := historyPath(project)
	if err != nil {
		historyLog.Debug("no history for %q: %v", project, err)
		return &History{durations: newDurations()}
	}
	return &History{path: path, durations: loadDurations(path)}
}

// Estimate returns how long the named task is expected to take, 0 when it has
// never passed.
func (h *History) Estimate(taskName string) time.Duration {
	return h.durations.overall[taskName]
}

// HostEstimates returns how long the named task is expected to take on each
// host it has passed on.
func (h *History) HostEstimates(taskName string) map[string]HostEstimate {
	return h.durations.onHost[taskName]
}

// Record averages the durations of the tasks that passed into the history and
// saves it. Failed tasks are left out: they can stop early or hang. So are ones
// whose host another run took over: they may have shared it. One that ran beside
// others took longer than it would alone, and is recorded as it is: the next run
// will put it beside others again.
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
		if !result.Success() || result.LockLost || result.Duration <= 0 {
			continue
		}
		latest.add(result)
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

// loadDurations reads the history file, giving empty maps when there's no
// usable one.
func loadDurations(path string) durations {
	loaded := newDurations()
	data, err := os.ReadFile(path) // #nosec G304 -- path is built by historyPath
	if err != nil {
		if !stderrors.Is(err, fs.ErrNotExist) {
			historyLog.Debug("ignoring task durations: %v", err)
		}
		return loaded
	}
	var file historyFile
	if err := json.Unmarshal(data, &file); err != nil {
		historyLog.Debug("ignoring task durations in %s: %v", path, err)
		return loaded
	}
	for name, seconds := range file.TaskSeconds {
		loaded.overall[name] = fromSeconds(seconds)
	}
	for name, hosts := range file.HostSeconds {
		loaded.onHost[name] = make(map[string]HostEstimate, len(hosts))
		for host, recorded := range hosts {
			if recorded.Seconds > 0 && recorded.Samples > 0 {
				loaded.onHost[name][host] = HostEstimate{Duration: fromSeconds(recorded.Seconds), Samples: recorded.Samples}
			}
		}
	}
	return loaded
}

func fromSeconds(seconds float64) time.Duration {
	return time.Duration(seconds * float64(time.Second))
}

// saveDurations writes the history to a temp file and renames it into place,
// so a run reading it at the same time never sees half of it.
func saveDurations(path string, latest durations) error {
	file := historyFile{
		TaskSeconds: make(map[string]float64, len(latest.overall)),
		HostSeconds: make(map[string]map[string]hostSeconds, len(latest.onHost)),
	}
	for name, duration := range latest.overall {
		file.TaskSeconds[name] = duration.Seconds()
	}
	for name, hosts := range latest.onHost {
		file.HostSeconds[name] = make(map[string]hostSeconds, len(hosts))
		for host, estimate := range hosts {
			file.HostSeconds[name][host] = hostSeconds{Seconds: estimate.Duration.Seconds(), Samples: estimate.Samples}
		}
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
