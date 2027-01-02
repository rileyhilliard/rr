package parallel

// What a worker says while another run has its host.

import (
	"fmt"

	"github.com/rileyhilliard/rr/internal/config"
	"github.com/rileyhilliard/rr/internal/lock"
	rrsync "github.com/rileyhilliard/rr/internal/sync"
)

// reportLockWait says the host is in use by other runs and takes no
// subtasks until this one gets it. No task shows it, since the worker has none.
func (w *hostWorker) reportLockWait(wait lock.Wait) {
	syncCfg := config.DefaultConfig().Sync
	if project := w.orchestrator.project(); project != nil {
		syncCfg = project.Sync
	}
	whySharedDir := rrsync.WhySharedDir(w.host, syncCfg)
	w.orchestrator.outputMgr.Warn(lockWaitLine(w.hostName, wait, whySharedDir))
	if onWait := w.orchestrator.config.OnLockWait; onWait != nil {
		onWait(w.hostName, wait, whySharedDir)
	}
}

// reportYield says other runs go first on the host and this one goes on after
// them.
func (w *hostWorker) reportYield(wait lock.Wait) {
	w.orchestrator.outputMgr.Warn(yieldLine(w.hostName, wait))
	if onYield := w.orchestrator.config.OnYield; onYield != nil {
		onYield(w.hostName, wait)
	}
}

// lockWaitLine says what a worker waits for on hostName. whySharedDir is
// rrsync.WhySharedDir for that host.
func lockWaitLine(hostName string, wait lock.Wait, whySharedDir string) string {
	switch wait.Reason {
	case lock.WaitHeld:
		return fmt.Sprintf("%s is locked, waiting: %s", hostName, describeHolder(wait))
	case lock.WaitSameDir:
		if whySharedDir != "" {
			return fmt.Sprintf("Waiting for %s. %s", wait.Describe(hostName), whySharedDir)
		}
	}
	return "Waiting for " + wait.Describe(hostName)
}

// yieldLine says who goes before this run on hostName.
func yieldLine(hostName string, wait lock.Wait) string {
	msg := hostName + " goes to a waiting run first"
	switch {
	case wait.Reason != lock.WaitHeld:
		return fmt.Sprintf("%s. This one waits for %s", msg, wait.Describe(hostName))
	case wait.Holder() != nil:
		return msg + ": " + describeHolder(wait)
	}
	return msg
}

// describeHolder describes the run that has the whole host.
func describeHolder(wait lock.Wait) string {
	if holder := wait.Holder(); holder != nil {
		return holder.Describe()
	}
	return "holder unknown"
}
