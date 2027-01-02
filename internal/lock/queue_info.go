package lock

// What a ticket says about its run: who is waiting, for what, and since when.

import (
	"encoding/json"
	"time"
)

// QueuedRun is a run waiting for a host's lock.
type QueuedRun struct {
	User     string    `json:"user,omitempty"`
	Hostname string    `json:"hostname,omitempty"`
	Command  string    `json:"command,omitempty"`
	Dir      string    `json:"dir,omitempty"` // the directory it works in on the host
	PID      int       `json:"pid"`
	Since    time.Time `json:"since"`              // when it started waiting
	Resuming bool      `json:"resuming,omitempty"` // it gave the host up with Yield and wants it back

	// An older rr's ticket has none of these.
	Slots     int    `json:"slots,omitempty"`     // it shares a host that has this many slots; 0 when it needs the whole host
	RealDir   string `json:"real_dir,omitempty"`  // what it claims of Dir, as the host resolves it (see claimedDir)
	Elsewhere bool   `json:"elsewhere,omitempty"` // it counts on another host (see Ticket.CountOn)
}

// Describe says what the run is, who started it and where, as LockInfo.Describe
// does for a run that has a host. Older tickets can have only a pid.
func (r *QueuedRun) Describe() string {
	what := "a run"
	if command := ShortCommand(r.Command); command != "" {
		what = "'" + command + "'"
	}
	if r.User != "" || r.Hostname != "" {
		what += " by " + r.User + "@" + r.Hostname
	}
	what += " (pid " + itoa(r.PID)
	if r.SameMachine() {
		what += ", this machine"
	}
	return what + ")"
}

// SameMachine reports whether the run was started on this machine. A ticket has no
// machine token, so this goes by user and hostname.
func (r *QueuedRun) SameMachine() bool {
	owner := LockInfo{User: r.User, Hostname: r.Hostname}
	return owner.SameMachine()
}

// maxTicketBytes bounds how much of a ticket is read, in case something else
// wrote the file.
const maxTicketBytes = 64 * 1024

// describeTicket combines a ticket's name and content. The name decides
// whether the run is resuming, as it does for the queue's order.
func describeTicket(place ticketPlace, content string) QueuedRun {
	fromName := QueuedRun{PID: place.pid, Since: time.Unix(place.epoch, 0), Resuming: place.resuming}
	run := fromName
	if err := json.Unmarshal([]byte(content), &run); err != nil {
		if content != "" {
			debugf("ticket %s has unreadable content: %v", place.name, err)
		}
		return fromName
	}
	run.Resuming = place.resuming
	return run
}
