package cli

import "time"

// commandComplete keeps exec_duration_s as the elapsed execution phase,
// including setup. The timing breakdown counts separate setup commands once.
func (w *WorkflowContext) commandComplete(exitCode int, execDuration time.Duration) {
	w.AddResultDetail("timing", w.durations.Seconds())
	w.Reporter.CommandComplete(exitCode, w.Conn.Name, time.Since(w.StartTime), execDuration, w.ResultDetails)
}
