package cli

// What a run says while it waits for a host: who has it, and why it can't join
// them. Load balancing over several hosts has its own message (loadbalance.go).

import (
	"encoding/json"
	"fmt"
	"time"

	"github.com/rileyhilliard/rr/internal/lock"
	rrsync "github.com/rileyhilliard/rr/internal/sync"
)

// lockWaitNotice is what a run knows when it starts to wait for a host.
type lockWaitNotice struct {
	host    string
	wait    lock.Wait
	timeout time.Duration
	// whySharedDir is rrsync.WhySharedDir for the host, "" when it's not known.
	whySharedDir string
}

// newLockWaitNotice is the notice of a single run that waits on its connection's
// host for up to timeout.
func newLockWaitNotice(ctx *WorkflowContext, wait lock.Wait, timeout time.Duration) lockWaitNotice {
	return lockWaitNotice{
		host: ctx.Conn.Name, wait: wait, timeout: timeout,
		whySharedDir: rrsync.WhySharedDir(ctx.Conn.Host, resolveSyncConfig(ctx)),
	}
}

// message says what the run waits for, and for how long it will.
func (n lockWaitNotice) message() string {
	msg := fmt.Sprintf("Waiting up to %s for %s", n.timeout, n.wait.Describe(n.host))
	if n.wait.Reason == lock.WaitSameDir && n.whySharedDir != "" {
		msg += ". " + n.whySharedDir
	}
	return msg
}

// emit writes the lock/waiting event.
func (n lockWaitNotice) emit() {
	details := waitDetails(n.host, n.wait)
	details["message"] = n.message()
	details["wait_timeout_s"] = n.timeout.Seconds()
	WritePhaseEvent(PhaseEvent{Type: "phase", Phase: "lock", Status: "waiting", Host: n.host, Details: details})
}

// lockWaitingEvent emits the lock/waiting event of a parallel run: it can't have
// hostName yet and waits up to timeout for it.
func lockWaitingEvent(hostName string, wait lock.Wait, timeout time.Duration) {
	lockWaitNotice{host: hostName, wait: wait, timeout: timeout}.emit()
}

// lockYieldedEvent emits the lock/yielded event: this run let runs that were
// waiting for hostName have it between two subtasks, and carries on there
// after them.
func lockYieldedEvent(hostName string, wait lock.Wait) {
	details := waitDetails(hostName, wait)
	details["message"] = fmt.Sprintf("Other runs were waiting for %s, so they go first. This run carries on there after them.", hostName)
	WritePhaseEvent(PhaseEvent{Type: "phase", Phase: "lock", Status: "yielded", Host: hostName, Details: details})
}

// waitDetails are the details that waiting and yielded events share. Where slots
// have no part in it, they're only the holders.
func waitDetails(hostName string, wait lock.Wait) map[string]any {
	details := map[string]any{"holders": waitHolders(hostName, wait)}
	if slotsMatter(wait) {
		details["reason"] = wait.Reason
		details["slots"] = wait.Slots
	}
	return details
}

// slotsMatter reports whether there's more to the wait than one run that has the
// host and another that wants all of it, which is how it is without slots.
func slotsMatter(wait lock.Wait) bool {
	return wait.Reason != lock.WaitHeld || wait.Slots > 1 || wait.Wants > 1
}

// waitHolder is a run that has the host someone waits for.
type waitHolder struct {
	lockHolderDetail
	slots []int // the slots it has; empty where hosts have no slots, or when unknown
}

// MarshalJSON adds slots to what every holder has.
func (h waitHolder) MarshalJSON() ([]byte, error) {
	holder, err := json.Marshal(h.lockHolderDetail)
	if err != nil || len(h.slots) == 0 {
		return holder, err
	}
	slots, err := json.Marshal(h.slots)
	if err != nil {
		return nil, err
	}
	return fmt.Appendf(holder[:len(holder)-1], `,"slots":%s}`, slots), nil
}

// waitHolders are the runs that have hostName. Someone has it even when the lock
// doesn't say who: then there's one entry with only the host in it.
func waitHolders(hostName string, wait lock.Wait) []waitHolder {
	holdings := wait.Holders
	if len(holdings) == 0 && wait.Slots > 0 {
		holdings = []lock.Holding{{}}
	}
	hasWholeHost := slotsMatter(wait) && wait.Slots == 1
	holders := make([]waitHolder, 0, len(holdings))
	for _, holding := range holdings {
		slots := holding.Slots
		if len(slots) == 0 && hasWholeHost && holding.Info != nil {
			slots = []int{0} // as rr ps has it
		}
		attempt := hostAttempt{hostName: hostName, lockInfo: holding.Info}
		holders = append(holders, waitHolder{holderDetails([]hostAttempt{attempt})[0], slots})
	}
	return holders
}
