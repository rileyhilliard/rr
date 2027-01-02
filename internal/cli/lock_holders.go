package cli

// The runs that have a host: what events, results and messages say about them.

import (
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"github.com/rileyhilliard/rr/internal/lock"
)

// lockHolderDetail describes a lock holder in the result envelope.
type lockHolderDetail struct {
	Host        string  `json:"host"`
	User        string  `json:"user,omitempty"`
	Pid         int     `json:"pid,omitempty"`
	Command     string  `json:"command,omitempty"`
	AgeS        float64 `json:"age_s,omitempty"`
	SameMachine bool    `json:"same_machine"`
	Slots       []int   `json:"held_slots,omitempty"` // empty where hosts have no slots, or when unknown
}

// MarshalJSON leaves same_machine out for a holder whose lock info couldn't
// be read: rr doesn't know where it runs, and false would say it does.
func (d lockHolderDetail) MarshalJSON() ([]byte, error) {
	type detail lockHolderDetail // no methods, so no recursion
	if d.Pid != 0 || d.User != "" {
		return json.Marshal(detail(d))
	}
	return json.Marshal(struct {
		detail
		SameMachine *bool `json:"same_machine,omitempty"`
	}{detail: detail(d)})
}

// newHolderDetail describes a run that has hostName, or some of its slots. info
// is nil when the run doesn't say whose it is.
func newHolderDetail(hostName string, info *lock.LockInfo, slots []int) lockHolderDetail {
	d := lockHolderDetail{Host: hostName, Slots: slots}
	if info != nil {
		d.User = info.User
		d.Pid = info.PID
		d.Command = info.Command
		d.AgeS = info.Age().Round(time.Second).Seconds()
		d.SameMachine = info.SameMachine()
	}
	return d
}

// newWaitingDetail describes a run that waits for hostName. Its age counts from when
// it joined the line.
func newWaitingDetail(hostName string, run *lock.QueuedRun) lockHolderDetail {
	return lockHolderDetail{
		Host: hostName, User: run.User, Pid: run.PID, Command: run.Command,
		AgeS: max(time.Since(run.Since).Round(time.Second).Seconds(), 0), SameMachine: run.SameMachine(),
	}
}

// holderDetails lists every run that has one of these hosts, in the hosts' order.
func holderDetails(lockedHosts []hostAttempt) []lockHolderDetail {
	details := make([]lockHolderDetail, 0, len(lockedHosts))
	for i := range lockedHosts {
		details = append(details, waitHolders(lockedHosts[i].hostName, lockedHosts[i].wait)...)
	}
	return details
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

// describeHolders renders holder details for human-facing messages.
func describeHolders(holders []lockHolderDetail) string {
	parts := make([]string, 0, len(holders))
	for _, h := range holders {
		desc := h.Host
		if command := lock.ShortCommand(h.Command); command != "" {
			desc += fmt.Sprintf(": '%s'", command)
		}
		if h.Pid != 0 {
			desc += fmt.Sprintf(" (pid %d", h.Pid)
			if h.SameMachine {
				desc += ", this machine"
			}
			desc += ")"
		}
		parts = append(parts, desc)
	}
	return strings.Join(parts, "; ")
}
