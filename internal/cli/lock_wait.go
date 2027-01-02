package cli

// What a run says while it waits for a host, or for the first of several: who
// has it, and why it can't join them.

import (
	"fmt"
	"slices"
	"strings"
	"time"

	rrerrors "github.com/rileyhilliard/rr/internal/errors"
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
	for i := range notices {
		n := &notices[i]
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

// lockYieldedEvent emits the lock/yielded event: this run let runs that were
// waiting for hostName have it between two subtasks, and carries on there
// after them. Its holders include the run that goes next, which often hasn't taken
// the host yet and has no slots then.
func lockYieldedEvent(hostName string, wait lock.Wait) {
	details := waitDetails(hostName, wait)
	if len(wait.Ahead) > 0 {
		details["holders"] = append(waitHolders(hostName, wait), newWaitingDetail(hostName, &wait.Ahead[0]))
	}
	details["message"] = fmt.Sprintf("Other runs were waiting for %s, so they go first. This run carries on there after them.", hostName)
	WritePhaseEvent(PhaseEvent{Type: "phase", Phase: "lock", Status: "yielded", Host: hostName, Details: details})
}

// waitDetails are the details that waiting and yielded events share. Where slots
// have no part in it, they're only the holders.
func waitDetails(hostName string, wait lock.Wait) map[string]any {
	details := map[string]any{"holders": waitHolders(hostName, wait)}
	if slotsMatter(wait) {
		details["reason"] = wait.Reason
		details["slots"] = hostSlots(wait)
	}
	return details
}

// hostSlots is how many slots the host has: those in force, or this machine's
// setting for it while nobody has it, as in rr ps.
func hostSlots(wait lock.Wait) int {
	if wait.Slots == 0 {
		return wait.HostSlots
	}
	return wait.Slots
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
		for i := range notices {
			n := &notices[i]
			hosts = append(hosts, waitedHost{Host: n.host, Reason: n.wait.Reason, Slots: hostSlots(n.wait)})
		}
		details["hosts"] = hosts
	}
	WritePhaseEvent(PhaseEvent{Type: "phase", Phase: "connect", Status: "waiting", Details: details})
}

// heldByOneRun reports whether the host is simply taken: one run has all of it,
// and this run waits for it to end.
func heldByOneRun(wait lock.Wait) bool {
	return wait.Reason == lock.WaitHeld && wait.Slots <= 1
}

// slotsMatter reports whether there's more to the wait than one run that has the
// host and another that wants all of it, which is how it is without slots.
func slotsMatter(wait lock.Wait) bool {
	return !heldByOneRun(wait) || wait.Wants > 1
}

// waitMessage says what a wait for several hosts is waiting on. Where slots have
// a part in it, it's what a wait for one host says, for each of them.
func waitMessage(notices []lockWaitNotice, timeout time.Duration) string {
	if !eachHeldByOneRun(notices) {
		return waitText(notices, timeout)
	}
	for i := range notices {
		for _, h := range waitHolders(notices[i].host, notices[i].wait) {
			if h.SameMachine {
				desc := describeHolders([]lockHolderDetail{h})
				return fmt.Sprintf("All hosts locked by your own runs: %s; waiting up to %s", desc, timeout)
			}
		}
	}
	return fmt.Sprintf("All hosts locked; waiting up to %s", timeout)
}

// eachHeldByOneRun is heldByOneRun for every host of a wait. A run that would
// share the hosts then says no more than one that wouldn't, because they're as
// taken for it.
func eachHeldByOneRun(notices []lockWaitNotice) bool {
	return !slices.ContainsFunc(notices, func(n lockWaitNotice) bool { return !heldByOneRun(n.wait) })
}

// buildAllHostsLockedError builds an error message for when all hosts are locked.
func buildAllHostsLockedError(notices []lockWaitNotice, timeout time.Duration) error {
	return rrerrors.New(rrerrors.ErrLock,
		fmt.Sprintf("All hosts are locked - timed out after %s", timeout),
		describeLockedHosts(notices)+". Run it again later, or raise lock.wait_timeout to wait longer. 'rr ps' shows who holds each host.")
}

// describeLockedHosts says who has each host, and where slots have a part in it,
// why the run couldn't join them.
func describeLockedHosts(notices []lockWaitNotice) string {
	if !eachHeldByOneRun(notices) {
		return "The run waited for " + awaitedText(notices)
	}
	held := make([]string, 0, len(notices))
	for i := range notices {
		n := &notices[i]
		holder := "unknown"
		if info := n.wait.Holder(); info != nil {
			holder = info.Describe()
		}
		held = append(held, fmt.Sprintf("%s (held by %s)", n.host, holder))
	}
	return fmt.Sprintf("Locked hosts: %v", held)
}
