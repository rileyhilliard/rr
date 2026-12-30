package parallel

import (
	"bytes"
	"io"
	"sync"
)

// streamWriter collects what a running task writes and passes each complete
// line to the output manager and the task's log as it arrives. It's safe to write from one
// goroutine while another calls finish.
type streamWriter struct {
	outputMgr *OutputManager // nil shows nothing
	task      TaskInfo
	isStderr  bool
	log       io.Writer // nil for none

	mu       sync.Mutex
	output   []byte
	shown    int // how much of output has been passed on
	finished bool
}

// newStreamWriter returns a writer for task's stdout, or for its stderr. Both
// can share a log, since each write to it is whole lines.
func newStreamWriter(outputMgr *OutputManager, task TaskInfo, isStderr bool, log io.Writer) *streamWriter {
	return &streamWriter{outputMgr: outputMgr, task: task, isStderr: isStderr, log: log}
}

// taskOutput joins a task's stdout and stderr in the order their lines arrive,
// so what belongs to one of the task's commands stays together. It takes the
// place of the log for both streamWriters and passes the lines on to it.
type taskOutput struct {
	log io.Writer // nil for none

	mu    sync.Mutex
	lines []byte
}

// Write never fails.
func (o *taskOutput) Write(lines []byte) (int, error) {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.lines = append(o.lines, lines...)
	if o.log != nil {
		_, _ = o.log.Write(lines) // the whole output is saved again when the task ends
	}
	return len(lines), nil
}

// openLog opens the log a task's output is written to while it runs, nil for
// none, and returns the func that closes it.
func (c Config) openLog(task TaskInfo) (io.Writer, func()) {
	if c.OpenLog == nil {
		return nil, func() {}
	}
	log := c.OpenLog(task)
	if log == nil {
		return nil, func() {}
	}
	return log, func() { _ = log.Close() }
}

// Write never fails. After finish it drops p: a command rr gave up waiting for
// can still be writing, and its task has already been reported.
func (w *streamWriter) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.finished {
		return len(p), nil
	}
	w.output = append(w.output, p...)
	if last := bytes.LastIndexByte(p, '\n'); last >= 0 {
		w.showUpTo(len(w.output) - len(p) + last + 1)
	}
	return len(p), nil
}

// finish passes on a last line that has no newline and returns everything
// written so far. Nothing is collected or shown after it.
func (w *streamWriter) finish() []byte {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.showUpTo(len(w.output))
	w.finished = true
	return w.output
}

// showUpTo passes on the lines of output that end by end, leaving out blank
// ones. The caller holds mu.
func (w *streamWriter) showUpTo(end int) {
	lines := w.output[w.shown:end]
	w.shown = end
	if w.log != nil && len(lines) > 0 {
		_, _ = w.log.Write(lines) // the whole output is saved again when the task ends
	}
	if w.outputMgr == nil {
		return
	}
	for _, line := range bytes.Split(lines, []byte("\n")) {
		if len(line) > 0 {
			w.outputMgr.TaskOutput(w.task.Name, w.task.Index, line, w.isStderr)
		}
	}
}
