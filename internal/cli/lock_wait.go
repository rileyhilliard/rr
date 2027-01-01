package cli

// What a run says while it waits for a host, or for the first of several: who
// has it, and why it can't join them.

import (
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/rileyhilliard/rr/internal/host"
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
	return lockWaitNoticeOn(ctx, ctx.Conn, wait, timeout)
}

// lockWaitNoticeOn is newLockWaitNotice for a host the run isn't connected to for
// good yet.
func lockWaitNoticeOn(ctx *WorkflowContext, conn *host.Connection, wait lock.Wait, timeout time.Duration) lockWaitNotice {
	return lockWaitNotice{
		host: conn.Name, wait: wait, timeout: timeout,
		whySharedDir: rrsync.WhySharedDir(conn.Host, resolveSyncConfig(ctx)),
	}
}

// message says what the run waits for, and for how long it will.
func (n lockWaitNotice) message() string {
	return waitText([]lockWaitNotice{n}, n.timeout)
}

// waitText says what a run waits for, on one host or on whichever of several it
// gets first, and for how long it will.
func waitText(notices []lockWaitNotice, timeout time.Duration) string {
	return fmt.Sprintf("Waiting up to %s for %s", timeout, awaitedText(notices))
}

// awaitedText is what a run waits for on each host. The settings that make runs
// share a directory come last, each once, because hosts often have the same.
func awaitedText(notices []lockWaitNotice) string {
	var awaited, settings []string
	for _, n := range notices {
		awaited = append(awaited, n.wait.Describe(n.host))
		if n.wait.Reason == lock.WaitSameDir && n.whySharedDir != "" && !slices.Contains(settings, n.whySharedDir) {
			settings = append(settings, n.whySharedDir)
		}
	}
	return strings.Join(append([]string{strings.Join(awaited, "; or ")}, settings...), ". ")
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

// waitedHost is why a run can't have one of the hosts it waits for.
type waitedHost struct {
	Host   string          `json:"host"`
	Reason lock.WaitReason `json:"reason"`
	Slots  int             `json:"slots"` // as in waitDetails
}

// hostsWaitingEvent emits the connect/waiting event of a run that waits for the
// first of several hosts. holders are the runs that have them. Like waitDetails,
// it only says more where slots have a part in it, and then for every host.
func hostsWaitingEvent(notices []lockWaitNotice, holders []lockHolderDetail, timeout time.Duration) {
	details := map[string]any{
		"message":        waitMessage(notices, timeout),
		"holders":        holders,
		"wait_timeout_s": timeout.Seconds(),
	}
	if slices.ContainsFunc(notices, func(n lockWaitNotice) bool { return slotsMatter(n.wait) }) {
		hosts := make([]waitedHost, 0, len(notices))
		for _, n := range notices {
			hosts = append(hosts, waitedHost{Host: n.host, Reason: n.wait.Reason, Slots: n.wait.Slots})
		}
		details["hosts"] = hosts
	}
	WritePhaseEvent(PhaseEvent{Type: "phase", Phase: "connect", Status: "waiting", Details: details})
}

// slotsMatter reports whether there's more to the wait than one run that has the
// host and another that wants all of it, which is how it is without slots.
func slotsMatter(wait lock.Wait) bool {
	return wait.Reason != lock.WaitHeld || wait.Slots > 1 || wait.Wants > 1
}

// waitHolders are the runs that have hostName. Someone has it even when the lock
// doesn't say who: then there's one entry with only the host in it.
func waitHolders(hostName string, wait lock.Wait) []lockHolderDetail {
	holdings := holdingsOf(wait)
	hasWholeHost := slotsMatter(wait) && wait.Slots == 1
	holders := make([]lockHolderDetail, 0, len(holdings))
	for _, holding := range holdings {
		slots := holding.Slots
		if len(slots) == 0 && hasWholeHost && holding.Info != nil {
			slots = []int{0} // as rr ps has it
		}
		holders = append(holders, newHolderDetail(hostName, holding.Info, slots))
	}
	return holders
}

// holdingsOf are the runs that have the host, with an empty one for a host that
// someone has without saying who.
func holdingsOf(wait lock.Wait) []lock.Holding {
	if len(wait.Holders) == 0 && wait.Slots > 0 {
		return []lock.Holding{{}}
	}
	return wait.Holders
}
