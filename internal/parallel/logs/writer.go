package logs

import (
	"encoding/json"
	stderrors "errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"time"

	"github.com/rileyhilliard/rr/internal/errors"
	"github.com/rileyhilliard/rr/internal/parallel"
)

const (
	runLogFile  = "output.log"   // a single run's log
	summaryFile = "summary.json" // a parallel run's results
)

// LogWriter writes task output to log files.
// Each parallel execution run gets its own directory with individual task logs
// and a summary.json file.
type LogWriter struct {
	dir     string   // Base log directory (~/.rr/logs)
	taskDir string   // Run-specific directory (~/.rr/logs/<task>-<timestamp>/)
	inUse   *os.File // keeps cleanup away until Close, see markInUse
	closed  bool

	summaryFailed bool // nothing lists the logs, see Close
}

// SummaryJSON is the structure written to summary.json.
type SummaryJSON struct {
	TaskName    string           `json:"task_name"`
	StartTime   time.Time        `json:"start_time"`
	EndTime     time.Time        `json:"end_time"`
	Duration    string           `json:"duration"`
	DurationS   float64          `json:"duration_s"`
	Timing      parallel.Timing  `json:"timing"`
	Passed      int              `json:"passed"`
	Failed      int              `json:"failed"`
	Skipped     int              `json:"skipped,omitempty"`
	Total       int              `json:"total"`
	HostsUsed   []string         `json:"hosts_used"`
	TaskResults []TaskResultJSON `json:"task_results"`
}

// TaskResultJSON is the per-task result in summary.json.
type TaskResultJSON struct {
	TaskName  string    `json:"task_name"`
	Host      string    `json:"host"`
	ExitCode  int       `json:"exit_code"`
	Duration  string    `json:"duration"`
	DurationS float64   `json:"duration_s"`
	StartTime time.Time `json:"start_time"`
	EndTime   time.Time `json:"end_time"`
	LogFile   string    `json:"log_file"`
	Error     string    `json:"error,omitempty"`
}

// NewLogWriter creates a log directory for a parallel execution run.
// The directory is created immediately so tasks can write to it. Cleanup leaves
// it alone until Close.
func NewLogWriter(baseDir, taskName string) (*LogWriter, error) {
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

	if err := os.MkdirAll(baseDir, 0o700); err != nil {
		return nil, errors.WrapWithCode(err, errors.ErrConfig,
			"Can't create log directory "+baseDir,
			"Check your permissions.")
	}

	// Create timestamp-based directory name. The timestamp has one-second
	// resolution, so two runs of the same task in the same second would
	// share (and clobber) a directory - on collision, retry with a numeric
	// suffix until an unused name is found.
	timestamp := time.Now().Format("20060102-150405")
	taskDir := filepath.Join(baseDir, fmt.Sprintf("%s-%s", taskName, timestamp))
	for suffix := 2; ; suffix++ {
		err := os.Mkdir(taskDir, 0o700)
		if err == nil {
			break
		}
		if !os.IsExist(err) || suffix > 1000 {
			return nil, errors.WrapWithCode(err, errors.ErrConfig,
				"Can't create log directory "+taskDir,
				"Check your permissions for "+baseDir+".")
		}
		taskDir = filepath.Join(baseDir, fmt.Sprintf("%s-%s.%d", taskName, timestamp, suffix))
	}

	inUse, err := markInUse(taskDir)
	if err != nil {
		return nil, err
	}
	return &LogWriter{
		dir:     baseDir,
		taskDir: taskDir,
		inUse:   inUse,
	}, nil
}

// WriteTask writes a task's output to <taskname>_<index>.log.
// The index ensures unique filenames when the same task runs multiple times.
func (w *LogWriter) WriteTask(taskName string, taskIndex int, output []byte) error {
	if w.closed {
		return errors.New(errors.ErrExec,
			"Log writer is closed",
			"This is unexpected - create a new LogWriter.")
	}

	// Include index in filename to handle duplicate task names
	logPath := filepath.Join(w.taskDir, taskLogFilename(taskName, taskIndex))

	if err := os.WriteFile(logPath, output, 0644); err != nil {
		return errors.WrapWithCode(err, errors.ErrExec,
			"Can't write task log "+logPath,
			"Check your permissions.")
	}

	return nil
}

// OpenTask opens the log WriteTask writes to, emptied, for the output of a
// task that's still running.
func (w *LogWriter) OpenTask(taskName string, taskIndex int) (*os.File, error) {
	logPath := TaskLogPath(w.taskDir, taskName, taskIndex)
	f, err := os.OpenFile(logPath, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
	if err != nil {
		return nil, errors.WrapWithCode(err, errors.ErrExec,
			"Can't open task log "+logPath,
			"Check your permissions.")
	}
	return f, nil
}

// taskLogFilename returns the log filename for a task with its index.
func taskLogFilename(taskName string, taskIndex int) string {
	return fmt.Sprintf("%s_%d.log", sanitizeFilename(taskName), taskIndex)
}

// TaskLogPath returns the full path of a task's log inside a run directory.
func TaskLogPath(runDir, taskName string, taskIndex int) string {
	return filepath.Join(runDir, taskLogFilename(taskName, taskIndex))
}

// OpenRunLog creates a run directory under baseDir (same layout and
// retention as parallel runs) and returns an open output.log for streaming
// a single run's raw output, plus its path. The caller closes it, once it's done
// reading the log too: cleanup may delete it from then on.
func OpenRunLog(baseDir, name string) (io.WriteCloser, string, error) {
	w, err := NewLogWriter(baseDir, name)
	if err != nil {
		return nil, "", err
	}
	path := filepath.Join(w.Dir(), runLogFile)
	f, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
	if err != nil {
		return nil, "", stderrors.Join(err, w.Close())
	}
	return &runLog{File: f, writer: w}, path, nil
}

// runLog is a single run's open output.log.
type runLog struct {
	*os.File
	writer *LogWriter
}

// Close closes the file and then its directory's LogWriter.
func (l *runLog) Close() error {
	return stderrors.Join(l.File.Close(), l.writer.Close())
}

// WriteSummary writes summary.json with all results.
func (w *LogWriter) WriteSummary(result *parallel.Result, taskName string) error {
	if w.closed {
		return errors.New(errors.ErrExec,
			"Log writer is closed",
			"This is unexpected - create a new LogWriter.")
	}

	if result == nil {
		return nil
	}

	// Calculate actual start time from earliest task
	var startTime time.Time
	if len(result.TaskResults) > 0 {
		startTime = result.TaskResults[0].StartTime
		for i := range result.TaskResults {
			if result.TaskResults[i].StartTime.Before(startTime) {
				startTime = result.TaskResults[i].StartTime
			}
		}
	} else {
		startTime = time.Now().Add(-result.Duration)
	}

	// Build summary structure
	summary := SummaryJSON{
		TaskName:    taskName,
		StartTime:   startTime,
		EndTime:     time.Now(),
		Duration:    result.Duration.String(),
		DurationS:   result.Duration.Seconds(),
		Timing:      result.Timing,
		Passed:      result.Passed,
		Failed:      result.Failed,
		Skipped:     result.Skipped,
		Total:       result.Passed + result.Failed + result.Skipped,
		HostsUsed:   result.HostsUsed,
		TaskResults: make([]TaskResultJSON, len(result.TaskResults)),
	}

	for i := range result.TaskResults {
		tr := &result.TaskResults[i]
		errStr := ""
		if tr.Error != nil {
			errStr = tr.Error.Error()
		}

		summary.TaskResults[i] = TaskResultJSON{
			TaskName:  tr.TaskName,
			Host:      tr.Host,
			ExitCode:  tr.ExitCode,
			Duration:  tr.Duration.String(),
			DurationS: tr.Duration.Seconds(),
			StartTime: tr.StartTime,
			EndTime:   tr.EndTime,
			LogFile:   taskLogFilename(tr.TaskName, tr.TaskIndex),
			Error:     errStr,
		}
	}

	// Marshal to JSON with indentation
	data, err := json.MarshalIndent(summary, "", "  ")
	if err != nil {
		return errors.WrapWithCode(err, errors.ErrExec,
			"Can't encode summary JSON",
			"This is unexpected - check the result data.")
	}

	summaryPath := filepath.Join(w.taskDir, summaryFile)
	if err := os.WriteFile(summaryPath, data, 0644); err != nil {
		w.summaryFailed = true
		return errors.WrapWithCode(err, errors.ErrExec,
			"Can't write summary file "+summaryPath,
			"Check your permissions.")
	}

	return nil
}

// Dir returns the log directory path for this run.
func (w *LogWriter) Dir() string {
	return w.taskDir
}

// Close finalizes logging and lets cleanup have the directory. Closing twice
// does nothing. Without a summary the in-use file stays, unlocked, as after a
// killed run: cleanup has nothing else to know the logs by.
func (w *LogWriter) Close() error {
	if w.closed {
		return nil
	}
	w.closed = true
	if w.summaryFailed {
		markRunEnd(w.taskDir)
		if err := w.inUse.Close(); err != nil {
			return errors.WrapWithCode(err, errors.ErrExec,
				"Can't close "+w.inUse.Name(),
				"Check that the disk isn't full.")
		}
		return nil
	}
	return release(w.inUse)
}

// sanitizeFilename replaces characters that aren't safe for filenames.
func sanitizeFilename(name string) string {
	result := make([]byte, len(name))
	for i := 0; i < len(name); i++ {
		c := name[i]
		if c == '/' || c == '\\' || c == ':' || c == '*' || c == '?' || c == '"' || c == '<' || c == '>' || c == '|' {
			result[i] = '-'
		} else {
			result[i] = c
		}
	}
	return string(result)
}
